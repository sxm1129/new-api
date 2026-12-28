package batchsql

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"gorm.io/gorm"
)

const (
	defaultShardCount = 64
	defaultChunkSize  = 500
	defaultWorkers    = 8
)

type shardBucket struct {
	mu     sync.Mutex
	stores [model.BatchUpdateTypeCount]map[int]int
}

// Updater accumulates quota deltas across 64 sharded maps and flushes them in
// sorted, multi-row SQL batches (PostgreSQL VALUES / MySQL CASE WHEN / SQLite tx).
type Updater struct {
	shards    [defaultShardCount]shardBucket
	flushMu   sync.Mutex
	chunkSize int
	workers   int
	interval  time.Duration

	stopCh      chan context.Context
	doneCh      chan struct{}
	once        sync.Once
	shutdownErr error
}

func NewUpdater(interval time.Duration) *Updater {
	if interval <= 0 {
		interval = 2 * time.Second
	}
	u := &Updater{
		chunkSize: defaultChunkSize,
		workers:   defaultWorkers,
		interval:  interval,
		stopCh:    make(chan context.Context, 1),
		doneCh:    make(chan struct{}),
	}
	for i := range defaultShardCount {
		for t := range model.BatchUpdateTypeCount {
			u.shards[i].stores[t] = make(map[int]int)
		}
	}
	return u
}

// Start launches the periodic background flusher.
func (u *Updater) Start() {
	go func() {
		defer close(u.doneCh)
		ticker := time.NewTicker(u.interval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				u.Flush(model.DB)
			case ctx := <-u.stopCh:
				u.shutdownErr = u.drainShutdown(ctx)
				return
			}
		}
	}()
}

func (u *Updater) hasPending() bool {
	for i := range defaultShardCount {
		b := &u.shards[i]
		b.mu.Lock()
		for t := range model.BatchUpdateTypeCount {
			if len(b.stores[t]) > 0 {
				b.mu.Unlock()
				return true
			}
		}
		b.mu.Unlock()
	}
	return false
}

func (u *Updater) drainShutdown(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	backoff := 50 * time.Millisecond
	for {
		db := model.DB
		if db == nil {
			if !u.hasPending() {
				return nil
			}
			return errors.New("scale batchsql shutdown flush incomplete; database is not initialized")
		}
		if u.flushAndTrack(db.WithContext(ctx)) && !u.hasPending() {
			return nil
		}
		if ctx.Err() != nil {
			return fmt.Errorf("scale batchsql shutdown flush incomplete; failed deltas requeued: %w", ctx.Err())
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("scale batchsql shutdown flush incomplete; failed deltas requeued: %w", ctx.Err())
		case <-timer.C:
			backoff = min(backoff*2, 500*time.Millisecond)
		}
	}
}

// Shutdown stops the background ticker and synchronously drains all pending deltas
// with bounded retries until all shards are empty or ctx expires.
func (u *Updater) Shutdown(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	u.once.Do(func() {
		u.stopCh <- ctx
	})
	select {
	case <-u.doneCh:
		return u.shutdownErr
	default:
	}
	select {
	case <-u.doneCh:
		return u.shutdownErr
	case <-ctx.Done():
		select {
		case <-u.doneCh:
			return u.shutdownErr
		default:
		}
		return fmt.Errorf("scale batchsql shutdown flush incomplete; failed deltas requeued: %w", ctx.Err())
	}
}

// Record adds a delta into the target ID's shard with overflow saturation.
func (u *Updater) Record(type_ int, id int, value int) bool {
	if type_ < 0 || type_ >= model.BatchUpdateTypeCount || value == 0 {
		return true
	}
	b := &u.shards[shardIndex(id)]
	b.mu.Lock()
	next, overflow := saturatingAddInt(b.stores[type_][id], value)
	if overflow {
		common.SysError(common.LogText("scale batch update overflow: type=%d id=%d old=%d value=%d", type_, id, b.stores[type_][id], value))
	}
	if next == 0 {
		delete(b.stores[type_], id)
	} else {
		b.stores[type_][id] = next
	}
	b.mu.Unlock()
	return true
}

func saturatingAddInt(old, delta int) (int, bool) {
	if delta > 0 && old > math.MaxInt-delta {
		return math.MaxInt, true
	}
	if delta < 0 && old < math.MinInt-delta {
		return math.MinInt, true
	}
	return old + delta, false
}

// Flush swaps all 64 shards in O(1) per shard and applies batched SQL updates.
// Any failed row is merged back into the shards with saturation so the next flush retries it.
func (u *Updater) Flush(db *gorm.DB) {
	u.flushAndTrack(db)
}

func (u *Updater) flushAndTrack(db *gorm.DB) bool {
	if db == nil {
		return true
	}
	u.flushMu.Lock()
	defer u.flushMu.Unlock()

	merged := make([]map[int]int, model.BatchUpdateTypeCount)
	for t := range model.BatchUpdateTypeCount {
		merged[t] = make(map[int]int)
	}
	hasData := false
	for i := range defaultShardCount {
		b := &u.shards[i]
		b.mu.Lock()
		for t := range model.BatchUpdateTypeCount {
			if len(b.stores[t]) == 0 {
				continue
			}
			hasData = true
			for id, delta := range b.stores[t] {
				merged[t][id] += delta
			}
			b.stores[t] = make(map[int]int)
		}
		b.mu.Unlock()
	}
	if !hasData {
		return true
	}
	return u.flushAndRequeueLocked(db, merged)
}

func (u *Updater) flushAndRequeueLocked(db *gorm.DB, stores []map[int]int) bool {
	failed := u.flushStoresCollectingFailures(db, stores)
	for _, entry := range failed {
		for id, delta := range entry.deltas {
			if delta == 0 {
				continue
			}
			b := &u.shards[shardIndex(id)]
			b.mu.Lock()
			next, overflow := saturatingAddInt(b.stores[entry.storeType][id], delta)
			if overflow {
				common.SysError(common.LogText("scale batchsql requeue overflow type=%d id=%d delta=%d", entry.storeType, id, delta))
			}
			if next == 0 {
				delete(b.stores[entry.storeType], id)
			} else {
				b.stores[entry.storeType][id] = next
			}
			b.mu.Unlock()
		}
	}
	return len(failed) == 0
}

type failedBatchChunk struct {
	storeType int
	deltas    map[int]int
}

// FlushStores persists pre-merged batch maps using multi-row SQL and a bounded worker pool.
// Once db and stores are valid, any failed rows are requeued internally and true is returned
// so model.BatchFlushHook callers never replay already-committed chunks.
func (u *Updater) FlushStores(db *gorm.DB, stores []map[int]int) bool {
	if db == nil || len(stores) < model.BatchUpdateTypeCount {
		return false
	}
	u.flushMu.Lock()
	defer u.flushMu.Unlock()
	u.flushAndRequeueLocked(db, stores)
	return true
}

func (u *Updater) flushStoresCollectingFailures(db *gorm.DB, stores []map[int]int) []failedBatchChunk {
	now := common.GetTimestamp()
	dbType := common.MainDatabaseType()

	type task struct {
		fn        func() error
		isolate   func() []failedBatchChunk
		onFailure []failedBatchChunk
	}
	var tasks []task
	snapshot := func(src map[int]int, ids []int) map[int]int {
		out := make(map[int]int, len(ids))
		for _, id := range ids {
			if v := src[id]; v != 0 {
				out[id] = v
			}
		}
		return out
	}

	// 1. Token quota updates (sorted by ID to prevent lock deadlocks).
	if tokenStore := stores[model.BatchUpdateTypeTokenQuota]; len(tokenStore) > 0 {
		ids := sortedKeys(tokenStore)
		for start := 0; start < len(ids); start += u.chunkSize {
			chunk := ids[start:min(start+u.chunkSize, len(ids))]
			tasks = append(tasks, task{
				fn: func() error {
					return flushTokenChunk(db, dbType, chunk, tokenStore, now)
				},
				isolate: func() []failedBatchChunk {
					bad := make(map[int]int)
					for _, id := range chunk {
						if err := flushTokenChunk(db, dbType, []int{id}, tokenStore, now); err != nil {
							common.SysError(common.LogText("scale batchsql isolated token row id=%d error=%v", id, err))
							if v := tokenStore[id]; v != 0 {
								bad[id] = v
							}
						}
					}
					if len(bad) == 0 {
						return nil
					}
					return []failedBatchChunk{{storeType: model.BatchUpdateTypeTokenQuota, deltas: bad}}
				},
				onFailure: []failedBatchChunk{{storeType: model.BatchUpdateTypeTokenQuota, deltas: snapshot(tokenStore, chunk)}},
			})
		}
	}

	// 2. Channel used_quota updates.
	if channelStore := stores[model.BatchUpdateTypeChannelUsedQuota]; len(channelStore) > 0 {
		ids := sortedKeys(channelStore)
		for start := 0; start < len(ids); start += u.chunkSize {
			chunk := ids[start:min(start+u.chunkSize, len(ids))]
			tasks = append(tasks, task{
				fn: func() error {
					return flushChannelChunk(db, dbType, chunk, channelStore)
				},
				isolate: func() []failedBatchChunk {
					bad := make(map[int]int)
					for _, id := range chunk {
						if err := flushChannelChunk(db, dbType, []int{id}, channelStore); err != nil {
							common.SysError(common.LogText("scale batchsql isolated channel row id=%d error=%v", id, err))
							if v := channelStore[id]; v != 0 {
								bad[id] = v
							}
						}
					}
					if len(bad) == 0 {
						return nil
					}
					return []failedBatchChunk{{storeType: model.BatchUpdateTypeChannelUsedQuota, deltas: bad}}
				},
				onFailure: []failedBatchChunk{{storeType: model.BatchUpdateTypeChannelUsedQuota, deltas: snapshot(channelStore, chunk)}},
			})
		}
	}

	// 3. Combined user quota / used_quota / request_count updates.
	userQuota := stores[model.BatchUpdateTypeUserQuota]
	usedQuota := stores[model.BatchUpdateTypeUsedQuota]
	reqCount := stores[model.BatchUpdateTypeRequestCount]
	userIDSet := make(map[int]struct{}, len(userQuota)+len(usedQuota)+len(reqCount))
	for id := range userQuota {
		userIDSet[id] = struct{}{}
	}
	for id := range usedQuota {
		userIDSet[id] = struct{}{}
	}
	for id := range reqCount {
		userIDSet[id] = struct{}{}
	}
	if len(userIDSet) > 0 {
		ids := make([]int, 0, len(userIDSet))
		for id := range userIDSet {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		for start := 0; start < len(ids); start += u.chunkSize {
			chunk := ids[start:min(start+u.chunkSize, len(ids))]
			tasks = append(tasks, task{
				fn: func() error {
					return flushUserChunk(db, dbType, chunk, userQuota, usedQuota, reqCount)
				},
				isolate: func() []failedBatchChunk {
					badQ, badU, badR := make(map[int]int), make(map[int]int), make(map[int]int)
					for _, id := range chunk {
						if err := flushUserChunk(db, dbType, []int{id}, userQuota, usedQuota, reqCount); err != nil {
							common.SysError(common.LogText("scale batchsql isolated user row id=%d error=%v", id, err))
							if v := userQuota[id]; v != 0 {
								badQ[id] = v
							}
							if v := usedQuota[id]; v != 0 {
								badU[id] = v
							}
							if v := reqCount[id]; v != 0 {
								badR[id] = v
							}
						}
					}
					var out []failedBatchChunk
					if len(badQ) > 0 {
						out = append(out, failedBatchChunk{storeType: model.BatchUpdateTypeUserQuota, deltas: badQ})
					}
					if len(badU) > 0 {
						out = append(out, failedBatchChunk{storeType: model.BatchUpdateTypeUsedQuota, deltas: badU})
					}
					if len(badR) > 0 {
						out = append(out, failedBatchChunk{storeType: model.BatchUpdateTypeRequestCount, deltas: badR})
					}
					return out
				},
				onFailure: []failedBatchChunk{
					{storeType: model.BatchUpdateTypeUserQuota, deltas: snapshot(userQuota, chunk)},
					{storeType: model.BatchUpdateTypeUsedQuota, deltas: snapshot(usedQuota, chunk)},
					{storeType: model.BatchUpdateTypeRequestCount, deltas: snapshot(reqCount, chunk)},
				},
			})
		}
	}

	if len(tasks) == 0 {
		return nil
	}

	// SQLite serializes writes; run sequentially on SQLite, bounded worker pool on PG/MySQL.
	workerCount := u.workers
	if dbType == common.DatabaseTypeSQLite || len(tasks) == 1 {
		workerCount = 1
	} else {
		workerCount = min(workerCount, len(tasks))
	}

	ch := make(chan task, len(tasks))
	for _, t := range tasks {
		ch <- t
	}
	close(ch)

	var (
		wg     sync.WaitGroup
		failMu sync.Mutex
		failed []failedBatchChunk
	)
	for range workerCount {
		wg.Go(func() {
			for t := range ch {
				if err := t.fn(); err != nil {
					common.SysError(common.LogText("scale batchsql flush error: %v", err))
					// Fall back to single-row writes so one poison row never starves healthy siblings,
					// except when the flush context is already canceled or timed out.
					rowFailures := t.onFailure
					ctxCanceled := errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
						(db != nil && db.Statement != nil && db.Statement.Context != nil && db.Statement.Context.Err() != nil)
					if !ctxCanceled && t.isolate != nil {
						rowFailures = t.isolate()
					}
					if len(rowFailures) > 0 {
						failMu.Lock()
						failed = append(failed, rowFailures...)
						failMu.Unlock()
					}
				}
			}
		})
	}
	wg.Wait()
	return failed
}

func shardIndex(id int) int {
	idx := id % defaultShardCount
	if idx < 0 {
		idx = -idx
	}
	return idx
}

func sortedKeys(m map[int]int) []int {
	keys := make([]int, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func flushUserChunk(db *gorm.DB, dbType common.DatabaseType, ids []int, quotaMap, usedMap, reqMap map[int]int) error {
	switch dbType {
	case common.DatabaseTypePostgreSQL:
		var sb strings.Builder
		sb.WriteString("UPDATE users AS u SET quota = u.quota + v.dq, used_quota = u.used_quota + v.du, request_count = u.request_count + v.dr FROM (VALUES ")
		args := make([]any, 0, len(ids)*4)
		for i, id := range ids {
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteString("(?::int,?::bigint,?::bigint,?::bigint)")
			args = append(args, id, int64(quotaMap[id]), int64(usedMap[id]), int64(reqMap[id]))
		}
		sb.WriteString(") AS v(id, dq, du, dr) WHERE u.id = v.id")
		return db.Exec(sb.String(), args...).Error

	case common.DatabaseTypeMySQL:
		var qCase, uCase, rCase, inList strings.Builder
		args := make([]any, 0, len(ids)*7)
		for i, id := range ids {
			qCase.WriteString(" WHEN ? THEN ?")
			args = append(args, id, int64(quotaMap[id]))
			if i > 0 {
				inList.WriteByte(',')
			}
			inList.WriteByte('?')
		}
		for _, id := range ids {
			uCase.WriteString(" WHEN ? THEN ?")
			args = append(args, id, int64(usedMap[id]))
		}
		for _, id := range ids {
			rCase.WriteString(" WHEN ? THEN ?")
			args = append(args, id, int64(reqMap[id]))
		}
		for _, id := range ids {
			args = append(args, id)
		}
		query := fmt.Sprintf(
			"UPDATE users SET quota = quota + CASE id%s ELSE 0 END, used_quota = used_quota + CASE id%s ELSE 0 END, request_count = request_count + CASE id%s ELSE 0 END WHERE id IN (%s)",
			qCase.String(), uCase.String(), rCase.String(), inList.String(),
		)
		return db.Exec(query, args...).Error

	default:
		return db.Transaction(func(tx *gorm.DB) error {
			for _, id := range ids {
				if err := tx.Unscoped().Model(&model.User{}).Where("id = ?", id).Updates(map[string]any{
					"quota":         gorm.Expr("quota + ?", quotaMap[id]),
					"used_quota":    gorm.Expr("used_quota + ?", usedMap[id]),
					"request_count": gorm.Expr("request_count + ?", reqMap[id]),
				}).Error; err != nil {
					return err
				}
			}
			return nil
		})
	}
}

func safeNegateInt64(v int64) int64 {
	if v == math.MinInt64 {
		return math.MaxInt64
	}
	return -v
}

func flushTokenChunk(db *gorm.DB, dbType common.DatabaseType, ids []int, deltaMap map[int]int, now int64) error {
	switch dbType {
	case common.DatabaseTypePostgreSQL:
		var sb strings.Builder
		sb.WriteString("UPDATE tokens AS t SET remain_quota = t.remain_quota + v.dq, used_quota = t.used_quota + v.du, accessed_time = ? FROM (VALUES ")
		args := make([]any, 0, 1+len(ids)*3)
		args = append(args, now)
		for i, id := range ids {
			if i > 0 {
				sb.WriteByte(',')
			}
			delta := int64(deltaMap[id])
			sb.WriteString("(?::int,?::bigint,?::bigint)")
			args = append(args, id, delta, safeNegateInt64(delta))
		}
		sb.WriteString(") AS v(id, dq, du) WHERE t.id = v.id")
		return db.Exec(sb.String(), args...).Error

	case common.DatabaseTypeMySQL:
		var rCase, uCase, inList strings.Builder
		args := make([]any, 0, 1+len(ids)*5)
		for i, id := range ids {
			rCase.WriteString(" WHEN ? THEN ?")
			args = append(args, id, int64(deltaMap[id]))
			if i > 0 {
				inList.WriteByte(',')
			}
			inList.WriteByte('?')
		}
		for _, id := range ids {
			uCase.WriteString(" WHEN ? THEN ?")
			args = append(args, id, safeNegateInt64(int64(deltaMap[id])))
		}
		args = append(args, now)
		for _, id := range ids {
			args = append(args, id)
		}
		query := fmt.Sprintf(
			"UPDATE tokens SET remain_quota = remain_quota + CASE id%s ELSE 0 END, used_quota = used_quota + CASE id%s ELSE 0 END, accessed_time = ? WHERE id IN (%s)",
			rCase.String(), uCase.String(), inList.String(),
		)
		return db.Exec(query, args...).Error

	default:
		return db.Transaction(func(tx *gorm.DB) error {
			for _, id := range ids {
				delta := int64(deltaMap[id])
				if err := tx.Unscoped().Model(&model.Token{}).Where("id = ?", id).Updates(map[string]any{
					"remain_quota":  gorm.Expr("remain_quota + ?", delta),
					"used_quota":    gorm.Expr("used_quota + ?", safeNegateInt64(delta)),
					"accessed_time": now,
				}).Error; err != nil {
					return err
				}
			}
			return nil
		})
	}
}

func flushChannelChunk(db *gorm.DB, dbType common.DatabaseType, ids []int, deltaMap map[int]int) error {
	switch dbType {
	case common.DatabaseTypePostgreSQL:
		var sb strings.Builder
		sb.WriteString("UPDATE channels AS c SET used_quota = c.used_quota + v.dq FROM (VALUES ")
		args := make([]any, 0, len(ids)*2)
		for i, id := range ids {
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteString("(?::int,?::bigint)")
			args = append(args, id, int64(deltaMap[id]))
		}
		sb.WriteString(") AS v(id, dq) WHERE c.id = v.id")
		return db.Exec(sb.String(), args...).Error

	case common.DatabaseTypeMySQL:
		var cCase, inList strings.Builder
		args := make([]any, 0, len(ids)*3)
		for i, id := range ids {
			cCase.WriteString(" WHEN ? THEN ?")
			args = append(args, id, int64(deltaMap[id]))
			if i > 0 {
				inList.WriteByte(',')
			}
			inList.WriteByte('?')
		}
		for _, id := range ids {
			args = append(args, id)
		}
		query := fmt.Sprintf(
			"UPDATE channels SET used_quota = used_quota + CASE id%s ELSE 0 END WHERE id IN (%s)",
			cCase.String(), inList.String(),
		)
		return db.Exec(query, args...).Error

	default:
		return db.Transaction(func(tx *gorm.DB) error {
			for _, id := range ids {
				if err := tx.Model(&model.Channel{}).Where("id = ?", id).
					Update("used_quota", gorm.Expr("used_quota + ?", deltaMap[id])).Error; err != nil {
					return err
				}
			}
			return nil
		})
	}
}
