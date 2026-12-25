package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestShouldInitStandaloneRedis(t *testing.T) {
	t.Run("scale disabled initializes standalone", func(t *testing.T) {
		t.Setenv("SCALE_MODE", "false")
		t.Setenv("REDIS_CLUSTER_ADDRS", "127.0.0.1:6379")
		assert.True(t, shouldInitStandaloneRedis())
	})

	t.Run("scale enabled without cluster addrs initializes standalone", func(t *testing.T) {
		t.Setenv("SCALE_MODE", "true")
		t.Setenv("REDIS_CLUSTER_ADDRS", "")
		assert.True(t, shouldInitStandaloneRedis())
	})

	t.Run("scale enabled with cluster addrs skips standalone", func(t *testing.T) {
		t.Setenv("SCALE_MODE", "true")
		t.Setenv("REDIS_CLUSTER_ADDRS", "10.0.0.1:6379,10.0.0.2:6379")
		assert.False(t, shouldInitStandaloneRedis())
	})
}

func TestShutdownDuration(t *testing.T) {
	t.Setenv("SHUTDOWN_DRAIN_TIMEOUT_SECONDS", "45")
	assert.Equal(t, 45*time.Second, shutdownDuration("SHUTDOWN_DRAIN_TIMEOUT_SECONDS", 30))

	t.Setenv("SHUTDOWN_DRAIN_TIMEOUT_SECONDS", "0")
	assert.Equal(t, 30*time.Second, shutdownDuration("SHUTDOWN_DRAIN_TIMEOUT_SECONDS", 30))

	t.Setenv("SHUTDOWN_DRAIN_TIMEOUT_SECONDS", "-5")
	assert.Equal(t, 30*time.Second, shutdownDuration("SHUTDOWN_DRAIN_TIMEOUT_SECONDS", 30))
}

func TestHealthAndReadinessEndpoints(t *testing.T) {
	gin.SetMode(gin.TestMode)

	oldDB := model.DB
	oldRDB := common.RDB
	oldRedisEnabled := common.RedisEnabled
	t.Cleanup(func() {
		model.DB = oldDB
		common.RDB = oldRDB
		common.RedisEnabled = oldRedisEnabled
	})

	var shuttingDown atomic.Bool
	engine := gin.New()
	registerHealthRoutes(engine, &shuttingDown)

	doGet := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		engine.ServeHTTP(rec, req)
		return rec
	}

	t.Run("healthz returns 200 without dependencies", func(t *testing.T) {
		model.DB = nil
		common.RedisEnabled = false
		common.RDB = nil

		rec := doGet("/healthz")
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.JSONEq(t, `{"status":"ok"}`, rec.Body.String())
	})

	t.Run("readyz returns 503 when db is not initialized", func(t *testing.T) {
		model.DB = nil
		common.RedisEnabled = false
		common.RDB = nil

		rec := doGet("/readyz")
		assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
		assert.Contains(t, rec.Body.String(), `"db":"not_initialized"`)
	})

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	t.Cleanup(func() {
		if sqlDB, dbErr := db.DB(); dbErr == nil {
			require.NoError(t, sqlDB.Close())
		}
	})
	model.DB = db

	t.Run("readyz returns 200 when db is healthy and redis disabled", func(t *testing.T) {
		common.RedisEnabled = false
		common.RDB = nil

		rec := doGet("/readyz")
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.JSONEq(t, `{"status":"ready","checks":{"db":"ok","redis":"disabled"}}`, rec.Body.String())
	})

	t.Run("readyz reflects redis health when enabled", func(t *testing.T) {
		mr := miniredis.RunT(t)
		client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		t.Cleanup(func() { _ = client.Close() })

		common.RedisEnabled = true
		common.RDB = client

		rec := doGet("/readyz")
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.JSONEq(t, `{"status":"ready","checks":{"db":"ok","redis":"ok"}}`, rec.Body.String())

		mr.Close()
		recDown := doGet("/readyz")
		assert.Equal(t, http.StatusServiceUnavailable, recDown.Code)
		assert.Contains(t, recDown.Body.String(), `"redis":"unhealthy"`)
	})

	t.Run("readyz returns 503 while shutting down", func(t *testing.T) {
		shuttingDown.Store(true)
		t.Cleanup(func() { shuttingDown.Store(false) })

		rec := doGet("/readyz")
		assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
		assert.JSONEq(t, `{"status":"shutting_down"}`, rec.Body.String())
	})
}

func TestShutdownAccountingReservesPersistenceAfterDrainTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		handlers := &httpAccountingDrain{handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			assert.NoError(t, http.NewResponseController(w).Flush())
			<-release
		})}
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		go handlers.ServeHTTP(httptest.NewRecorder(), req)
		synctest.Wait()

		var tasksStopped, waitedEmail, waitedRefund, persisted bool
		dbFailure := errors.New("database unavailable")
		shutdown := accountingShutdown{
			drainHandlers: handlers.Drain,
			stopTasks: func(ctx context.Context) error {
				tasksStopped = true
				return ctx.Err()
			},
			waitEmails: func(ctx context.Context) error {
				waitedEmail = true
				return ctx.Err()
			},
			waitRefunds: func(ctx context.Context) error {
				waitedRefund = true
				return ctx.Err()
			},
			flush: func(ctx context.Context) error {
				assert.NoError(t, ctx.Err())
				assert.True(t, tasksStopped && waitedEmail && waitedRefund)
				persisted = true
				return dbFailure
			},
		}
		err := shutdownAccounting(shutdown, time.Second, time.Second, time.Second)
		assert.ErrorIs(t, err, context.DeadlineExceeded)
		assert.ErrorIs(t, err, dbFailure)
		assert.NotContains(t, err.Error(), "system tasks")
		assert.NotContains(t, err.Error(), "account emails")
		assert.NotContains(t, err.Error(), "billing refunds")
		assert.True(t, persisted)
		close(release)
		require.NoError(t, handlers.Drain(t.Context()))
		expired, cancel := context.WithCancel(t.Context())
		cancel()
		require.NoError(t, handlers.Drain(expired))
	})
}

func TestShutdownAccountingWaitsForStreamSettlement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release, refund := make(chan struct{}), make(chan struct{})
		var settled, refunded, flushed bool
		handlers := &httpAccountingDrain{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			<-r.Context().Done()
			<-release
			settled = true
		})}
		ctx, disconnect := context.WithCancel(t.Context())
		defer disconnect()
		go handlers.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(ctx, "GET", "/", nil))
		synctest.Wait()
		disconnect()
		shutdown := accountingShutdown{
			drainHandlers: handlers.Drain,
			stopTasks:     func(context.Context) error { return nil },
			waitEmails:    func(context.Context) error { return nil },
			waitRefunds: func(context.Context) error {
				assert.True(t, settled)
				<-refund
				refunded = true
				return nil
			},
			flush: func(context.Context) error { flushed = true; return nil },
		}
		done := make(chan error, 1)
		go func() { done <- shutdownAccounting(shutdown, time.Second, time.Second, time.Second) }()
		synctest.Wait()
		close(release)
		synctest.Wait()
		assert.False(t, flushed)
		close(refund)
		require.NoError(t, <-done)
		assert.True(t, settled && refunded && flushed)
	})
}

func TestHTTPAccountingDrainJoinsHijackedSettlement(t *testing.T) {
	hijacked, disconnected, release, settled := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	drain := &httpAccountingDrain{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		close(hijacked)
		_, _ = conn.Read(make([]byte, 1))
		close(disconnected)
		<-release // Usage settlement can continue after the socket has closed.
		close(settled)
	})}
	srv := httptest.NewUnstartedServer(drain)
	srv.Config.ConnContext = func(ctx context.Context, conn net.Conn) context.Context {
		return context.WithValue(ctx, httpConnectionContextKey{}, conn)
	}
	srv.Start()
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }); srv.Close() })
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	require.NoError(t, err)
	defer conn.Close()
	_, err = conn.Write([]byte("GET / HTTP/1.1\r\nHost: localhost\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n"))
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	select {
	case <-hijacked:
	case <-ctx.Done():
		t.Fatal("handler did not hijack the connection")
	}
	require.NoError(t, srv.Config.Shutdown(ctx)) // net/http does not join this handler.
	done := make(chan error, 1)
	go func() { done <- drain.Drain(ctx) }()
	select {
	case <-disconnected:
	case <-ctx.Done():
		t.Fatal("drain did not close the hijacked socket")
	}
	select {
	case err := <-done:
		t.Fatalf("drain returned before settlement: %v", err)
	default:
	}
	releaseOnce.Do(func() { close(release) })
	require.NoError(t, <-done)
	select {
	case <-settled:
	default:
		t.Fatal("settlement did not finish")
	}
	late := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Upgrade", "websocket")
	drain.ServeHTTP(late, req)
	assert.Equal(t, http.StatusServiceUnavailable, late.Code)
}
