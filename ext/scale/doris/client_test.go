package doris

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"io"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type capturedQuery struct {
	sql  string
	args []driver.Value
}

type stubDriver struct {
	mu      sync.Mutex
	queries []capturedQuery
}

func (d *stubDriver) Open(string) (driver.Conn, error) {
	return &stubConn{drv: d}, nil
}

func (d *stubDriver) record(query string, args []driver.Value) {
	d.mu.Lock()
	defer d.mu.Unlock()
	copied := append([]driver.Value(nil), args...)
	d.queries = append(d.queries, capturedQuery{sql: query, args: copied})
}

func (d *stubDriver) reset() []capturedQuery {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := d.queries
	d.queries = nil
	return out
}

type stubConn struct{ drv *stubDriver }

func (c *stubConn) Prepare(string) (driver.Stmt, error) { return nil, driver.ErrSkip }
func (c *stubConn) Close() error                        { return nil }
func (c *stubConn) Begin() (driver.Tx, error)           { return nil, driver.ErrSkip }

func (c *stubConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	values := make([]driver.Value, len(args))
	for i, a := range args {
		values[i] = a.Value
	}
	c.drv.record(query, values)
	if strings.Contains(query, "COALESCE(SUM(prompt_tokens + completion_tokens), 0)") {
		return &stubRows{cols: []string{"cnt", "tok"}, rows: [][]driver.Value{{int64(3), int64(420)}}}, nil
	}
	if strings.Contains(query, "FROM mv_quota_hourly") || strings.Contains(query, "FROM quota_model_hourly") {
		return &stubRows{cols: []string{"c"}, rows: nil}, nil
	}
	return &stubRows{cols: []string{"val"}, rows: [][]driver.Value{{int64(0)}}}, nil
}

type stubRows struct {
	cols []string
	rows [][]driver.Value
	idx  int
}

func (r *stubRows) Columns() []string { return r.cols }
func (r *stubRows) Close() error      { return nil }
func (r *stubRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.idx])
	r.idx++
	return nil
}

var (
	registerStubOnce sync.Once
	dorisStubDrv     = &stubDriver{}
)

func newStubClient(t *testing.T) (*Client, *stubDriver) {
	t.Helper()
	registerStubOnce.Do(func() {
		sql.Register("doris_test_stub", dorisStubDrv)
	})
	dorisStubDrv.reset()
	db, err := sql.Open("doris_test_stub", "")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return &Client{db: db}, dorisStubDrv
}

func TestRoutineLoadLogsDDLUsesUTCTimezone(t *testing.T) {
	ddl := RoutineLoadLogsDDL("newapi", "kafka:9092", "newapi-logs", "doris-cg")
	assert.Contains(t, ddl, `"timezone" = "UTC"`)
	assert.Contains(t, ddl, `event_time = FROM_UNIXTIME(created_at)`)

	mvDDL := MVQuotaHourlyDDL(1)
	assert.Contains(t, mvDDL, `created_at - (created_at % 3600)`)
	assert.NotContains(t, mvDDL, `UNIX_TIMESTAMP(DATE_TRUNC(event_time`)

	dsn, err := ParseDSN("doris://root:secret@127.0.0.1:9030/newapi")
	require.NoError(t, err)
	assert.Contains(t, dsn, "loc=UTC")
	assert.Contains(t, dsn, "time_zone=%27%2B00%3A00%27")
}

func TestDorisClientTimePredicatesUseExactCreatedAtAndPaddedEventTime(t *testing.T) {
	client, drv := newStubClient(t)
	const (
		startUnix int64 = 1700000000
		endUnix   int64 = 1700086400
	)

	_, total, err := client.QueryLogs(context.Background(), LogQueryFilter{
		StartUnix: startUnix,
		EndUnix:   endUnix,
		UserID:    7,
	})
	require.NoError(t, err)
	assert.Zero(t, total)

	queries := drv.reset()
	require.Len(t, queries, 1)
	assert.Contains(t, queries[0].sql, "event_time >= FROM_UNIXTIME(?) AND created_at >= ?")
	assert.Contains(t, queries[0].sql, "event_time <= FROM_UNIXTIME(?) AND created_at <= ?")
	assert.Equal(t, []driver.Value{
		startUnix - dorisPartitionPadSeconds,
		startUnix,
		endUnix + dorisPartitionPadSeconds,
		endUnix,
		int64(7),
	}, queries[0].args)

	before := time.Now().Add(-60 * time.Second).Unix()
	stat, err := client.SumUserUsedQuota(context.Background(), 9, startUnix, endUnix, "gpt-4o", "", 0, "")
	after := time.Now().Add(-60 * time.Second).Unix()
	require.NoError(t, err)
	assert.Equal(t, 3, stat.Rpm)
	assert.Equal(t, 420, stat.Tpm)

	queries = drv.reset()
	require.Len(t, queries, 2)
	// Query 1: quota sum window
	assert.Contains(t, queries[0].sql, "event_time >= FROM_UNIXTIME(?) AND created_at >= ?")
	assert.Contains(t, queries[0].sql, "event_time <= FROM_UNIXTIME(?) AND created_at <= ?")
	assert.Equal(t, []driver.Value{
		int64(2),
		int64(9),
		"gpt-4o",
		startUnix - dorisPartitionPadSeconds,
		startUnix,
		endUnix + dorisPartitionPadSeconds,
		endUnix,
	}, queries[0].args)

	// Query 2: trailing 60-second RPM/TPM window
	assert.Contains(t, queries[1].sql, "event_time >= FROM_UNIXTIME(?) AND created_at >= ?")
	require.Len(t, queries[1].args, 5)
	padRecent, ok := queries[1].args[3].(int64)
	require.True(t, ok)
	exactRecent, ok := queries[1].args[4].(int64)
	require.True(t, ok)
	assert.GreaterOrEqual(t, exactRecent, before)
	assert.LessOrEqual(t, exactRecent, after)
	assert.Equal(t, exactRecent-dorisPartitionPadSeconds, padRecent)
}

func TestDorisClientExtremeBoundsAndRollupPartitionPruning(t *testing.T) {
	client, drv := newStubClient(t)

	// Extreme bounds: math.MinInt64 must not underflow; millisecond and math.MaxInt64 upper bounds omit FROM_UNIXTIME.
	_, err := client.SumUsedQuota(context.Background(), 0, math.MinInt64, 1700086400000, "", "", "", 0, "")
	require.NoError(t, err)
	queries := drv.reset()
	require.Len(t, queries, 2)
	assert.Contains(t, queries[0].sql, "event_time >= FROM_UNIXTIME(?) AND created_at >= ?")
	assert.NotContains(t, queries[0].sql, "event_time <= FROM_UNIXTIME(?)")
	assert.Contains(t, queries[0].sql, "created_at <= ?")
	assert.Equal(t, []driver.Value{int64(2), int64(0), int64(math.MinInt64), int64(1700086400000)}, queries[0].args)

	_, _, err = client.QueryLogs(context.Background(), LogQueryFilter{
		StartUnix: 1700000000,
		EndUnix:   math.MaxInt64,
	})
	require.NoError(t, err)
	queries = drv.reset()
	require.Len(t, queries, 1)
	assert.Contains(t, queries[0].sql, "event_time >= FROM_UNIXTIME(?) AND created_at >= ?")
	assert.NotContains(t, queries[0].sql, "event_time <= FROM_UNIXTIME(?)")
	assert.Equal(t, []driver.Value{int64(1700000000 - dorisPartitionPadSeconds), int64(1700000000), int64(math.MaxInt64)}, queries[0].args)

	// mv_quota_hourly (QueryQuotaHourly + QueryQuotaDataForDashboard) prunes on event_day with ±86400 padding.
	const (
		startUnix int64 = 1700000000
		endUnix   int64 = 1700086400
	)
	_, err = client.QueryQuotaHourly(context.Background(), 5, startUnix, endUnix)
	require.NoError(t, err)
	queries = drv.reset()
	require.Len(t, queries, 1)
	assert.Contains(t, queries[0].sql, "event_day >= DATE_TRUNC(FROM_UNIXTIME(?), 'DAY') AND created_at >= ?")
	assert.Contains(t, queries[0].sql, "event_day <= DATE_TRUNC(FROM_UNIXTIME(?), 'DAY') AND created_at <= ?")
	assert.Equal(t, []driver.Value{int64(5), startUnix - dorisPartitionPadSeconds, startUnix, endUnix + dorisPartitionPadSeconds, endUnix}, queries[0].args)

	_, err = client.QueryQuotaDataForDashboard(context.Background(), 0, "alice", startUnix, 1700086400000)
	require.NoError(t, err)
	queries = drv.reset()
	require.Len(t, queries, 1)
	assert.Contains(t, queries[0].sql, "event_day >= DATE_TRUNC(FROM_UNIXTIME(?), 'DAY') AND created_at >= ?")
	assert.NotContains(t, queries[0].sql, "event_day <= DATE_TRUNC(FROM_UNIXTIME(?), 'DAY')")
	assert.Contains(t, queries[0].sql, "created_at <= ?")
	assert.Equal(t, []driver.Value{"alice", startUnix - dorisPartitionPadSeconds, startUnix, int64(1700086400000)}, queries[0].args)

	// quota_model_hourly (QueryModelRanking) prunes on hour_time with ±86400 padding and safe bounds.
	_, err = client.QueryModelRanking(context.Background(), startUnix, endUnix, 10)
	require.NoError(t, err)
	queries = drv.reset()
	require.Len(t, queries, 1)
	assert.Contains(t, queries[0].sql, "hour_time >= FROM_UNIXTIME(?) AND created_at >= ?")
	assert.Contains(t, queries[0].sql, "hour_time <= FROM_UNIXTIME(?) AND created_at <= ?")
	assert.Equal(t, []driver.Value{startUnix - dorisPartitionPadSeconds, startUnix, endUnix + dorisPartitionPadSeconds, endUnix, int64(10)}, queries[0].args)

	_, err = client.QueryModelRanking(context.Background(), math.MinInt64, math.MaxInt64, 5)
	require.NoError(t, err)
	queries = drv.reset()
	require.Len(t, queries, 1)
	assert.Contains(t, queries[0].sql, "hour_time >= FROM_UNIXTIME(?) AND created_at >= ?")
	assert.NotContains(t, queries[0].sql, "hour_time <= FROM_UNIXTIME(?)")
	assert.Equal(t, []driver.Value{int64(0), int64(math.MinInt64), int64(math.MaxInt64), int64(5)}, queries[0].args)
}
