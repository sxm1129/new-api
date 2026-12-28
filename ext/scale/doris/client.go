package doris

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	_ "github.com/go-sql-driver/mysql"
)

// dorisPartitionPadSeconds widens partition-pruning bounds by 1 day on each
// side so exact filtering on the timezone-invariant created_at BIGINT column
// stays accurate even if legacy Routine Load jobs populated event_time in a
// non-UTC session timezone (e.g. Asia/Shanghai).
const (
	dorisPartitionPadSeconds int64 = 86400
	// maxDorisFromUnixtime is the largest Unix timestamp accepted by
	// FROM_UNIXTIME() across Doris 2.x-4.x (2999-12-31 23:59:59 UTC); larger
	// values return NULL.
	maxDorisFromUnixtime int64 = 32536771199
)

func safeDorisLowerBoundUnix(startUnix int64) int64 {
	if startUnix <= dorisPartitionPadSeconds {
		return 0
	}
	return min(startUnix-dorisPartitionPadSeconds, maxDorisFromUnixtime)
}

func safeDorisUpperBoundUnix(endUnix int64) (int64, bool) {
	if endUnix > maxDorisFromUnixtime-dorisPartitionPadSeconds {
		return 0, false
	}
	if endUnix < -dorisPartitionPadSeconds {
		return 0, true
	}
	return max(int64(0), endUnix+dorisPartitionPadSeconds), true
}

func appendLogsTimeLowerBound(whereParts *[]string, args *[]any, startUnix int64) {
	*whereParts = append(*whereParts, "event_time >= FROM_UNIXTIME(?)", "created_at >= ?")
	*args = append(*args, safeDorisLowerBoundUnix(startUnix), startUnix)
}

func appendLogsTimeUpperBound(whereParts *[]string, args *[]any, endUnix int64) {
	if padEnd, ok := safeDorisUpperBoundUnix(endUnix); ok {
		*whereParts = append(*whereParts, "event_time <= FROM_UNIXTIME(?)", "created_at <= ?")
		*args = append(*args, padEnd, endUnix)
		return
	}
	*whereParts = append(*whereParts, "created_at <= ?")
	*args = append(*args, endUnix)
}

func appendEventDayLowerBound(whereParts *[]string, args *[]any, startUnix int64) {
	*whereParts = append(*whereParts, "event_day >= DATE_TRUNC(FROM_UNIXTIME(?), 'DAY')", "created_at >= ?")
	*args = append(*args, safeDorisLowerBoundUnix(startUnix), startUnix)
}

func appendEventDayUpperBound(whereParts *[]string, args *[]any, endUnix int64) {
	if padEnd, ok := safeDorisUpperBoundUnix(endUnix); ok {
		*whereParts = append(*whereParts, "event_day <= DATE_TRUNC(FROM_UNIXTIME(?), 'DAY')", "created_at <= ?")
		*args = append(*args, padEnd, endUnix)
		return
	}
	*whereParts = append(*whereParts, "created_at <= ?")
	*args = append(*args, endUnix)
}

func appendHourTimeLowerBound(whereParts *[]string, args *[]any, startUnix int64) {
	*whereParts = append(*whereParts, "hour_time >= FROM_UNIXTIME(?)", "created_at >= ?")
	*args = append(*args, safeDorisLowerBoundUnix(startUnix), startUnix)
}

func appendHourTimeUpperBound(whereParts *[]string, args *[]any, endUnix int64) {
	if padEnd, ok := safeDorisUpperBoundUnix(endUnix); ok {
		*whereParts = append(*whereParts, "hour_time <= FROM_UNIXTIME(?)", "created_at <= ?")
		*args = append(*args, padEnd, endUnix)
		return
	}
	*whereParts = append(*whereParts, "created_at <= ?")
	*args = append(*args, endUnix)
}

// ParseDSN converts a doris:// or mysql:// URL (e.g.
// doris://user:pass@172.27.216.249:9030/newapi) into a go-sql-driver/mysql
// DSN. Already-formatted go-sql-driver DSNs are returned as-is.
func ParseDSN(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("empty doris DSN")
	}
	if strings.HasPrefix(trimmed, "doris://") || strings.HasPrefix(trimmed, "mysql://") {
		u, err := url.Parse(trimmed)
		if err != nil {
			return "", fmt.Errorf("parse doris DSN: %w", err)
		}
		if u.Host == "" {
			return "", errors.New("doris DSN missing host")
		}
		dbName := strings.TrimPrefix(u.Path, "/")
		if dbName == "" {
			return "", errors.New("doris DSN missing database name")
		}
		var auth string
		if u.User != nil {
			user := u.User.Username()
			if pass, hasPass := u.User.Password(); hasPass {
				auth = fmt.Sprintf("%s:%s@", user, pass)
			} else if user != "" {
				auth = user + "@"
			}
		}
		q := u.Query()
		if q.Get("charset") == "" {
			q.Set("charset", "utf8mb4")
		}
		if q.Get("parseTime") == "" {
			q.Set("parseTime", "true")
		}
		if q.Get("loc") == "" {
			q.Set("loc", "UTC")
		}
		if q.Get("time_zone") == "" {
			q.Set("time_zone", "'+00:00'")
		}
		if q.Get("timeout") == "" {
			q.Set("timeout", "5s")
		}
		if q.Get("interpolateParams") == "" {
			q.Set("interpolateParams", "true")
		}
		return fmt.Sprintf("%stcp(%s)/%s?%s", auth, u.Host, dbName, q.Encode()), nil
	}
	return trimmed, nil
}

// Client queries Apache Doris over its MySQL-compatible FE protocol port (9030).
type Client struct {
	db *sql.DB
}

// Open connects to Apache Doris using dsn and verifies connectivity with Ping.
func Open(dsn string) (*Client, error) {
	mysqlDSN, err := ParseDSN(dsn)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("mysql", mysqlDSN)
	if err != nil {
		return nil, fmt.Errorf("open doris connection: %w", err)
	}
	db.SetMaxOpenConns(32)
	db.SetMaxIdleConns(8)
	db.SetConnMaxLifetime(5 * time.Minute)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping doris: %w", err)
	}
	return &Client{db: db}, nil
}

// Close closes the underlying Doris SQL connection pool.
func (c *Client) Close() error {
	if c == nil || c.db == nil {
		return nil
	}
	return c.db.Close()
}

// LogQueryFilter specifies partition-pruning and indexed predicates for
// querying newapi.logs in Apache Doris.
type LogQueryFilter struct {
	StartUnix         int64
	EndUnix           int64
	UserID            int
	Type              int
	Username          string
	ModelName         string
	TokenName         string
	ChannelID         int
	Group             string
	RequestID         string
	UpstreamRequestID string
	Offset            int
	Limit             int
}

func appendDorisTextFilter(whereParts *[]string, args *[]any, column, value string) error {
	if value == "" {
		return nil
	}
	if strings.Contains(value, "%") {
		if err := model.ValidateLikePattern(value); err != nil {
			return err
		}
		// Validate before escaping so patterns like "_%" or "\%" cannot satisfy
		// the minimum keyword length using added escape characters.
		escaped := strings.ReplaceAll(value, `\`, `\\`)
		escaped = strings.ReplaceAll(escaped, `_`, `\_`)
		*whereParts = append(*whereParts, column+" LIKE ?")
		*args = append(*args, escaped)
		return nil
	}
	*whereParts = append(*whereParts, column+" = ?")
	*args = append(*args, value)
	return nil
}

// QueryLogs reads usage logs from Doris with explicit event_time partition
// pruning and returns matching rows plus the total count.
func (c *Client) QueryLogs(ctx context.Context, f LogQueryFilter) ([]*model.Log, int64, error) {
	if c == nil || c.db == nil {
		return nil, 0, errors.New("doris client is not initialized")
	}
	whereParts := make([]string, 0, 13)
	args := make([]any, 0, 15)

	if f.StartUnix > 0 {
		appendLogsTimeLowerBound(&whereParts, &args, f.StartUnix)
	}
	if f.EndUnix > 0 {
		appendLogsTimeUpperBound(&whereParts, &args, f.EndUnix)
	}
	if f.UserID > 0 {
		whereParts = append(whereParts, "user_id = ?")
		args = append(args, f.UserID)
	}
	if f.Type > 0 {
		whereParts = append(whereParts, "type = ?")
		args = append(args, f.Type)
	}
	if err := appendDorisTextFilter(&whereParts, &args, "username", f.Username); err != nil {
		return nil, 0, err
	}
	if err := appendDorisTextFilter(&whereParts, &args, "model_name", f.ModelName); err != nil {
		return nil, 0, err
	}
	if f.TokenName != "" {
		whereParts = append(whereParts, "token_name = ?")
		args = append(args, f.TokenName)
	}
	if f.ChannelID > 0 {
		whereParts = append(whereParts, "channel_id = ?")
		args = append(args, f.ChannelID)
	}
	if f.Group != "" {
		whereParts = append(whereParts, "`group` = ?")
		args = append(args, f.Group)
	}
	if f.RequestID != "" {
		whereParts = append(whereParts, "request_id = ?")
		args = append(args, f.RequestID)
	}
	if f.UpstreamRequestID != "" {
		whereParts = append(whereParts, "upstream_request_id = ?")
		args = append(args, f.UpstreamRequestID)
	}

	whereClause := ""
	if len(whereParts) > 0 {
		whereClause = " WHERE " + strings.Join(whereParts, " AND ")
	}

	var total int64
	countSQL := "SELECT COUNT(*) FROM logs" + whereClause
	if err := c.db.QueryRowContext(ctx, countSQL, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("doris count logs: %w", err)
	}
	if total == 0 {
		return []*model.Log{}, 0, nil
	}

	const maxDorisQueryLimit = 1000
	limit := f.Limit
	if limit <= 0 {
		limit = 20
	} else if limit > maxDorisQueryLimit {
		limit = maxDorisQueryLimit
	}
	offset := max(0, f.Offset)

	selectSQL := `SELECT user_id, type, created_at, request_id, upstream_request_id,
		username, model_name, token_id, token_name, channel_id,
		` + "`group`" + `, quota, prompt_tokens, completion_tokens,
		use_time, is_stream, ip, COALESCE(content, ''), COALESCE(other, '')
		FROM logs` + whereClause + ` ORDER BY created_at DESC, request_id DESC LIMIT ? OFFSET ?`
	queryArgs := append(append([]any{}, args...), limit, offset)

	rows, err := c.db.QueryContext(ctx, selectSQL, queryArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("doris query logs: %w", err)
	}
	defer rows.Close()

	logs := make([]*model.Log, 0, limit)
	for rows.Next() {
		var item model.Log
		var isStream int
		if err := rows.Scan(
			&item.UserId,
			&item.Type,
			&item.CreatedAt,
			&item.RequestId,
			&item.UpstreamRequestId,
			&item.Username,
			&item.ModelName,
			&item.TokenId,
			&item.TokenName,
			&item.ChannelId,
			&item.Group,
			&item.Quota,
			&item.PromptTokens,
			&item.CompletionTokens,
			&item.UseTime,
			&isStream,
			&item.Ip,
			&item.Content,
			&item.Other,
		); err != nil {
			return nil, 0, fmt.Errorf("doris scan log: %w", err)
		}
		item.IsStream = isStream != 0
		logs = append(logs, &item)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("doris iterate logs: %w", err)
	}
	return logs, total, nil
}

// SumUsedQuota computes total consume quota for the requested window plus
// trailing 60-second RPM/TPM directly from Doris newapi.logs.
func (c *Client) SumUsedQuota(ctx context.Context, _ int, startUnix, endUnix int64, modelName, username, tokenName string, channelID int, group string) (model.Stat, error) {
	return c.sumUsedQuota(ctx, 0, startUnix, endUnix, modelName, username, tokenName, channelID, group)
}

// SumUserUsedQuota computes total consume quota and trailing 60-second RPM/TPM
// scoped to a single user directly from Doris newapi.logs.
func (c *Client) SumUserUsedQuota(ctx context.Context, userID int, startUnix, endUnix int64, modelName, tokenName string, channelID int, group string) (model.Stat, error) {
	if userID <= 0 {
		return model.Stat{}, common.NewMessage("Invalid user ID")
	}
	return c.sumUsedQuota(ctx, userID, startUnix, endUnix, modelName, "", tokenName, channelID, group)
}

func (c *Client) sumUsedQuota(ctx context.Context, userID int, startUnix, endUnix int64, modelName, username, tokenName string, channelID int, group string) (model.Stat, error) {
	if c == nil || c.db == nil {
		return model.Stat{}, errors.New("doris client is not initialized")
	}
	// Match model.SumUsedQuota: always aggregate consume logs regardless of logType.
	baseWhere := []string{"type = ?"}
	baseArgs := []any{model.LogTypeConsume}
	if userID > 0 {
		baseWhere = append(baseWhere, "user_id = ?")
		baseArgs = append(baseArgs, userID)
	}
	if err := appendDorisTextFilter(&baseWhere, &baseArgs, "username", username); err != nil {
		return model.Stat{}, err
	}
	if tokenName != "" {
		baseWhere = append(baseWhere, "token_name = ?")
		baseArgs = append(baseArgs, tokenName)
	}
	if err := appendDorisTextFilter(&baseWhere, &baseArgs, "model_name", modelName); err != nil {
		return model.Stat{}, err
	}
	if channelID != 0 {
		baseWhere = append(baseWhere, "channel_id = ?")
		baseArgs = append(baseArgs, channelID)
	}
	if group != "" {
		baseWhere = append(baseWhere, "`group` = ?")
		baseArgs = append(baseArgs, group)
	}

	quotaWhere := append([]string{}, baseWhere...)
	quotaArgs := append([]any{}, baseArgs...)
	if startUnix != 0 {
		appendLogsTimeLowerBound(&quotaWhere, &quotaArgs, startUnix)
	}
	if endUnix != 0 {
		appendLogsTimeUpperBound(&quotaWhere, &quotaArgs, endUnix)
	}

	var stat model.Stat
	quotaSQL := "SELECT COALESCE(SUM(quota), 0) FROM logs WHERE " + strings.Join(quotaWhere, " AND ")
	if err := c.db.QueryRowContext(ctx, quotaSQL, quotaArgs...).Scan(&stat.Quota); err != nil {
		return stat, fmt.Errorf("doris sum quota: %w", err)
	}

	recentUnix := time.Now().Add(-60 * time.Second).Unix()
	rpmWhere := append([]string{}, baseWhere...)
	rpmArgs := append([]any{}, baseArgs...)
	appendLogsTimeLowerBound(&rpmWhere, &rpmArgs, recentUnix)
	rpmSQL := "SELECT COUNT(*), COALESCE(SUM(prompt_tokens + completion_tokens), 0) FROM logs WHERE " + strings.Join(rpmWhere, " AND ")
	if err := c.db.QueryRowContext(ctx, rpmSQL, rpmArgs...).Scan(&stat.Rpm, &stat.Tpm); err != nil {
		return stat, fmt.Errorf("doris rpm/tpm: %w", err)
	}
	return stat, nil
}

// QuotaHourlyRow represents one hourly aggregation bucket from mv_quota_hourly.
type QuotaHourlyRow struct {
	CreatedAt           int64
	UserID              int
	Username            string
	ModelName           string
	UseGroup            string
	TokenID             int
	ChannelID           int
	NodeName            string
	Count               int64
	Quota               int64
	TokenUsed           int64
	CacheReadTokens     int64
	CacheCreationTokens int64
}

// QueryQuotaHourly reads hourly consumption rollups from mv_quota_hourly.
func (c *Client) QueryQuotaHourly(ctx context.Context, userID int, startUnix, endUnix int64) ([]QuotaHourlyRow, error) {
	if c == nil || c.db == nil {
		return nil, errors.New("doris client is not initialized")
	}
	whereParts := make([]string, 0, 5)
	args := make([]any, 0, 5)
	if userID > 0 {
		whereParts = append(whereParts, "user_id = ?")
		args = append(args, userID)
	}
	if startUnix > 0 {
		appendEventDayLowerBound(&whereParts, &args, startUnix)
	}
	if endUnix > 0 {
		appendEventDayUpperBound(&whereParts, &args, endUnix)
	}
	whereClause := ""
	if len(whereParts) > 0 {
		whereClause = " WHERE " + strings.Join(whereParts, " AND ")
	}
	q := `SELECT created_at, user_id, username, model_name, use_group, token_id, channel_id, node_name,
		` + "`count`" + `, quota, token_used, cache_read_tokens, cache_creation_tokens
		FROM mv_quota_hourly` + whereClause + ` ORDER BY created_at ASC`

	rows, err := c.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("doris query mv_quota_hourly: %w", err)
	}
	defer rows.Close()

	var out []QuotaHourlyRow
	for rows.Next() {
		var r QuotaHourlyRow
		if err := rows.Scan(
			&r.CreatedAt, &r.UserID, &r.Username, &r.ModelName, &r.UseGroup,
			&r.TokenID, &r.ChannelID, &r.NodeName,
			&r.Count, &r.Quota, &r.TokenUsed, &r.CacheReadTokens, &r.CacheCreationTokens,
		); err != nil {
			return nil, fmt.Errorf("doris scan mv_quota_hourly: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// QueryQuotaDataForDashboard queries mv_quota_hourly and returns []*model.QuotaData
// matching the host dashboard API shape for /api/data/* and /api/data/self.
func (c *Client) QueryQuotaDataForDashboard(ctx context.Context, userID int, username string, startUnix, endUnix int64) ([]*model.QuotaData, error) {
	if c == nil || c.db == nil {
		return nil, errors.New("doris client is not initialized")
	}
	whereParts := make([]string, 0, 6)
	args := make([]any, 0, 6)
	perUser := userID > 0 || username != ""
	if userID > 0 {
		whereParts = append(whereParts, "user_id = ?")
		args = append(args, userID)
	}
	if username != "" {
		whereParts = append(whereParts, "username = ?")
		args = append(args, username)
	}
	if startUnix > 0 {
		appendEventDayLowerBound(&whereParts, &args, startUnix)
	}
	if endUnix > 0 {
		appendEventDayUpperBound(&whereParts, &args, endUnix)
	}
	whereClause := ""
	if len(whereParts) > 0 {
		whereClause = " WHERE " + strings.Join(whereParts, " AND ")
	}

	var q string
	if perUser {
		q = `SELECT user_id, username, model_name, created_at,
			COALESCE(SUM(` + "`count`" + `), 0), COALESCE(SUM(quota), 0),
			COALESCE(SUM(token_used), 0), COALESCE(SUM(cache_read_tokens), 0),
			COALESCE(SUM(cache_creation_tokens), 0)
			FROM mv_quota_hourly` + whereClause + ` GROUP BY user_id, username, model_name, created_at`
	} else {
		q = `SELECT 0, '', model_name, created_at,
			COALESCE(SUM(` + "`count`" + `), 0), COALESCE(SUM(quota), 0),
			COALESCE(SUM(token_used), 0), COALESCE(SUM(cache_read_tokens), 0),
			COALESCE(SUM(cache_creation_tokens), 0)
			FROM mv_quota_hourly` + whereClause + ` GROUP BY model_name, created_at`
	}

	rows, err := c.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("doris query dashboard quota_data: %w", err)
	}
	defer rows.Close()

	out := make([]*model.QuotaData, 0)
	for rows.Next() {
		var d model.QuotaData
		if err := rows.Scan(
			&d.UserID, &d.Username, &d.ModelName, &d.CreatedAt,
			&d.Count, &d.Quota, &d.TokenUsed, &d.CacheReadTokens, &d.CacheCreationTokens,
		); err != nil {
			return nil, fmt.Errorf("doris scan dashboard quota_data: %w", err)
		}
		out = append(out, &d)
	}
	return out, rows.Err()
}

// ModelRankingRow represents an aggregated model ranking entry from
// quota_model_hourly.
type ModelRankingRow struct {
	ModelName           string
	Count               int64
	Quota               int64
	TokenUsed           int64
	CacheReadTokens     int64
	CacheCreationTokens int64
}

// QueryModelRanking aggregates model usage from quota_model_hourly.
func (c *Client) QueryModelRanking(ctx context.Context, startUnix, endUnix int64, limit int) ([]ModelRankingRow, error) {
	if c == nil || c.db == nil {
		return nil, errors.New("doris client is not initialized")
	}
	if limit <= 0 {
		limit = 20
	}
	whereParts := make([]string, 0, 4)
	args := make([]any, 0, 5)
	appendHourTimeLowerBound(&whereParts, &args, startUnix)
	appendHourTimeUpperBound(&whereParts, &args, endUnix)
	args = append(args, limit)
	q := `SELECT model_name, SUM(` + "`count`" + `) AS cnt, SUM(quota) AS q,
		SUM(token_used) AS tok, SUM(cache_read_tokens) AS cr, SUM(cache_creation_tokens) AS cc
		FROM quota_model_hourly
		WHERE ` + strings.Join(whereParts, " AND ") + `
		GROUP BY model_name
		ORDER BY q DESC
		LIMIT ?`

	rows, err := c.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("doris query quota_model_hourly: %w", err)
	}
	defer rows.Close()

	out := make([]ModelRankingRow, 0, limit)
	for rows.Next() {
		var r ModelRankingRow
		if err := rows.Scan(&r.ModelName, &r.Count, &r.Quota, &r.TokenUsed, &r.CacheReadTokens, &r.CacheCreationTokens); err != nil {
			return nil, fmt.Errorf("doris scan quota_model_hourly: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
