package doris

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/model"
	_ "github.com/go-sql-driver/mysql"
)

// ParseDSN converts a doris:// or mysql:// URL (e.g.
// doris://user:pass@172.27.216.249:9030/newapi) into a go-sql-driver/mysql
// DSN. Already-formatted go-sql-driver DSNs are returned with default params.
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
	StartUnix int64
	EndUnix   int64
	UserID    int
	Type      int
	Username  string
	ModelName string
	TokenName string
	ChannelID int
	Group     string
	RequestID string
	Offset    int
	Limit     int
}

// QueryLogs reads usage logs from Doris with explicit event_time partition
// pruning and returns matching rows plus the total count.
func (c *Client) QueryLogs(ctx context.Context, f LogQueryFilter) ([]*model.Log, int64, error) {
	if c == nil || c.db == nil {
		return nil, 0, errors.New("doris client is not initialized")
	}
	whereParts := make([]string, 0, 10)
	args := make([]any, 0, 12)

	if f.StartUnix > 0 {
		whereParts = append(whereParts, "event_time >= FROM_UNIXTIME(?)")
		args = append(args, f.StartUnix)
	}
	if f.EndUnix > 0 {
		whereParts = append(whereParts, "event_time <= FROM_UNIXTIME(?)")
		args = append(args, f.EndUnix)
	}
	if f.UserID > 0 {
		whereParts = append(whereParts, "user_id = ?")
		args = append(args, f.UserID)
	}
	if f.Type > 0 {
		whereParts = append(whereParts, "type = ?")
		args = append(args, f.Type)
	}
	if f.Username != "" {
		whereParts = append(whereParts, "username = ?")
		args = append(args, f.Username)
	}
	if f.ModelName != "" {
		whereParts = append(whereParts, "model_name = ?")
		args = append(args, f.ModelName)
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

	limit := f.Limit
	if limit <= 0 {
		limit = 20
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
	whereParts := make([]string, 0, 3)
	args := make([]any, 0, 3)
	if userID > 0 {
		whereParts = append(whereParts, "user_id = ?")
		args = append(args, userID)
	}
	if startUnix > 0 {
		whereParts = append(whereParts, "created_at >= ?")
		args = append(args, startUnix)
	}
	if endUnix > 0 {
		whereParts = append(whereParts, "created_at <= ?")
		args = append(args, endUnix)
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
	q := `SELECT model_name, SUM(` + "`count`" + `) AS cnt, SUM(quota) AS q,
		SUM(token_used) AS tok, SUM(cache_read_tokens) AS cr, SUM(cache_creation_tokens) AS cc
		FROM quota_model_hourly
		WHERE created_at >= ? AND created_at <= ?
		GROUP BY model_name
		ORDER BY q DESC
		LIMIT ?`

	rows, err := c.db.QueryContext(ctx, q, startUnix, endUnix, limit)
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
