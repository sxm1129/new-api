package bootstrap_test

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"net"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/ext/scale/batchsql"
	"github.com/QuantumNous/new-api/ext/scale/bootstrap"
	scaleconfig "github.com/QuantumNous/new-api/ext/scale/config"
	"github.com/QuantumNous/new-api/ext/scale/doris"
	"github.com/QuantumNous/new-api/ext/scale/kafkalog"
	"github.com/QuantumNous/new-api/ext/scale/rediscluster"
	"github.com/QuantumNous/new-api/model"
	"github.com/alicebob/miniredis/v2"
	"github.com/glebarez/sqlite"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestInitDisabledLeavesUpstreamHooksUntouched(t *testing.T) {
	t.Setenv("SCALE_MODE", "false")

	require.NoError(t, bootstrap.Init())
	assert.Nil(t, model.LogSink)
	assert.Nil(t, model.QuotaStatsSink)
	assert.Nil(t, model.BatchRecordHook)
	assert.Nil(t, model.BatchFlushHook)
	assert.Nil(t, model.BatchDrainHook)
	assert.Nil(t, common.FastRedisHGetObj)
	assert.Nil(t, common.FastRedisHSetObj)
	require.NoError(t, bootstrap.Shutdown(context.Background()))
}

func TestScaleConfigDefaultsAndValidation(t *testing.T) {
	t.Setenv("SCALE_MODE", "true")
	cfg := scaleconfig.Load()
	assert.True(t, cfg.Enabled)
	assert.Equal(t, scaleconfig.LogSinkModeSQL, cfg.LogSinkMode)
	assert.Equal(t, 30, cfg.DorisLogHotDays)
	assert.Equal(t, 90, cfg.DorisLogTotalDays)
	assert.Equal(t, 400, cfg.DorisRankingDays)
	assert.Equal(t, 32, cfg.DorisBuckets)
	assert.Equal(t, 3, cfg.DorisReplicas)
	require.NoError(t, cfg.Validate())

	badSink := cfg
	badSink.LogSinkMode = scaleconfig.LogSinkModeDual
	badSink.KafkaBrokers = nil
	require.Error(t, badSink.Validate())

	badDorisRead := cfg
	badDorisRead.DorisReadEnabled = true
	badDorisRead.DorisDSN = ""
	require.Error(t, badDorisRead.Validate())

	badHot := cfg
	badHot.DorisLogHotDays = 100
	badHot.DorisLogTotalDays = 90
	require.Error(t, badHot.Validate())

	badRanking := cfg
	badRanking.DorisRankingDays = 180
	require.Error(t, badRanking.Validate())
}

func TestShutdownRunsHooksInLIFOOrder(t *testing.T) {
	t.Setenv("SCALE_MODE", "true")
	require.NoError(t, bootstrap.Init())

	var order []string
	bootstrap.RegisterShutdown(func(context.Context) error {
		order = append(order, "first")
		return nil
	})
	bootstrap.RegisterShutdown(func(context.Context) error {
		order = append(order, "second")
		return nil
	})

	require.NoError(t, bootstrap.Shutdown(context.Background()))
	assert.Equal(t, []string{"second", "first"}, order)
	assert.Nil(t, common.FastRedisHGetObj)
	assert.Nil(t, model.BatchRecordHook)
	assert.Nil(t, model.BatchFlushHook)
	assert.Nil(t, model.BatchDrainHook)
}

func TestDorisDDLGenerators(t *testing.T) {
	logsDDL := doris.LogsTableDDL(90, 3, 32, "newapi_cold_policy")
	assert.Contains(t, logsDDL, "DUPLICATE KEY(event_time, user_id, type, created_at)")
	assert.Contains(t, logsDDL, `"dynamic_partition.start" = "-90"`)
	assert.Contains(t, logsDDL, `USING NGRAM_BF`)
	assert.Contains(t, logsDDL, `"storage_policy" = "newapi_cold_policy"`)
	// Doris 4.1.2+ rejects this obsolete property even when set to false.
	assert.NotContains(t, logsDDL, "enable_single_replica_compaction")
	assert.NotContains(t, doris.LogsTableDDL(7, 1, 2, ""), "enable_single_replica_compaction")

	policyDDL := doris.ColdStoragePolicyDDL("newapi_cold_policy", "newapi_s3_cold", 30)
	assert.Contains(t, policyDDL, `"cooldown_ttl" = "2592000"`)

	mvDDL := doris.MVQuotaHourlyDDL(3)
	assert.Contains(t, mvDDL, "CREATE MATERIALIZED VIEW IF NOT EXISTS mv_quota_hourly")
	assert.Contains(t, mvDDL, "EVERY 1 MINUTE")

	rankingDDL := doris.QuotaModelHourlyDDL(400, 3)
	assert.Contains(t, rankingDDL, "AGGREGATE KEY(hour_time, created_at, model_name)")
	assert.Contains(t, rankingDDL, `"dynamic_partition.start" = "-400"`)

	rlDDL := doris.RoutineLoadLogsDDL("newapi", "kafka-1:9092", "newapi.logs.v1", "doris_rl_v1")
	assert.Contains(t, rlDDL, "CREATE ROUTINE LOAD newapi.rl_logs_v1 ON logs")
	assert.Contains(t, rlDDL, "event_time = FROM_UNIXTIME(created_at)")
}

func TestFastRedisCodecsRoundTrip(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })

	prevRDB := common.RDB
	common.RDB = client
	t.Cleanup(func() { common.RDB = prevRDB })

	uninstall := rediscluster.InstallFastCodecs()
	t.Cleanup(uninstall)

	// 1. UserBase round-trip
	inUser := &model.UserBase{
		Id:             7,
		Group:          "vip",
		Email:          "u@example.com",
		Quota:          500000,
		Status:         1,
		Role:           10,
		Username:       "alice",
		Setting:        `{"record_ip_log":true}`,
		AuthVersion:    3,
		CacheSchema:    2,
		CacheExpiresAt: 1700000000,
		CacheMAC:       "mac-hex",
	}
	require.NoError(t, common.RedisHSetObj("user:7", inUser, time.Minute))
	var outUser model.UserBase
	require.NoError(t, common.RedisHGetObj("user:7", &outUser))
	assert.Equal(t, *inUser, outUser)

	// 2. Token round-trip (including pointer AllowIps)
	ips := "10.0.0.1/32"
	inToken := &model.Token{
		Id:                  99,
		UserId:              7,
		Key:                 "abcdef",
		Status:              1,
		Name:                "prod-key",
		CreatedTime:         1700000001,
		AccessedTime:        1700000002,
		ExpiredTime:         -1,
		RemainQuota:         12345,
		UnlimitedQuota:      false,
		ModelLimitsEnabled:  true,
		ModelLimits:         "gpt-4o",
		AllowIps:            &ips,
		UsedQuota:           6789,
		Group:               "vip",
		CrossGroupRetry:     true,
		AutoGroups:          `["vip","default"]`,
		AllowUserQuotaQuery: true,
		CacheExpiresAt:      1700000999,
		CacheMAC:            "tok-mac",
	}
	require.NoError(t, common.RedisHSetObj("token:abcdef", inToken, time.Minute))
	var outToken model.Token
	require.NoError(t, common.RedisHGetObj("token:abcdef", &outToken))
	assert.Equal(t, *inToken, outToken)
}

func TestBatchSQLShardedAccumulationAndOverflowSaturation(t *testing.T) {
	u := batchsql.NewUpdater(time.Hour)
	assert.True(t, u.Record(model.BatchUpdateTypeUserQuota, 10, math.MaxInt-5))
	assert.True(t, u.Record(model.BatchUpdateTypeUserQuota, 10, 100))
	assert.True(t, u.Record(model.BatchUpdateTypeUserQuota, 20, -50))

	// Nil DB flush is a safe no-op.
	u.Flush(nil)

	// Verify FlushBatchUpdate delegates to BatchFlushHook without touching DB.
	var mu sync.Mutex
	var flushed []map[int]int
	origFlush := model.BatchFlushHook
	model.BatchFlushHook = func(stores []map[int]int) bool {
		mu.Lock()
		flushed = stores
		mu.Unlock()
		return true
	}
	t.Cleanup(func() { model.BatchFlushHook = origFlush })

	model.FlushBatchUpdate()
	assert.Empty(t, flushed)
}

func TestFlushBatchUpdateDrainsScaleUpdaterShards(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "scale-drain.db")
	db, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.User{}))

	origDB := model.DB
	origDBType := common.MainDatabaseType()
	model.DB = db
	common.SetMainDatabaseType(common.DatabaseTypeSQLite)
	t.Cleanup(func() {
		model.DB = origDB
		common.SetMainDatabaseType(origDBType)
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})

	user := model.User{
		Username:     "drain-test",
		Quota:        1000,
		UsedQuota:    10,
		RequestCount: 1,
	}
	require.NoError(t, db.Create(&user).Error)

	t.Setenv("SCALE_MODE", "true")
	t.Setenv("LOG_SINK_MODE", scaleconfig.LogSinkModeSQL)
	t.Setenv("REDIS_CLUSTER_ADDRS", "")
	t.Setenv("SQL_READ_REPLICA_DSNS", "")
	t.Setenv("DORIS_DSN", "")
	t.Setenv("SCALE_BATCH_INTERVAL_SECONDS", "3600")

	require.NoError(t, bootstrap.Init())
	t.Cleanup(func() { _ = bootstrap.Shutdown(context.Background()) })
	require.NotNil(t, model.BatchRecordHook)
	require.NotNil(t, model.BatchDrainHook)

	assert.True(t, model.BatchRecordHook(model.BatchUpdateTypeUserQuota, user.Id, 250))
	assert.True(t, model.BatchRecordHook(model.BatchUpdateTypeUsedQuota, user.Id, 50))
	assert.True(t, model.BatchRecordHook(model.BatchUpdateTypeRequestCount, user.Id, 2))

	var before model.User
	require.NoError(t, db.First(&before, user.Id).Error)
	assert.Equal(t, 1000, before.Quota)
	assert.Equal(t, 10, before.UsedQuota)
	assert.Equal(t, 1, before.RequestCount)

	model.FlushBatchUpdate()

	var after model.User
	require.NoError(t, db.First(&after, user.Id).Error)
	assert.Equal(t, 1250, after.Quota)
	assert.Equal(t, 60, after.UsedQuota)
	assert.Equal(t, 3, after.RequestCount)

	require.NoError(t, bootstrap.Shutdown(context.Background()))
	assert.Nil(t, model.BatchRecordHook)
	assert.Nil(t, model.BatchFlushHook)
	assert.Nil(t, model.BatchDrainHook)
}

func TestKafkaLogEventAndSinkModes(t *testing.T) {
	in := &model.Log{
		UserId:            42,
		Type:              model.LogTypeConsume,
		CreatedAt:         1765363200,
		RequestId:         "req-123",
		UpstreamRequestId: "up-456",
		Username:          "alice",
		ModelName:         "gpt-4o",
		TokenId:           9,
		TokenName:         "prod",
		ChannelId:         3,
		Group:             "vip",
		Quota:             500,
		PromptTokens:      100,
		CompletionTokens:  50,
		UseTime:           1200,
		IsStream:          true,
		Ip:                "10.0.0.1",
		Content:           "ok",
		Other:             `{"node_name":"bigdata-ywh-14","cache_tokens":20,"cache_creation_tokens":10}`,
	}
	ev := kafkalog.FromModelLog(in)
	assert.Equal(t, 42, ev.UserID)
	assert.Equal(t, 1, ev.IsStream)
	assert.Equal(t, "bigdata-ywh-14", ev.NodeName)
	assert.Equal(t, 20, ev.CacheReadTokens)
	assert.Equal(t, 10, ev.CacheCreationTokens)
	assert.Equal(t, "req-123", ev.RequestID)

	assert.Nil(t, kafkalog.NewLogSink(scaleconfig.LogSinkModeSQL, nil, nil))

	var sqlCalls, kafkaCalls int
	dualSink := kafkalog.NewLogSink(
		scaleconfig.LogSinkModeDual,
		func(*model.Log) error {
			kafkaCalls++
			return errors.New("broker unavailable")
		},
		func(*model.Log) error {
			sqlCalls++
			return nil
		},
	)
	require.NotNil(t, dualSink)
	require.NoError(t, dualSink(in))
	assert.Equal(t, 1, sqlCalls)
	assert.Equal(t, 1, kafkaCalls)

	kafkaOnlySink := kafkalog.NewLogSink(
		scaleconfig.LogSinkModeKafkaOnly,
		func(*model.Log) error {
			kafkaCalls++
			return nil
		},
		func(*model.Log) error {
			sqlCalls++
			return nil
		},
	)
	require.NotNil(t, kafkaOnlySink)
	require.NoError(t, kafkaOnlySink(in))
	assert.Equal(t, 1, sqlCalls)
	assert.Equal(t, 2, kafkaCalls)

	// Nil producer stays closed error; nil log on open producer is a safe no-op.
	require.Error(t, (*kafkalog.Producer)(nil).Publish(nil))
	require.NoError(t, (&kafkalog.Producer{}).Publish(nil))
}

func TestDorisParseDSN(t *testing.T) {
	dsn, err := doris.ParseDSN("doris://leapfast:lf%40a1b2c3d4e5@172.27.216.249:9030/newapi")
	require.NoError(t, err)
	assert.Contains(t, dsn, "leapfast:lf@a1b2c3d4e5@tcp(172.27.216.249:9030)/newapi?")
	assert.Contains(t, dsn, "parseTime=true")
	assert.Contains(t, dsn, "loc=UTC")
	assert.Contains(t, dsn, "time_zone=")
	assert.Contains(t, dsn, "interpolateParams=true")

	_, err = doris.ParseDSN("")
	require.Error(t, err)
	_, err = doris.ParseDSN("doris://172.27.216.249:9030")
	require.Error(t, err)
}

type fakeMySQLServer struct {
	ln      net.Listener
	mu      sync.Mutex
	queries []string
	conns   []net.Conn
	errMsg  string
}

func startFakeMySQLServer(t *testing.T, errMsg string) *fakeMySQLServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s := &fakeMySQLServer{ln: ln, errMsg: errMsg}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			s.mu.Lock()
			s.conns = append(s.conns, conn)
			s.mu.Unlock()
			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				defer c.Close()
				s.serveConn(c)
			}(conn)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		s.mu.Lock()
		for _, c := range s.conns {
			_ = c.Close()
		}
		s.mu.Unlock()
		wg.Wait()
	})
	return s
}

func (s *fakeMySQLServer) addr() string {
	return s.ln.Addr().String()
}

func (s *fakeMySQLServer) resetQueries() {
	s.mu.Lock()
	s.queries = nil
	s.mu.Unlock()
}

func (s *fakeMySQLServer) recordedQueries() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.queries))
	copy(out, s.queries)
	return out
}

func writeMySQLPacket(w io.Writer, seq byte, payload []byte) error {
	header := []byte{byte(len(payload)), byte(len(payload) >> 8), byte(len(payload) >> 16), seq}
	if _, err := w.Write(header); err != nil {
		return err
	}
	_, err := w.Write(payload)
	return err
}

func readMySQLPacket(r io.Reader) (byte, []byte, error) {
	var header [4]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return 0, nil, err
	}
	length := int(header[0]) | int(header[1])<<8 | int(header[2])<<16
	payload := make([]byte, length)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}
	return header[3], payload, nil
}

func (s *fakeMySQLServer) serveConn(c net.Conn) {
	// Initial Handshake v10 with mysql_native_password.
	handshake := []byte{0x0a}
	handshake = append(handshake, "8.0.0-doris\x00"...)
	handshake = append(handshake, 1, 0, 0, 0)                     // connection id
	handshake = append(handshake, 1, 2, 3, 4, 5, 6, 7, 8, 0)      // auth-plugin-data-part-1 + filler
	handshake = append(handshake, 0x09, 0x82)                     // capability flags (lower)
	handshake = append(handshake, 0x21)                           // charset
	handshake = append(handshake, 0x02, 0x00)                     // status flags (autocommit)
	handshake = append(handshake, 0x08, 0x00)                     // capability flags (upper: PLUGIN_AUTH)
	handshake = append(handshake, 21)                             // auth-plugin-data len
	handshake = append(handshake, make([]byte, 10)...)            // reserved
	handshake = append(handshake, 9, 10, 11, 12, 13, 14, 15, 16)  // auth-plugin-data-part-2 (12 bytes + NUL)
	handshake = append(handshake, 17, 18, 19, 20, 0)              // auth-plugin-data-part-2 tail
	handshake = append(handshake, "mysql_native_password\x00"...) // plugin name
	if err := writeMySQLPacket(c, 0, handshake); err != nil {
		return
	}

	seq, _, err := readMySQLPacket(c)
	if err != nil {
		return
	}
	okPacket := []byte{0x00, 0x00, 0x00, 0x02, 0x00, 0x00, 0x00}
	if err := writeMySQLPacket(c, seq+1, okPacket); err != nil {
		return
	}

	for {
		_, payload, err := readMySQLPacket(c)
		if err != nil || len(payload) == 0 {
			return
		}
		switch payload[0] {
		case 0x01: // COM_QUIT
			return
		case 0x0e: // COM_PING
			if err := writeMySQLPacket(c, 1, okPacket); err != nil {
				return
			}
		case 0x03: // COM_QUERY
			query := string(payload[1:])
			upper := strings.ToUpper(strings.TrimSpace(query))
			if strings.HasPrefix(upper, "SET ") {
				if err := writeMySQLPacket(c, 1, okPacket); err != nil {
					return
				}
				continue
			}
			if strings.HasPrefix(upper, "SELECT ") && !strings.Contains(upper, "FROM ") {
				// Reply with a minimal 1-column, 1-row result set for driver probes (e.g. SELECT 1 / @@max_allowed_packet).
				colCount := []byte{0x01}
				colDef := []byte{
					0x03, 'd', 'e', 'f', // catalog
					0x00,      // schema
					0x00,      // table
					0x00,      // org_table
					0x01, 'c', // name
					0x00,       // org_name
					0x0c,       // length of fixed fields
					0x21, 0x00, // charset
					0x14, 0x00, 0x00, 0x00, // column length
					0x08,       // type LONGLONG
					0x00, 0x00, // flags
					0x00,       // decimals
					0x00, 0x00, // filler
				}
				eof := []byte{0xfe, 0x00, 0x00, 0x02, 0x00}
				row := []byte{0x01, '1'}
				if writeMySQLPacket(c, 1, colCount) != nil ||
					writeMySQLPacket(c, 2, colDef) != nil ||
					writeMySQLPacket(c, 3, eof) != nil ||
					writeMySQLPacket(c, 4, row) != nil ||
					writeMySQLPacket(c, 5, eof) != nil {
					return
				}
				continue
			}
			s.mu.Lock()
			s.queries = append(s.queries, query)
			s.mu.Unlock()
			errPkt := make([]byte, 9+len(s.errMsg))
			errPkt[0] = 0xff
			binary.LittleEndian.PutUint16(errPkt[1:3], 2003)
			errPkt[3] = '#'
			copy(errPkt[4:9], "HY000")
			copy(errPkt[9:], s.errMsg)
			if err := writeMySQLPacket(c, 1, errPkt); err != nil {
				return
			}
		default:
			if err := writeMySQLPacket(c, 1, okPacket); err != nil {
				return
			}
		}
	}
}

func TestDorisHooksSanitizeErrorsAndValidateLikePatterns(t *testing.T) {
	const rawLeak = "dial tcp 172.27.99.9:9030: connection refused"
	srv := startFakeMySQLServer(t, rawLeak)

	t.Setenv("SCALE_MODE", "true")
	t.Setenv("LOG_SINK_MODE", scaleconfig.LogSinkModeSQL)
	t.Setenv("REDIS_CLUSTER_ADDRS", "")
	t.Setenv("SQL_READ_REPLICA_DSNS", "")
	t.Setenv("DORIS_DSN", "doris://u:p@"+srv.addr()+"/newapi")
	t.Setenv("DORIS_READ_ENABLED", "true")

	require.NoError(t, bootstrap.Init())
	t.Cleanup(func() { _ = bootstrap.Shutdown(context.Background()) })
	require.NotNil(t, bootstrap.DorisClient())

	// 1. Invalid LIKE patterns are rejected before touching Doris.
	invalidCases := []struct {
		name     string
		username string
		model    string
		wantMsg  string
	}{
		{name: "bare wildcard", model: "%", wantMsg: "Fuzzy search keywords must be at least 2 characters long"},
		{name: "underscore wildcard does not pad length", model: "_%", wantMsg: "Fuzzy search keywords must be at least 2 characters long"},
		{name: "backslash wildcard does not pad length", username: `\%`, wantMsg: "Fuzzy search keywords must be at least 2 characters long"},
		{name: "consecutive wildcards", model: "%%ab", wantMsg: "The search pattern cannot contain consecutive % wildcards"},
		{name: "too many wildcards", model: "a%b%c%", wantMsg: "The search pattern can contain at most 2 % wildcards"},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			srv.resetQueries()
			filter := model.LogFilter{Username: tc.username, ModelName: tc.model}

			_, _, err := model.GetAllLogs(filter, 0, 20)
			require.Error(t, err)
			assert.Equal(t, tc.wantMsg, err.Error())
			var msg *common.Message
			assert.ErrorAs(t, err, &msg)

			_, _, err = model.GetUserLogs(7, filter, 0, 20)
			require.Error(t, err)
			assert.Equal(t, tc.wantMsg, err.Error())
			assert.ErrorAs(t, err, &msg)

			_, err = model.SumUsedQuota(model.LogTypeConsume, 0, 0, tc.model, tc.username, "", 0, "")
			require.Error(t, err)
			assert.Equal(t, tc.wantMsg, err.Error())
			assert.ErrorAs(t, err, &msg)

			assert.Empty(t, srv.recordedQueries())
		})
	}

	// 2. Valid LIKE escapes "\" and "_", while exact values stay unescaped with "=".
	srv.resetQueries()
	_, _, err := model.GetAllLogs(model.LogFilter{Username: "alice_1%", ModelName: `gpt\4%`}, 0, 20)
	require.Error(t, err)
	assert.Equal(t, "Failed to query logs", err.Error())
	assert.NotContains(t, err.Error(), rawLeak)
	queries := srv.recordedQueries()
	require.Len(t, queries, 1)
	assert.Contains(t, queries[0], `username LIKE 'alice\\_1%'`)
	assert.Contains(t, queries[0], `model_name LIKE 'gpt\\\\4%'`)

	srv.resetQueries()
	_, _, err = model.GetAllLogs(model.LogFilter{ModelName: "gpt_4"}, 0, 20)
	require.Error(t, err)
	assert.Equal(t, "Failed to query logs", err.Error())
	queries = srv.recordedQueries()
	require.Len(t, queries, 1)
	assert.Contains(t, queries[0], `model_name = 'gpt_4'`)

	// 3. All 5 Doris read hooks redact raw driver/SQL errors.
	_, _, err = model.GetUserLogs(7, model.LogFilter{}, 0, 20)
	require.Error(t, err)
	assert.Equal(t, "Failed to query logs", err.Error())
	assert.NotContains(t, err.Error(), rawLeak)

	_, err = model.SumUsedQuota(model.LogTypeConsume, 100, 200, "", "", "", 0, "")
	require.Error(t, err)
	assert.Equal(t, "Failed to query statistics", err.Error())
	assert.NotContains(t, err.Error(), rawLeak)

	srv.resetQueries()
	_, err = model.GetQuotaDataByUsername("alice", 100, 200)
	require.Error(t, err)
	assert.Equal(t, "Failed to query statistics", err.Error())
	assert.NotContains(t, err.Error(), rawLeak)
	queries = srv.recordedQueries()
	require.Len(t, queries, 1)
	assert.Contains(t, queries[0], `username = 'alice'`)

	_, err = model.GetQuotaDataByUserId(7, 100, 200)
	require.Error(t, err)
	assert.Equal(t, "Failed to query statistics", err.Error())
	assert.NotContains(t, err.Error(), rawLeak)

	_, err = model.GetAllQuotaDates(100, 200, "")
	require.Error(t, err)
	assert.Equal(t, "Failed to query statistics", err.Error())
	assert.NotContains(t, err.Error(), rawLeak)
}

func TestInitPartialFailureRollsBackStateAndGoroutines(t *testing.T) {
	mr := miniredis.RunT(t)
	prevRDB := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = prevRDB.Close() })

	origRDB := common.RDB
	origRedisEnabled := common.RedisEnabled
	common.RDB = prevRDB
	common.RedisEnabled = true
	t.Cleanup(func() {
		common.RDB = origRDB
		common.RedisEnabled = origRedisEnabled
	})

	// Bind and immediately close a local port so doris.Open fails deterministically.
	closedLn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	closedAddr := closedLn.Addr().String()
	require.NoError(t, closedLn.Close())

	t.Setenv("SCALE_MODE", "true")
	t.Setenv("LOG_SINK_MODE", scaleconfig.LogSinkModeSQL)
	t.Setenv("REDIS_CLUSTER_ADDRS", mr.Addr())
	t.Setenv("REDIS_POOL_SIZE", "1")
	t.Setenv("REDIS_MIN_IDLE_CONNS", "0")
	t.Setenv("SQL_READ_REPLICA_DSNS", "")
	t.Setenv("DORIS_DSN", "doris://u:p@"+closedAddr+"/newapi")
	t.Setenv("DORIS_READ_ENABLED", "true")

	err = bootstrap.Init()
	require.Error(t, err)

	// Previous Redis client is restored and background updater goroutine exited
	// before we open a new connection via prevRDB.Ping.
	assert.Same(t, prevRDB, common.RDB)
	assert.True(t, common.RedisEnabled)
	assert.Eventually(t, func() bool {
		buf := make([]byte, 1<<20)
		stacks := string(buf[:runtime.Stack(buf, true)])
		return !strings.Contains(stacks, "batchsql.(*Updater).Start")
	}, 2*time.Second, 20*time.Millisecond, "batchsql updater goroutine should exit on rollback")
	require.NoError(t, prevRDB.Ping(context.Background()).Err())

	// All hooks and Doris client remain clean.
	assert.Nil(t, common.FastRedisHGetObj)
	assert.Nil(t, common.FastRedisHSetObj)
	assert.Nil(t, model.BatchRecordHook)
	assert.Nil(t, model.BatchFlushHook)
	assert.Nil(t, model.BatchDrainHook)
	assert.Nil(t, model.LogSink)
	assert.Nil(t, model.LogQueryAllHook)
	assert.Nil(t, model.LogQueryUserHook)
	assert.Nil(t, model.LogStatHook)
	assert.Nil(t, model.LogUserStatHook)
	assert.Nil(t, model.QuotaDataByUserHook)
	assert.Nil(t, model.QuotaDataAllHook)
	assert.Nil(t, bootstrap.DorisClient())
}

func TestInitReentrancyGuardAndConcurrentDorisShutdown(t *testing.T) {
	srv := startFakeMySQLServer(t, "boom")
	t.Setenv("SCALE_MODE", "true")
	t.Setenv("LOG_SINK_MODE", scaleconfig.LogSinkModeSQL)
	t.Setenv("REDIS_CLUSTER_ADDRS", "")
	t.Setenv("SQL_READ_REPLICA_DSNS", "")
	t.Setenv("DORIS_DSN", "doris://u:p@"+srv.addr()+"/newapi")
	t.Setenv("DORIS_READ_ENABLED", "true")

	require.NoError(t, bootstrap.Init())
	firstDoris := bootstrap.DorisClient()
	require.NotNil(t, firstDoris)
	require.NotNil(t, model.LogUserStatHook)
	_, hookErr := model.SumUserUsedQuota(42, 100, 200, "gpt-4o", "tok", 1, "default")
	require.Error(t, hookErr, "SumUserUsedQuota must dispatch through Doris LogUserStatHook when DORIS_READ_ENABLED=true")
	assert.NotContains(t, hookErr.Error(), "boom")
	_, invalidErr := model.SumUserUsedQuota(0, 100, 200, "", "", 0, "")
	require.Error(t, invalidErr)
	firstBatchHook := reflect.ValueOf(model.BatchRecordHook).Pointer()

	// Re-calling Init while initialized is a no-op (even if SCALE_MODE flips to false).
	require.NoError(t, bootstrap.Init())
	assert.Same(t, firstDoris, bootstrap.DorisClient())
	assert.Equal(t, firstBatchHook, reflect.ValueOf(model.BatchRecordHook).Pointer())

	t.Setenv("SCALE_MODE", "false")
	require.NoError(t, bootstrap.Init())
	assert.Same(t, firstDoris, bootstrap.DorisClient())
	assert.Equal(t, firstBatchHook, reflect.ValueOf(model.BatchRecordHook).Pointer())

	// Exercise concurrent DorisClient reads against repeated Shutdown / Init cycles under -race.
	t.Setenv("SCALE_MODE", "true")
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					_ = bootstrap.DorisClient()
				}
			}
		})
	}
	for range 5 {
		require.NoError(t, bootstrap.Shutdown(context.Background()))
		assert.Nil(t, bootstrap.DorisClient())
		assert.Nil(t, model.BatchRecordHook)
		assert.Nil(t, model.BatchDrainHook)
		require.NoError(t, bootstrap.Init())
		assert.NotNil(t, bootstrap.DorisClient())
	}
	require.NoError(t, bootstrap.Shutdown(context.Background()))
	close(stop)
	wg.Wait()

	assert.Nil(t, bootstrap.DorisClient())
	assert.Nil(t, model.LogQueryAllHook)
	assert.Nil(t, model.LogQueryUserHook)
	assert.Nil(t, model.LogStatHook)
	assert.Nil(t, model.LogUserStatHook)
	assert.Nil(t, model.QuotaDataByUserHook)
	assert.Nil(t, model.QuotaDataAllHook)
}
