package bootstrap

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/ext/scale/batchsql"
	scaleconfig "github.com/QuantumNous/new-api/ext/scale/config"
	"github.com/QuantumNous/new-api/ext/scale/doris"
	"github.com/QuantumNous/new-api/ext/scale/kafkalog"
	"github.com/QuantumNous/new-api/ext/scale/rediscluster"
	"github.com/QuantumNous/new-api/ext/scale/replica"
	"github.com/QuantumNous/new-api/model"
)

var (
	mu            sync.Mutex
	activeConfig  scaleconfig.Config
	activeDoris   *doris.Client
	initialized   bool
	shutdownHooks []func(context.Context) error
)

// DorisClient returns the initialized Apache Doris query client, or nil if
// DORIS_DSN is not configured or SCALE_MODE is disabled.
func DorisClient() *doris.Client {
	mu.Lock()
	defer mu.Unlock()
	return activeDoris
}

func sanitizeDorisError(err error, fallbackKey string) error {
	if err == nil {
		return nil
	}
	var msg *common.Message
	if errors.As(err, &msg) {
		return msg
	}
	common.SysError(common.LogText("doris query error: %s", err.Error()))
	return common.NewMessage(fallbackKey)
}

// Init wires optional high-scale extensions (Redis Cluster + reflection-free
// hash codecs, 64-shard batched SQL updater, PostgreSQL/MySQL read replicas)
// when SCALE_MODE=true. When SCALE_MODE is false (default), Init is a strict
// no-op so upstream main behavior remains 100% intact.
func Init() error {
	mu.Lock()
	defer mu.Unlock()

	if initialized {
		return nil
	}

	cfg := scaleconfig.Load()
	if !cfg.Enabled {
		activeConfig = cfg
		initialized = false
		return nil
	}
	if err := cfg.Validate(); err != nil {
		return err
	}

	var (
		hooks            []func(context.Context) error
		prevRDB          = common.RDB
		prevRedisEnabled = common.RedisEnabled
		swappedRDB       bool
		newDorisClient   *doris.Client
		succeeded        bool
	)
	defer func() {
		if succeeded {
			return
		}
		if swappedRDB {
			common.RDB = prevRDB
			common.RedisEnabled = prevRedisEnabled
		}
		rollbackCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		for i := len(hooks) - 1; i >= 0; i-- {
			if err := hooks[i](rollbackCtx); err != nil {
				common.SysError(common.LogText("scale extension rollback error: %s", err.Error()))
			}
		}
	}()

	// 1. Optional Redis Cluster upgrade.
	if len(cfg.RedisClusterAddrs) > 0 {
		client, err := rediscluster.NewClient(cfg.RedisClusterAddrs)
		if err != nil {
			return err
		}
		if client != nil {
			common.RDB = client
			common.RedisEnabled = true
			swappedRDB = true
			hooks = append(hooks, func(context.Context) error {
				// Flip RedisEnabled off first and leave common.RDB non-nil so live
				// background goroutines receive redis.ErrClosed instead of panicking.
				if common.RDB == client {
					common.RedisEnabled = false
				}
				return client.Close()
			})
		}
	}

	// 2. Reflection-free Redis hash codecs for UserBase and Token.
	uninstallCodecs := rediscluster.InstallFastCodecs()
	hooks = append(hooks, func(context.Context) error {
		uninstallCodecs()
		return nil
	})

	// 3. 64-shard multi-row batch SQL updater (replaces serial per-ID loop).
	flushInterval := time.Duration(common.GetEnvOrDefault("SCALE_BATCH_INTERVAL_SECONDS", 2)) * time.Second
	updater := batchsql.NewUpdater(flushInterval)
	restoreBatchHooks := model.SetBatchHooks(
		updater.Record,
		func(stores []map[int]int) bool {
			return updater.FlushStores(model.DB, stores)
		},
		func() {
			updater.Flush(model.DB)
		},
	)
	updater.Start()
	hooks = append(hooks, func(ctx context.Context) error {
		// Unhook before Shutdown so concurrent addNewRecord calls do not land in a
		// draining/stopped shard map and get silently dropped.
		restoreBatchHooks()
		return updater.Shutdown(ctx)
	})

	// 4. Optional Read Replica pool.
	if len(cfg.SQLReadReplicaDSNs) > 0 {
		closeReplica, err := replica.Init(cfg.SQLReadReplicaDSNs)
		if err != nil {
			return err
		}
		if closeReplica != nil {
			hooks = append(hooks, closeReplica)
		}
	}

	// 5. Optional Kafka async log sink (dual or kafka_only).
	kafkaActive := false
	if cfg.LogSinkMode == scaleconfig.LogSinkModeDual || cfg.LogSinkMode == scaleconfig.LogSinkModeKafkaOnly {
		producer, err := kafkalog.NewProducer(cfg.KafkaBrokers, cfg.KafkaLogTopic)
		if err != nil {
			return err
		}
		prevLogSink := model.LogSink
		model.LogSink = kafkalog.NewLogSink(
			cfg.LogSinkMode,
			producer.Publish,
			func(log *model.Log) error {
				return model.LOG_DB.Create(log).Error
			},
		)
		kafkaActive = true
		hooks = append(hooks, func(ctx context.Context) error {
			// Restore LogSink before Shutdown sets p.closed=true so logs emitted
			// during the flush window are not dropped.
			model.LogSink = prevLogSink
			return producer.Shutdown(ctx)
		})
	}

	// 6. Optional Apache Doris query client & dashboard/log read hooks.
	dorisActive := false
	dorisReadActive := false
	if cfg.DorisDSN != "" {
		dorisClient, err := doris.Open(cfg.DorisDSN)
		if err != nil {
			return err
		}
		newDorisClient = dorisClient
		dorisActive = true
		hooks = append(hooks, func(context.Context) error {
			return dorisClient.Close()
		})

		if cfg.DorisReadEnabled {
			prevLogAll := model.LogQueryAllHook
			prevLogUser := model.LogQueryUserHook
			prevLogStat := model.LogStatHook
			prevLogUserStat := model.LogUserStatHook
			prevQuotaByUser := model.QuotaDataByUserHook
			prevQuotaAll := model.QuotaDataAllHook

			toDorisFilter := func(userID int, f model.LogFilter, startIdx, num int) doris.LogQueryFilter {
				return doris.LogQueryFilter{
					StartUnix:         f.StartTimestamp,
					EndUnix:           f.EndTimestamp,
					UserID:            userID,
					Type:              f.Type,
					Username:          f.Username,
					ModelName:         f.ModelName,
					TokenName:         f.TokenName,
					ChannelID:         f.Channel,
					Group:             f.Group,
					RequestID:         f.RequestId,
					UpstreamRequestID: f.UpstreamRequestId,
					Offset:            startIdx,
					Limit:             num,
				}
			}

			model.LogQueryAllHook = func(filter model.LogFilter, startIdx int, num int) ([]*model.Log, int64, error) {
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				logs, total, err := dorisClient.QueryLogs(ctx, toDorisFilter(0, filter, startIdx, num))
				return logs, total, sanitizeDorisError(err, "Failed to query logs")
			}
			model.LogQueryUserHook = func(userId int, filter model.LogFilter, startIdx int, num int) ([]*model.Log, int64, error) {
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				logs, total, err := dorisClient.QueryLogs(ctx, toDorisFilter(userId, filter, startIdx, num))
				return logs, total, sanitizeDorisError(err, "Failed to query logs")
			}
			model.LogStatHook = func(logType int, startTimestamp int64, endTimestamp int64, modelName string, username string, tokenName string, channel int, group string) (model.Stat, error) {
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				stat, err := dorisClient.SumUsedQuota(ctx, logType, startTimestamp, endTimestamp, modelName, username, tokenName, channel, group)
				return stat, sanitizeDorisError(err, "Failed to query statistics")
			}
			model.LogUserStatHook = func(userId int, startTimestamp, endTimestamp int64, modelName, tokenName string, channel int, group string) (model.Stat, error) {
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				stat, err := dorisClient.SumUserUsedQuota(ctx, userId, startTimestamp, endTimestamp, modelName, tokenName, channel, group)
				return stat, sanitizeDorisError(err, "Failed to query statistics")
			}
			model.QuotaDataByUserHook = func(userId int, username string, startTime int64, endTime int64) ([]*model.QuotaData, error) {
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				data, err := dorisClient.QueryQuotaDataForDashboard(ctx, userId, username, startTime, endTime)
				return data, sanitizeDorisError(err, "Failed to query statistics")
			}
			model.QuotaDataAllHook = func(startTime int64, endTime int64) ([]*model.QuotaData, error) {
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				data, err := dorisClient.QueryQuotaDataForDashboard(ctx, 0, "", startTime, endTime)
				return data, sanitizeDorisError(err, "Failed to query statistics")
			}
			dorisReadActive = true
			hooks = append(hooks, func(context.Context) error {
				model.LogQueryAllHook = prevLogAll
				model.LogQueryUserHook = prevLogUser
				model.LogStatHook = prevLogStat
				model.LogUserStatHook = prevLogUserStat
				model.QuotaDataByUserHook = prevQuotaByUser
				model.QuotaDataAllHook = prevQuotaAll
				return nil
			})
		}
	}

	if swappedRDB && prevRDB != nil {
		_ = prevRDB.Close()
	}
	shutdownHooks = append(shutdownHooks, hooks...)
	activeDoris = newDorisClient
	activeConfig = cfg
	initialized = true
	succeeded = true
	common.SysLog(common.LogText(
		"scale extension enabled: log_sink_mode=%s kafka_sink=%v doris_connected=%v doris_read=%v doris_retention=%dd/%dd ranking_retention=%dd redis_cluster=%v read_replicas=%d",
		cfg.LogSinkMode, kafkaActive, dorisActive, dorisReadActive, cfg.DorisLogHotDays, cfg.DorisLogTotalDays, cfg.DorisRankingDays,
		len(cfg.RedisClusterAddrs) > 0, len(cfg.SQLReadReplicaDSNs),
	))
	return nil
}

// RegisterShutdown registers a cleanup callback executed in LIFO order during
// graceful server shutdown.
func RegisterShutdown(fn func(context.Context) error) {
	if fn == nil {
		return
	}
	mu.Lock()
	defer mu.Unlock()
	shutdownHooks = append(shutdownHooks, fn)
}

// Shutdown drains and closes all initialized scale extension resources.
func Shutdown(ctx context.Context) error {
	mu.Lock()
	if !initialized && len(shutdownHooks) == 0 {
		mu.Unlock()
		return nil
	}
	hooks := shutdownHooks
	shutdownHooks = nil
	activeDoris = nil
	initialized = false
	mu.Unlock()

	var errs []error
	for i := len(hooks) - 1; i >= 0; i-- {
		if err := hooks[i](ctx); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
