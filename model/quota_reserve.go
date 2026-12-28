package model

import (
	"context"
	"errors"

	"github.com/QuantumNous/new-api/common"
	"github.com/go-redis/redis/v8"
	"gorm.io/gorm"
)

// QuotaWriteMode controls balance and statistical updates. DirectQuotaWrites
// always commits balance and usage updates synchronously to SQL; DefaultQuotaWrites
// may queue settlement deltas via the batch updater when common.BatchUpdateEnabled
// is true (while reservations always commit synchronously against SQL).
type QuotaWriteMode uint8

const (
	DefaultQuotaWrites QuotaWriteMode = iota
	DirectQuotaWrites
)

func (mode QuotaWriteMode) batched() bool {
	return mode == DefaultQuotaWrites && common.BatchUpdateEnabled
}

type cacheQuotaResult int

const (
	cacheQuotaInsufficient cacheQuotaResult = iota
	cacheQuotaOK
	cacheQuotaMiss
)

// A single Redis can serve both direct and batch writers. Only the batch
// writer knows when its queue has drained, so keep this marker for the
// lifetime of the counter. Neither marker creates a missing user hash.
const claimWalletCounter = `
redis.call('HSETNX', KEYS[1], 'QuotaGeneration', ARGV[4])
if ARGV[5] == '1' then
  redis.call('HSETNX', KEYS[1], 'BatchQuota', '1')
end
`

const userQuotaReserveScript = `
if tonumber(redis.call('HGET', KEYS[1], 'Id') or '0') ~= tonumber(ARGV[2])
  or tonumber(redis.call('HGET', KEYS[1], 'CacheSchema') or '0') ~= tonumber(ARGV[3])
  or redis.call('HEXISTS', KEYS[1], 'Quota') == 0 then
  return 'miss'
end
local value = redis.call('HGET', KEYS[1], 'Quota')
local quota = tonumber(value)
local untouched = value == redis.call('HGET', KEYS[1], 'QuotaSnapshot') and redis.call('HEXISTS', KEYS[1], 'BatchQuota') == 0
if untouched then
  if ARGV[5] ~= '1' or quota == nil or quota < tonumber(ARGV[1]) then
    return 'miss'
  end
elseif quota == nil or quota < tonumber(ARGV[1]) then
  return 'insufficient'
end
redis.call('HINCRBY', KEYS[1], 'Quota', -tonumber(ARGV[1]))
redis.call('HSETNX', KEYS[1], 'QuotaGeneration', ARGV[4])
return redis.call('HGET', KEYS[1], 'QuotaGeneration')`

const userQuotaDeltaScript = `
if tonumber(redis.call('HGET', KEYS[1], 'Id') or '0') ~= tonumber(ARGV[2])
  or tonumber(redis.call('HGET', KEYS[1], 'CacheSchema') or '0') ~= tonumber(ARGV[3])
  or redis.call('HEXISTS', KEYS[1], 'Quota') == 0 then
  return -1
end
redis.call('HINCRBY', KEYS[1], 'Quota', ARGV[1])
` + claimWalletCounter + `
return 1`

// Reload a stale direct-only balance from SQL. If this counter also
// includes queued changes, undo only the rejected reservation.
const rejectedWalletReservationScript = matchQuotaGeneration + `
if redis.call('HEXISTS', KEYS[1], 'BatchQuota') == 0 then
  return redis.call('DEL', KEYS[1])
end
` + userQuotaDeltaScript

const tokenQuotaReserveScript = `
if tonumber(redis.call('HGET', KEYS[1], 'Id') or '0') ~= tonumber(ARGV[2])
  or redis.call('HEXISTS', KEYS[1], 'RemainQuota') == 0
  or redis.call('HEXISTS', KEYS[1], 'UsedQuota') == 0 then
  return 'miss'
end
local value = redis.call('HGET', KEYS[1], 'RemainQuota')
local remain = tonumber(value)
local untouched = value == redis.call('HGET', KEYS[1], 'QuotaSnapshot') and redis.call('HEXISTS', KEYS[1], 'BatchQuota') == 0
if untouched then
  if ARGV[5] ~= '1' or remain == nil or remain < tonumber(ARGV[1]) then
    return 'miss'
  end
elseif remain == nil or remain < tonumber(ARGV[1]) then
  return 'insufficient'
end
redis.call('HINCRBY', KEYS[1], 'RemainQuota', -tonumber(ARGV[1]))
redis.call('HINCRBY', KEYS[1], 'UsedQuota', tonumber(ARGV[1]))
redis.call('HSET', KEYS[1], 'AccessedTime', ARGV[3])
redis.call('HSETNX', KEYS[1], 'QuotaGeneration', ARGV[4])
return redis.call('HGET', KEYS[1], 'QuotaGeneration')`

const tokenQuotaDeltaScript = `
if tonumber(redis.call('HGET', KEYS[1], 'Id') or '0') ~= tonumber(ARGV[2])
  or redis.call('HEXISTS', KEYS[1], 'RemainQuota') == 0
  or redis.call('HEXISTS', KEYS[1], 'UsedQuota') == 0 then
  return -1
end
redis.call('HINCRBY', KEYS[1], 'RemainQuota', tonumber(ARGV[1]))
redis.call('HINCRBY', KEYS[1], 'UsedQuota', -tonumber(ARGV[1]))
redis.call('HSET', KEYS[1], 'AccessedTime', ARGV[3])
return 1`

// Reload a stale direct-only token balance from SQL. If this counter also
// includes queued changes, undo only the rejected reservation.
const rejectedTokenReservationScript = matchQuotaGeneration + `
if redis.call('HEXISTS', KEYS[1], 'BatchQuota') == 0 then
  return redis.call('DEL', KEYS[1])
end
` + tokenQuotaDeltaScript

func quotaResultFromLua(result int, err error) (cacheQuotaResult, error) {
	if err != nil {
		return cacheQuotaMiss, err
	}
	switch result {
	case 1:
		return cacheQuotaOK, nil
	case 0:
		return cacheQuotaInsufficient, nil
	default:
		return cacheQuotaMiss, nil
	}
}

// Apply a post-commit delta only to the exact live generation captured inside
// the SQL transaction. Untouched snapshots (no QuotaGeneration and no BatchQuota)
// are discarded; newer generations hydrated after commit are left intact so the
// delta is never double-applied or allowed to drop a live BatchQuota veto.
const userQuotaDeltaIfBatchScript = `
if redis.call('HEXISTS', KEYS[1], 'QuotaGeneration') == 0 and redis.call('HEXISTS', KEYS[1], 'BatchQuota') == 0 then
  if redis.call('HEXISTS', KEYS[1], 'Quota') == 1 then
    redis.call('DEL', KEYS[1])
  end
  return -1
end
if ARGV[4] == '' or redis.call('HGET', KEYS[1], 'QuotaGeneration') ~= ARGV[4] then
  return -1
end
if tonumber(redis.call('HGET', KEYS[1], 'Id') or '0') ~= tonumber(ARGV[2])
  or tonumber(redis.call('HGET', KEYS[1], 'CacheSchema') or '0') ~= tonumber(ARGV[3])
  or redis.call('HEXISTS', KEYS[1], 'Quota') == 0
  or redis.call('HEXISTS', KEYS[1], 'BatchQuota') == 0 then
  return redis.call('DEL', KEYS[1])
end
redis.call('HINCRBY', KEYS[1], 'Quota', ARGV[1])
return 1`

const tokenQuotaBatchDeltaScript = `
if tonumber(redis.call('HGET', KEYS[1], 'Id') or '0') ~= tonumber(ARGV[2])
  or redis.call('HEXISTS', KEYS[1], 'RemainQuota') == 0
  or redis.call('HEXISTS', KEYS[1], 'UsedQuota') == 0 then
  return -1
end
redis.call('HINCRBY', KEYS[1], 'RemainQuota', tonumber(ARGV[1]))
redis.call('HINCRBY', KEYS[1], 'UsedQuota', -tonumber(ARGV[1]))
redis.call('HSET', KEYS[1], 'AccessedTime', ARGV[3])
redis.call('HSETNX', KEYS[1], 'QuotaGeneration', ARGV[4])
redis.call('HSETNX', KEYS[1], 'BatchQuota', '1')
return 1`

const tokenQuotaDeltaIfBatchScript = `
if redis.call('HEXISTS', KEYS[1], 'QuotaGeneration') == 0 and redis.call('HEXISTS', KEYS[1], 'BatchQuota') == 0 then
  if redis.call('HEXISTS', KEYS[1], 'RemainQuota') == 1 then
    redis.call('DEL', KEYS[1])
  end
  return -1
end
if ARGV[4] == '' or redis.call('HGET', KEYS[1], 'QuotaGeneration') ~= ARGV[4] then
  return -1
end
if tonumber(redis.call('HGET', KEYS[1], 'Id') or '0') ~= tonumber(ARGV[2])
  or redis.call('HEXISTS', KEYS[1], 'RemainQuota') == 0
  or redis.call('HEXISTS', KEYS[1], 'UsedQuota') == 0
  or redis.call('HEXISTS', KEYS[1], 'BatchQuota') == 0 then
  return redis.call('DEL', KEYS[1])
end
redis.call('HINCRBY', KEYS[1], 'RemainQuota', tonumber(ARGV[1]))
redis.call('HINCRBY', KEYS[1], 'UsedQuota', -tonumber(ARGV[1]))
redis.call('HSET', KEYS[1], 'AccessedTime', ARGV[3])
return 1`

var (
	userQuotaReserveLua            = redis.NewScript(userQuotaReserveScript)
	userQuotaDeltaLua              = redis.NewScript(userQuotaDeltaScript)
	userQuotaDeltaIfBatchLua       = redis.NewScript(userQuotaDeltaIfBatchScript)
	rejectedWalletReservationLua   = redis.NewScript(rejectedWalletReservationScript)
	compensateWalletReservationLua = redis.NewScript(matchQuotaGeneration + userQuotaDeltaScript)
	tokenQuotaReserveLua           = redis.NewScript(tokenQuotaReserveScript)
	tokenQuotaDeltaLua             = redis.NewScript(tokenQuotaDeltaScript)
	tokenQuotaBatchDeltaLua        = redis.NewScript(tokenQuotaBatchDeltaScript)
	tokenQuotaDeltaIfBatchLua      = redis.NewScript(tokenQuotaDeltaIfBatchScript)
	rejectedTokenReservationLua    = redis.NewScript(rejectedTokenReservationScript)
	compensateTokenReservationLua  = redis.NewScript(matchQuotaGeneration + tokenQuotaDeltaScript)
)

func batchModeArg(batched bool) string {
	if batched {
		return "1"
	}
	return "0"
}

func cacheTryReserveUserQuota(userID int, amount int64) (cacheQuotaResult, string, error) {
	return DefaultQuotaWrites.cacheTryReserveUserQuota(userID, amount)
}

func (mode QuotaWriteMode) cacheTryReserveUserQuota(userID int, amount int64) (cacheQuotaResult, string, error) {
	result, err := userQuotaReserveLua.Run(context.Background(), common.RDB,
		[]string{getUserCacheKey(userID)}, amount, userID, userCacheSchemaVersion, common.GetUUID(), batchModeArg(mode.batched())).Text()
	if err != nil || result == "miss" {
		return cacheQuotaMiss, "", err
	}
	if result == "insufficient" {
		return cacheQuotaInsufficient, "", nil
	}
	return cacheQuotaOK, result, nil
}

func cacheApplyUserQuotaDelta(userID int, delta int64) (cacheQuotaResult, error) {
	result, err := userQuotaDeltaLua.Run(context.Background(), common.RDB,
		[]string{getUserCacheKey(userID)}, delta, userID, userCacheSchemaVersion, common.GetUUID(), batchModeArg(common.BatchUpdateEnabled)).Int()
	return quotaResultFromLua(result, err)
}

func cacheTryReserveTokenQuota(id int, key string, amount int64) (cacheQuotaResult, string, error) {
	return DefaultQuotaWrites.cacheTryReserveTokenQuota(id, key, amount)
}

func (mode QuotaWriteMode) cacheTryReserveTokenQuota(id int, key string, amount int64) (cacheQuotaResult, string, error) {
	result, err := tokenQuotaReserveLua.Run(context.Background(), common.RDB,
		[]string{getTokenCacheKey(key)}, amount, id, common.GetTimestamp(), common.GetUUID(), batchModeArg(mode.batched())).Text()
	if err != nil || result == "miss" {
		return cacheQuotaMiss, "", err
	}
	if result == "insufficient" {
		return cacheQuotaInsufficient, "", nil
	}
	return cacheQuotaOK, result, nil
}

func cacheApplyTokenQuotaDelta(id int, key string, delta int64) (cacheQuotaResult, error) {
	result, err := tokenQuotaDeltaLua.Run(context.Background(), common.RDB,
		[]string{getTokenCacheKey(key)}, delta, id, common.GetTimestamp()).Int()
	return quotaResultFromLua(result, err)
}

func cacheApplyTokenBatchQuotaDelta(id int, key string, delta int64) (cacheQuotaResult, error) {
	result, err := tokenQuotaBatchDeltaLua.Run(context.Background(), common.RDB,
		[]string{getTokenCacheKey(key)}, delta, id, common.GetTimestamp(), common.GetUUID()).Int()
	return quotaResultFromLua(result, err)
}

// Preserve live Redis counters carrying BatchQuota for the captured generation
// so queued batch charges remain vetoed and post-commit hydrations are never
// double-applied; direct-only or invalid hashes are deleted to reload SQL.
func syncCommittedUserQuotaDelta(id int, delta int, generation string) {
	if !common.RedisEnabled || delta == 0 {
		return
	}
	key := getUserCacheKey(id)
	if err := userQuotaDeltaIfBatchLua.Run(context.Background(), common.RDB,
		[]string{key}, delta, id, userCacheSchemaVersion, generation).Err(); err != nil {
		common.SysLog(common.LogText("failed to sync committed user quota delta: %s", err.Error()))
	}
}

func syncCommittedTokenQuotaDelta(id int, key string, delta int, generation string) {
	if !common.RedisEnabled || delta == 0 {
		return
	}
	cacheKey := getTokenCacheKey(key)
	if err := tokenQuotaDeltaIfBatchLua.Run(context.Background(), common.RDB,
		[]string{cacheKey}, delta, id, common.GetTimestamp(), generation).Err(); err != nil {
		common.SysLog(common.LogText("failed to sync committed token quota delta: %s", err.Error()))
	}
}

// Spendable balances are shared across gateway replicas. Reservations commit
// synchronously to SQL so stale Redis balances cannot approve spending.
func invalidateQuotaSnapshot(key string) {
	if !common.RedisEnabled {
		return
	}
	// A racing cache fill may already include the transaction. Retrying DEL
	// is safe, unlike replaying a credit on that new snapshot.
	if err := common.RedisDelKey(key); err != nil {
		common.SysLog(common.LogText("failed to invalidate quota snapshot: %s", err.Error()))
	}
}

// A conditional debit can miss either because the balance was insufficient or
// because the account disappeared. A missing row is a persistence failure.
func reservationResult(result *gorm.DB, account any, id int, key string, cached cacheQuotaResult) (bool, error) {
	if result.Error == nil && result.RowsAffected == 1 {
		if cached != cacheQuotaOK {
			invalidateQuotaSnapshot(key)
		}
		return true, nil
	}
	// A cancelled conditional debit has no SQL effect. The cache may have
	// changed owners or been rehydrated since the tentative debit, so never
	// compensate it with a blind increment. In particular, drop deleted tokens.
	invalidateQuotaSnapshot(key)
	if result.Error != nil {
		return false, result.Error
	}
	var count int64
	if err := DB.Model(account).Where("id = ?", id).Count(&count).Error; err != nil {
		return false, err
	}
	if count == 0 {
		return false, gorm.ErrRecordNotFound
	}
	return false, nil
}

func applyUserQuotaDelta(tx *gorm.DB, id, delta int) error {
	result := tx.Model(&User{}).Where("id = ?", id).Update("quota", gorm.Expr("quota + ?", delta))
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

func applyTokenQuotaDelta(tx *gorm.DB, id, delta int) error {
	result := tx.Model(&Token{}).Where("id = ?", id).Updates(
		map[string]any{
			"remain_quota":  gorm.Expr("remain_quota + ?", delta),
			"used_quota":    gorm.Expr("used_quota - ?", delta),
			"accessed_time": common.GetTimestamp(),
		},
	)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

func reserveUserQuotaDB(id int, quota int) (bool, error) {
	result := DB.Model(&User{}).
		Where("id = ? AND quota >= ?", id, quota).
		Update("quota", gorm.Expr("quota - ?", quota))
	return result.RowsAffected == 1, result.Error
}

// TryReserveUserQuota atomically checks and deducts a user's wallet quota.
// Redis vetoes spend against live counters (including queued batch charges),
// while SQL authoritatively verifies and commits every reservation so stale
// Redis balances cannot authorize overspend and balances stay durable.
func TryReserveUserQuota(id int, quota int) (bool, error) {
	return DefaultQuotaWrites.TryReserveUserQuota(id, quota)
}

func (mode QuotaWriteMode) TryReserveUserQuota(id int, quota int) (bool, error) {
	if quota < 0 {
		return false, errors.New("quota cannot be negative")
	}
	if quota == 0 {
		return true, nil
	}
	if !common.RedisEnabled {
		dbRes := DB.Model(&User{}).Where("id = ? AND quota >= ?", id, quota).
			Update("quota", gorm.Expr("quota - ?", quota))
		return reservationResult(dbRes, &User{}, id, getUserCacheKey(id), cacheQuotaMiss)
	}

	result, generation, err := mode.cacheTryReserveUserQuota(id, int64(quota))
	if err == nil && result == cacheQuotaMiss && mode.batched() {
		if _, hydrateErr := GetUserCache(id); hydrateErr == nil {
			result, generation, err = mode.cacheTryReserveUserQuota(id, int64(quota))
		}
	}
	if err != nil || result == cacheQuotaMiss {
		if err != nil {
			common.SysLog(common.LogText("user quota cache reserve unavailable, falling back to database: %s", err.Error()))
		}
		dbRes := DB.Model(&User{}).Where("id = ? AND quota >= ?", id, quota).
			Update("quota", gorm.Expr("quota - ?", quota))
		return reservationResult(dbRes, &User{}, id, getUserCacheKey(id), cacheQuotaMiss)
	}
	if result == cacheQuotaInsufficient {
		return false, nil
	}

	reserved, err := reserveUserQuotaDB(id, quota)
	if reserved && err == nil {
		return true, nil
	}
	if err == nil {
		// Only a rejected UPDATE needs to distinguish a deleted user from
		// insufficient funds. Never refund the reservation into a newer hash.
		err = DB.Select("id").Take(&User{}, "id = ?", id).Error
	}
	if errors.Is(err, gorm.ErrRecordNotFound) {
		invalidateQuotaSnapshot(getUserCacheKey(id))
		return false, err
	}
	luaScript := compensateWalletReservationLua
	if err == nil {
		luaScript = rejectedWalletReservationLua
	}
	if cacheErr := luaScript.Run(context.Background(), common.RDB, []string{getUserCacheKey(id)},
		quota, id, userCacheSchemaVersion, generation).Err(); cacheErr != nil {
		common.SysError(common.LogText("failed to sync settlement for user %d: %s", id, cacheErr))
	}
	return false, err
}

func reserveTokenQuotaDB(id int, quota int) (bool, error) {
	result := DB.Model(&Token{}).Where("id = ? AND remain_quota >= ?", id, quota).Updates(map[string]any{
		"remain_quota":  gorm.Expr("remain_quota - ?", quota),
		"used_quota":    gorm.Expr("used_quota + ?", quota),
		"accessed_time": common.GetTimestamp(),
	})
	return result.RowsAffected == 1, result.Error
}

func TryReserveTokenQuota(id int, key string, quota int, unlimited bool) (bool, error) {
	return DefaultQuotaWrites.TryReserveTokenQuota(id, key, quota, unlimited)
}

func (mode QuotaWriteMode) TryReserveTokenQuota(id int, key string, quota int, unlimited bool) (bool, error) {
	if quota < 0 {
		return false, errors.New("quota cannot be negative")
	}
	if quota == 0 {
		return true, nil
	}
	if unlimited {
		err := mode.ApplyTokenQuotaDelta(id, key, -quota)
		return err == nil, err
	}
	if !common.RedisEnabled {
		dbRes := DB.Model(&Token{}).Where("id = ? AND remain_quota >= ?", id, quota).Updates(map[string]any{
			"remain_quota":  gorm.Expr("remain_quota - ?", quota),
			"used_quota":    gorm.Expr("used_quota + ?", quota),
			"accessed_time": common.GetTimestamp(),
		})
		return reservationResult(dbRes, &Token{}, id, getTokenCacheKey(key), cacheQuotaMiss)
	}

	result, generation, err := mode.cacheTryReserveTokenQuota(id, key, int64(quota))
	if err == nil && result == cacheQuotaMiss && mode.batched() && key != "" {
		if _, hydrateErr := GetTokenByKey(key, false); hydrateErr == nil {
			result, generation, err = mode.cacheTryReserveTokenQuota(id, key, int64(quota))
		}
	}
	if err != nil || result == cacheQuotaMiss {
		if err != nil {
			common.SysLog(common.LogText("token quota cache reserve unavailable, falling back to database: %s", err.Error()))
		}
		dbRes := DB.Model(&Token{}).Where("id = ? AND remain_quota >= ?", id, quota).Updates(map[string]any{
			"remain_quota":  gorm.Expr("remain_quota - ?", quota),
			"used_quota":    gorm.Expr("used_quota + ?", quota),
			"accessed_time": common.GetTimestamp(),
		})
		return reservationResult(dbRes, &Token{}, id, getTokenCacheKey(key), cacheQuotaMiss)
	}
	if result == cacheQuotaInsufficient {
		return false, nil
	}

	reserved, err := reserveTokenQuotaDB(id, quota)
	if reserved && err == nil {
		return true, nil
	}
	if err == nil {
		// Only a rejected UPDATE needs to distinguish a deleted token from
		// insufficient funds. Never refund the reservation into a newer hash.
		err = DB.Select("id").Take(&Token{}, "id = ?", id).Error
	}
	if errors.Is(err, gorm.ErrRecordNotFound) {
		invalidateQuotaSnapshot(getTokenCacheKey(key))
		return false, err
	}
	luaScript := compensateTokenReservationLua
	if err == nil {
		luaScript = rejectedTokenReservationLua
	}
	if cacheErr := luaScript.Run(context.Background(), common.RDB, []string{getTokenCacheKey(key)},
		quota, id, common.GetTimestamp(), generation).Err(); cacheErr != nil {
		common.SysError(common.LogText("failed to sync settlement for token %d: %s", id, cacheErr))
	}
	return false, err
}
