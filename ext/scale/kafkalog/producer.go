package kafkalog

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/ext/scale/config"
	"github.com/QuantumNous/new-api/model"
	"github.com/twmb/franz-go/pkg/kgo"
)

// LogEvent matches the Apache Doris newapi.logs table and Routine Load
// rl_logs_v1 JSON column mapping 1-to-1.
type LogEvent struct {
	UserID              int    `json:"user_id"`
	Type                int    `json:"type"`
	CreatedAt           int64  `json:"created_at"`
	RequestID           string `json:"request_id"`
	UpstreamRequestID   string `json:"upstream_request_id"`
	Username            string `json:"username"`
	ModelName           string `json:"model_name"`
	TokenID             int    `json:"token_id"`
	TokenName           string `json:"token_name"`
	ChannelID           int    `json:"channel_id"`
	Group               string `json:"group"`
	NodeName            string `json:"node_name"`
	Quota               int    `json:"quota"`
	PromptTokens        int    `json:"prompt_tokens"`
	CompletionTokens    int    `json:"completion_tokens"`
	CacheReadTokens     int    `json:"cache_read_tokens"`
	CacheCreationTokens int    `json:"cache_creation_tokens"`
	UseTime             int    `json:"use_time"`
	IsStream            int    `json:"is_stream"`
	IP                  string `json:"ip"`
	Content             string `json:"content"`
	Other               string `json:"other"`
}

// FromModelLog converts a host model.Log into a Doris-compatible LogEvent.
func FromModelLog(log *model.Log) LogEvent {
	if log == nil {
		return LogEvent{}
	}
	createdAt := log.CreatedAt
	if createdAt == 0 {
		createdAt = common.GetTimestamp()
	}
	isStream := 0
	if log.IsStream {
		isStream = 1
	}
	nodeName := common.NodeName
	var cacheRead, cacheCreation int
	if log.Other != "" {
		var meta map[string]any
		if err := common.UnmarshalJsonStr(log.Other, &meta); err == nil {
			if v, ok := meta["node_name"].(string); ok && v != "" {
				nodeName = v
			}
			cacheRead = intFromAny(meta["cache_tokens"])
			cacheCreation = intFromAny(meta["cache_creation_tokens"])
		}
	}
	return LogEvent{
		UserID:              log.UserId,
		Type:                log.Type,
		CreatedAt:           createdAt,
		RequestID:           log.RequestId,
		UpstreamRequestID:   log.UpstreamRequestId,
		Username:            log.Username,
		ModelName:           log.ModelName,
		TokenID:             log.TokenId,
		TokenName:           log.TokenName,
		ChannelID:           log.ChannelId,
		Group:               log.Group,
		NodeName:            nodeName,
		Quota:               log.Quota,
		PromptTokens:        log.PromptTokens,
		CompletionTokens:    log.CompletionTokens,
		CacheReadTokens:     cacheRead,
		CacheCreationTokens: cacheCreation,
		UseTime:             log.UseTime,
		IsStream:            isStream,
		IP:                  log.Ip,
		Content:             log.Content,
		Other:               log.Other,
	}
}

func intFromAny(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	default:
		return 0
	}
}

// Producer asynchronously publishes usage logs to Kafka with LZ4 compression
// and idempotent writes.
type Producer struct {
	client *kgo.Client
	topic  string
	closed atomic.Bool
	failed atomic.Int64
}

// NewProducer connects to the given Kafka brokers, verifies connectivity via
// Ping, and returns a ready-to-use async Producer.
func NewProducer(brokers []string, topic string) (*Producer, error) {
	if len(brokers) == 0 {
		return nil, errors.New("kafka brokers must not be empty")
	}
	if topic == "" {
		return nil, errors.New("kafka log topic must not be empty")
	}
	client, err := kgo.NewClient(
		kgo.SeedBrokers(brokers...),
		kgo.DefaultProduceTopic(topic),
		kgo.ProducerBatchCompression(kgo.Lz4Compression()),
		kgo.RequiredAcks(kgo.AllISRAcks()),
		kgo.ProducerLinger(200*time.Millisecond),
		kgo.RecordDeliveryTimeout(10*time.Second),
	)
	if err != nil {
		return nil, fmt.Errorf("create kafka client (%v): %w", brokers, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.Ping(ctx); err != nil {
		client.Close()
		return nil, fmt.Errorf("ping kafka brokers (%v): %w", brokers, err)
	}
	return &Producer{
		client: client,
		topic:  topic,
	}, nil
}

// Publish marshals log into a LogEvent JSON payload and enqueues it to Kafka
// without blocking the caller. Partitioning by user_id aligns with Doris
// DISTRIBUTED BY HASH(user_id).
func (p *Producer) Publish(log *model.Log) error {
	if p == nil {
		return errors.New("kafka log producer is closed")
	}
	if log == nil {
		return nil
	}
	payload, err := common.Marshal(FromModelLog(log))
	if err != nil {
		return fmt.Errorf("marshal kafka log event: %w", err)
	}
	if p.closed.Load() || p.client == nil {
		return errors.New("kafka log producer is closed")
	}
	rec := &kgo.Record{
		Topic: p.topic,
		Key:   []byte(strconv.Itoa(log.UserId)),
		Value: payload,
	}
	produceCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	p.client.Produce(produceCtx, rec, func(_ *kgo.Record, err error) {
		cancel()
		if err != nil {
			p.failed.Add(1)
			common.SysError(fmt.Sprintf("kafka log produce failed (topic=%s): %v", p.topic, err))
		}
	})
	return nil
}

// FailedCount returns the cumulative number of async delivery failures.
func (p *Producer) FailedCount() int64 {
	if p == nil {
		return 0
	}
	return p.failed.Load()
}

// Shutdown flushes buffered records within ctx and closes the Kafka client.
func (p *Producer) Shutdown(ctx context.Context) error {
	if p == nil || p.client == nil {
		return nil
	}
	if !p.closed.CompareAndSwap(false, true) {
		return nil
	}
	err := p.client.Flush(ctx)
	p.client.Close()
	return err
}

// NewLogSink builds a model.LogSink function honoring mode ("dual" or
// "kafka_only"). In "dual" mode, sqlWrite remains authoritative and Kafka
// publish errors are logged without failing the request.
func NewLogSink(mode string, publish func(*model.Log) error, sqlWrite func(*model.Log) error) func(*model.Log) error {
	switch mode {
	case config.LogSinkModeDual:
		return func(log *model.Log) error {
			var sqlErr error
			if sqlWrite != nil {
				sqlErr = sqlWrite(log)
			}
			if publish != nil {
				if err := publish(log); err != nil {
					common.SysError(fmt.Sprintf("dual log sink kafka publish error: %v", err))
				}
			}
			return sqlErr
		}
	case config.LogSinkModeKafkaOnly:
		return func(log *model.Log) error {
			if publish == nil {
				return errors.New("kafka log publisher is not configured")
			}
			return publish(log)
		}
	default:
		return nil
	}
}
