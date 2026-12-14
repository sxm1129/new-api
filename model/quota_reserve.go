package model

import (
	"context"
	"errors"

	"github.com/QuantumNous/new-api/common"
	"github.com/go-redis/redis/v8"
	"gorm.io/gorm"
)

// QuotaWriteMode controls statistical updates. Balance updates always commit
// synchronously, including when ordinary usage statistics are batched.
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

// A freshly populated hash is only a SQL snapshot and may have survived a
// Redis outage. Let SQL decide and evict it after the write. If the live counter
// was lowered independently (or predates the marker), the legacy migration or
// an older replica may hold a reservation. Preserve that additional guard.
// Compare decimal strings exactly, including balances above Lua's 2^53 limit.
const userQuotaReserveScript = `
if tonumber(redis.call('HGET', KEYS[1], 'Id') or '0') ~= tonumber(ARGV[2])
  or tonumber(redis.call('HGET', KEYS[1], 'CacheSchema') or '0') ~= tonumber(ARGV[3])
  or redis.call('HEXISTS', KEYS[1], 'Quota') == 0 then
  return -1
end
local value = redis.call('HGET', KEYS[1], 'Quota')
if value == redis.call('HGET', KEYS[1], 'QuotaSnapshot') then
  return -1
end
local quota = tonumber(value)
if quota == nil or quota < tonumber(ARGV[1]) then
  return 0
end
redis.call('HINCRBY', KEYS[1], 'Quota', -tonumber(ARGV[1]))
return 1`

const userQuotaDeltaScript = `
if tonumber(redis.call('HGET', KEYS[1], 'Id') or '0') ~= tonumber(ARGV[2])
  or tonumber(redis.call('HGET', KEYS[1], 'CacheSchema') or '0') ~= tonumber(ARGV[3])
  or redis.call('HEXISTS', KEYS[1], 'Quota') == 0 then
  return -1
end
redis.call('HINCRBY', KEYS[1], 'Quota', ARGV[1])
return 1`

const tokenQuotaReserveScript = `
if tonumber(redis.call('HGET', KEYS[1], 'Id') or '0') ~= tonumber(ARGV[2])
  or redis.call('HEXISTS', KEYS[1], 'RemainQuota') == 0
  or redis.call('HEXISTS', KEYS[1], 'UsedQuota') == 0 then
  return -1
end
local value = redis.call('HGET', KEYS[1], 'RemainQuota')
if value == redis.call('HGET', KEYS[1], 'QuotaSnapshot') then
  return -1
end
local remain = tonumber(value)
if remain == nil or remain < tonumber(ARGV[1]) then
  return 0
end
redis.call('HINCRBY', KEYS[1], 'RemainQuota', -tonumber(ARGV[1]))
redis.call('HINCRBY', KEYS[1], 'UsedQuota', tonumber(ARGV[1]))
redis.call('HSET', KEYS[1], 'AccessedTime', ARGV[3])
return 1`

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

var (
	userQuotaReserveLua  = redis.NewScript(userQuotaReserveScript)
	userQuotaDeltaLua    = redis.NewScript(userQuotaDeltaScript)
	tokenQuotaReserveLua = redis.NewScript(tokenQuotaReserveScript)
)

func cacheTryReserveUserQuota(userID int, amount int64) (cacheQuotaResult, error) {
	result, err := userQuotaReserveLua.Run(context.Background(), common.RDB,
		[]string{getUserCacheKey(userID)}, amount, userID, userCacheSchemaVersion).Int()
	return quotaResultFromLua(result, err)
}

func cacheApplyUserQuotaDelta(userID int, delta int64) (cacheQuotaResult, error) {
	result, err := userQuotaDeltaLua.Run(context.Background(), common.RDB,
		[]string{getUserCacheKey(userID)}, delta, userID, userCacheSchemaVersion).Int()
	return quotaResultFromLua(result, err)
}

func cacheTryReserveTokenQuota(id int, key string, amount int64) (cacheQuotaResult, error) {
	result, err := tokenQuotaReserveLua.Run(context.Background(), common.RDB,
		[]string{getTokenCacheKey(key)}, amount, id, common.GetTimestamp()).Int()
	return quotaResultFromLua(result, err)
}

// Spendable balances are shared across gateway replicas. Only statistics can
// wait in the process-local batch queue: after eviction or failover that queue
// cannot be reconstructed from the primary. Never authorize spending in Redis.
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

func TryReserveUserQuota(id int, quota int) (bool, error) {
	return DefaultQuotaWrites.TryReserveUserQuota(id, quota)
}

func (QuotaWriteMode) TryReserveUserQuota(id int, quota int) (bool, error) {
	if quota < 0 {
		return false, errors.New("quota cannot be negative")
	}
	if quota == 0 {
		return true, nil
	}
	// A lower cached amount can reflect another in-flight debit (including
	// legacy balance migration). It can veto a reservation, never approve one.
	cached := cacheQuotaMiss
	if common.RedisEnabled {
		var err error
		cached, err = cacheTryReserveUserQuota(id, int64(quota))
		if err != nil {
			common.SysLog(common.LogText("user quota cache reserve unavailable, falling back to database: %s", err.Error()))
		}
		if cached == cacheQuotaInsufficient {
			return false, nil
		}
	}
	result := DB.Model(&User{}).Where("id = ? AND quota >= ?", id, quota).
		Update("quota", gorm.Expr("quota - ?", quota))
	return reservationResult(result, &User{}, id, getUserCacheKey(id), cached)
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
	cached := cacheQuotaMiss
	if common.RedisEnabled {
		var err error
		cached, err = cacheTryReserveTokenQuota(id, key, int64(quota))
		if err != nil {
			common.SysLog(common.LogText("token quota cache reserve unavailable, falling back to database: %s", err.Error()))
		}
		if cached == cacheQuotaInsufficient {
			return false, nil
		}
	}
	result := DB.Model(&Token{}).Where("id = ? AND remain_quota >= ?", id, quota).Updates(map[string]any{
		"remain_quota":  gorm.Expr("remain_quota - ?", quota),
		"used_quota":    gorm.Expr("used_quota + ?", quota),
		"accessed_time": common.GetTimestamp(),
	})
	return reservationResult(result, &Token{}, id, getTokenCacheKey(key), cached)
}
