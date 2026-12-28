package maas

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

const (
	outboxEventTypeBillingSettled = "maas.billing.settled"
	// OutboxEventTypeAssetTransfer identifies transactional outbox events that transfer
	// upstream media URLs into private MaaS asset storage without re-generating.
	OutboxEventTypeAssetTransfer = "maas.asset.transfer"
	// OutboxEventTypeImageJobExecute identifies transactional outbox events that execute
	// admitted async P3 image jobs against upstream channels.
	OutboxEventTypeImageJobExecute = "maas.job.image.execute"
	// OutboxEventTypeAudioJobExecute identifies transactional outbox events that execute
	// admitted async P5 audio jobs (TTS/ASR) against upstream channels.
	OutboxEventTypeAudioJobExecute = "maas.job.audio.execute"
	outboxDestinationInternal      = "internal"

	// workerOutboxLease grants enough time (3x workerExecutorRPCTimeout) for external asset
	// transfers and upstream media RPCs without lease-loss cascades.
	workerOutboxLease = 180 * time.Second

	// workerExecutorRPCTimeout bounds every external upstream executor, poller, and canceller RPC
	// so a stalled upstream connection cannot starve workers or outlive outbox leases.
	workerExecutorRPCTimeout = 60 * time.Second

	// workerErrorMessageMaxBytes caps persisted upstream error strings before storing in DB rows.
	workerErrorMessageMaxBytes = 4096

	// AttemptSubmitSubmitting marks an OperationAttempt whose upstream submit RPC has been
	// initiated so a crashed/retried worker never blind-retries a duplicate upstream submit.
	AttemptSubmitSubmitting = "submitting"

	videoInitialPollDelaySeconds = 5
	videoPollRescheduleSeconds   = 5
	videoPollBackoffSeconds      = 10
	videoPollLease               = 180 * time.Second
	maxVideoPollAge              = 2 * time.Hour
)

// VideoJobSubmitRequest carries the outbox payload for submitting an async P4 video job.
type VideoJobSubmitRequest struct {
	OperationID     int64    `json:"operation_id"`
	AttemptID       int64    `json:"attempt_id"`
	OrganizationID  int64    `json:"organization_id"`
	ProjectID       int64    `json:"project_id"`
	BindingID       int64    `json:"binding_id"`
	ChannelID       int      `json:"channel_id"`
	UpstreamModel   string   `json:"upstream_model"`
	Operation       string   `json:"operation"`
	Scenario        string   `json:"scenario"`
	DurationSeconds int      `json:"duration_seconds"`
	InputAssetIDs   []string `json:"input_asset_ids,omitempty"`
	IdempotencyKey  string   `json:"idempotency_key,omitempty"`
	RequestBody     string   `json:"request_body,omitempty"`
}

// VideoJobSubmitResult carries the upstream submission outcome for a P4 video job.
type VideoJobSubmitResult struct {
	ProviderRequestID     string   `json:"provider_request_id,omitempty"`
	ProviderTaskID        string   `json:"provider_task_id,omitempty"`
	Status                string   `json:"status"`
	HTTPStatus            int      `json:"http_status"`
	LatencyMs             int64    `json:"latency_ms"`
	OutputURLs            []string `json:"output_urls,omitempty"`
	ActualDurationSeconds int      `json:"actual_duration_seconds,omitempty"`
}

// VideoJobPollRequest carries the parameters for polling an in-flight P4 video job.
type VideoJobPollRequest struct {
	OperationID    int64  `json:"operation_id"`
	AttemptID      int64  `json:"attempt_id"`
	OrganizationID int64  `json:"organization_id"`
	ProjectID      int64  `json:"project_id"`
	BindingID      int64  `json:"binding_id"`
	ChannelID      int    `json:"channel_id"`
	ProviderTaskID string `json:"provider_task_id"`
}

// VideoJobPollResult carries the upstream poll outcome for a P4 video job.
type VideoJobPollResult struct {
	Status                string   `json:"status"`
	HTTPStatus            int      `json:"http_status"`
	LatencyMs             int64    `json:"latency_ms"`
	OutputURLs            []string `json:"output_urls,omitempty"`
	ActualDurationSeconds int      `json:"actual_duration_seconds,omitempty"`
	ErrorCode             string   `json:"error_code,omitempty"`
	ErrorMessage          string   `json:"error_message,omitempty"`
}

// VideoJobCancelRequest carries the outbox payload for cancelling an async P4 video job.
type VideoJobCancelRequest struct {
	OperationID    int64  `json:"operation_id"`
	AttemptID      int64  `json:"attempt_id"`
	OrganizationID int64  `json:"organization_id"`
	ProjectID      int64  `json:"project_id"`
	BindingID      int64  `json:"binding_id"`
	ChannelID      int    `json:"channel_id"`
	UpstreamModel  string `json:"upstream_model,omitempty"`
	ProviderTaskID string `json:"provider_task_id,omitempty"`
	Reason         string `json:"reason,omitempty"`
}

// VideoJobCancelResult carries the upstream cancellation outcome for a P4 video job.
type VideoJobCancelResult struct {
	ConfirmedCancelled    bool     `json:"confirmed_cancelled"`
	AlreadySucceeded      bool     `json:"already_succeeded"`
	HTTPStatus            int      `json:"http_status"`
	LatencyMs             int64    `json:"latency_ms"`
	OutputURLs            []string `json:"output_urls,omitempty"`
	ActualDurationSeconds int      `json:"actual_duration_seconds,omitempty"`
}

// VideoJobSubmitter submits an admitted P4 video job to an upstream provider.
type VideoJobSubmitter func(ctx context.Context, req VideoJobSubmitRequest) (*VideoJobSubmitResult, error)

// VideoJobPoller polls an in-flight P4 video job at an upstream provider.
type VideoJobPoller func(ctx context.Context, req VideoJobPollRequest) (*VideoJobPollResult, error)

// VideoJobCanceller requests cancellation of an in-flight P4 video job at an upstream provider.
type VideoJobCanceller func(ctx context.Context, req VideoJobCancelRequest) (*VideoJobCancelResult, error)

var (
	videoJobExecutorMu       sync.RWMutex
	defaultVideoJobSubmitter VideoJobSubmitter
	defaultVideoJobPoller    VideoJobPoller
	defaultVideoJobCanceller VideoJobCanceller
)

// SetDefaultVideoJobExecutors registers the process-wide P4 video submit, poll, and cancel executors.
func SetDefaultVideoJobExecutors(submitter VideoJobSubmitter, poller VideoJobPoller, canceller VideoJobCanceller) {
	videoJobExecutorMu.Lock()
	defer videoJobExecutorMu.Unlock()
	defaultVideoJobSubmitter = submitter
	defaultVideoJobPoller = poller
	defaultVideoJobCanceller = canceller
}

func getDefaultVideoJobSubmitter() VideoJobSubmitter {
	videoJobExecutorMu.RLock()
	defer videoJobExecutorMu.RUnlock()
	return defaultVideoJobSubmitter
}

func getDefaultVideoJobPoller() VideoJobPoller {
	videoJobExecutorMu.RLock()
	defer videoJobExecutorMu.RUnlock()
	return defaultVideoJobPoller
}

func getDefaultVideoJobCanceller() VideoJobCanceller {
	videoJobExecutorMu.RLock()
	defer videoJobExecutorMu.RUnlock()
	return defaultVideoJobCanceller
}

// ImageJobExecutionRequest carries the outbox payload for executing an async P3 image job.
type ImageJobExecutionRequest struct {
	OperationID    int64    `json:"operation_id"`
	AttemptID      int64    `json:"attempt_id"`
	OrganizationID int64    `json:"organization_id"`
	ProjectID      int64    `json:"project_id"`
	BindingID      int64    `json:"binding_id"`
	ChannelID      int      `json:"channel_id"`
	UpstreamModel  string   `json:"upstream_model"`
	Operation      string   `json:"operation"`
	Scenario       string   `json:"scenario"`
	ImageCount     int      `json:"image_count"`
	InputAssetIDs  []string `json:"input_asset_ids,omitempty"`
	RequestBody    string   `json:"request_body,omitempty"`
}

// ImageJobExecutionResult carries the upstream execution outcome used to settle an async P3 image job.
type ImageJobExecutionResult struct {
	ProviderRequestID string                 `json:"provider_request_id,omitempty"`
	HTTPStatus        int                    `json:"http_status"`
	LatencyMs         int64                  `json:"latency_ms"`
	ActualImageCount  int                    `json:"actual_image_count"`
	PromptTokens      int64                  `json:"prompt_tokens,omitempty"`
	CompletionTokens  int64                  `json:"completion_tokens,omitempty"`
	ImageInputTokens  int64                  `json:"image_input_tokens,omitempty"`
	ImageOutputTokens int64                  `json:"image_output_tokens,omitempty"`
	OutputURLs        []string               `json:"output_urls,omitempty"`
	OutputBase64Count int                    `json:"output_base64_count"`
	OutputAssets      []GeneratedOutputAsset `json:"output_assets,omitempty"`
}

// ImageJobExecutor executes an admitted async P3 image job against an upstream channel.
type ImageJobExecutor func(ctx context.Context, req ImageJobExecutionRequest) (*ImageJobExecutionResult, error)

var (
	imageJobExecutorMu      sync.RWMutex
	defaultImageJobExecutor ImageJobExecutor
)

// SetDefaultImageJobExecutor registers the process-wide executor for async maas.job.image.execute outbox events.
func SetDefaultImageJobExecutor(fn ImageJobExecutor) {
	imageJobExecutorMu.Lock()
	defer imageJobExecutorMu.Unlock()
	defaultImageJobExecutor = fn
}

func getDefaultImageJobExecutor() ImageJobExecutor {
	imageJobExecutorMu.RLock()
	defer imageJobExecutorMu.RUnlock()
	return defaultImageJobExecutor
}

// AudioJobExecutionRequest carries the outbox payload for executing an async P5 audio job.
type AudioJobExecutionRequest struct {
	OperationID          int64    `json:"operation_id"`
	AttemptID            int64    `json:"attempt_id"`
	OrganizationID       int64    `json:"organization_id"`
	ProjectID            int64    `json:"project_id"`
	BindingID            int64    `json:"binding_id"`
	ChannelID            int      `json:"channel_id"`
	UpstreamModel        string   `json:"upstream_model"`
	Operation            string   `json:"operation"`
	Scenario             string   `json:"scenario"`
	InputCharacters      int64    `json:"input_characters,omitempty"`
	AudioDurationSeconds int64    `json:"audio_duration_seconds,omitempty"`
	Voice                string   `json:"voice,omitempty"`
	Format               string   `json:"format,omitempty"`
	InputAssetIDs        []string `json:"input_asset_ids,omitempty"`
	RequestBody          string   `json:"request_body,omitempty"`
}

// AudioJobExecutionResult carries the upstream execution outcome used to settle an async P5 audio job.
type AudioJobExecutionResult struct {
	ProviderRequestID     string                 `json:"provider_request_id,omitempty"`
	HTTPStatus            int                    `json:"http_status"`
	LatencyMs             int64                  `json:"latency_ms"`
	ActualCharacters      int64                  `json:"actual_characters,omitempty"`
	ActualDurationSeconds int64                  `json:"actual_duration_seconds,omitempty"`
	PromptTokens          int64                  `json:"prompt_tokens,omitempty"`
	CompletionTokens      int64                  `json:"completion_tokens,omitempty"`
	AudioInputTokens      int64                  `json:"audio_input_tokens,omitempty"`
	AudioOutputTokens     int64                  `json:"audio_output_tokens,omitempty"`
	OutputAudioBytes      int64                  `json:"output_audio_bytes,omitempty"`
	PartialOutput         bool                   `json:"partial_output,omitempty"`
	OutputAssets          []GeneratedOutputAsset `json:"output_assets,omitempty"`
}

// AudioJobExecutor executes an admitted async P5 audio job against an upstream channel.
type AudioJobExecutor func(ctx context.Context, req AudioJobExecutionRequest) (*AudioJobExecutionResult, error)

var (
	audioJobExecutorMu      sync.RWMutex
	defaultAudioJobExecutor AudioJobExecutor
)

// SetDefaultAudioJobExecutor registers the process-wide executor for async maas.job.audio.execute outbox events.
func SetDefaultAudioJobExecutor(fn AudioJobExecutor) {
	audioJobExecutorMu.Lock()
	defer audioJobExecutorMu.Unlock()
	defaultAudioJobExecutor = fn
}

func getDefaultAudioJobExecutor() AudioJobExecutor {
	audioJobExecutorMu.RLock()
	defer audioJobExecutorMu.RUnlock()
	return defaultAudioJobExecutor
}

type assetTransferOutboxPayload struct {
	OrganizationID int64  `json:"organization_id"`
	ProjectID      int64  `json:"project_id"`
	OperationID    int64  `json:"operation_id"`
	AssetID        int64  `json:"asset_id"`
	AssetPublicID  string `json:"asset_public_id"`
	OriginalURL    string `json:"original_url"`
}

// BackgroundWorkerConfig configures intervals and batch limits for master-node MaaS background workers.
type BackgroundWorkerConfig struct {
	OutboxInterval            time.Duration
	VideoPollInterval         time.Duration
	ReservationExpiryInterval time.Duration
	WatchdogInterval          time.Duration
	AssetGCInterval           time.Duration
	StuckPaymentThreshold     time.Duration
	BatchLimit                int
}

// DefaultBackgroundWorkerConfig returns the default production schedule for MaaS background workers.
func DefaultBackgroundWorkerConfig() BackgroundWorkerConfig {
	return BackgroundWorkerConfig{
		OutboxInterval:            30 * time.Second,
		VideoPollInterval:         10 * time.Second,
		ReservationExpiryInterval: 2 * time.Minute,
		WatchdogInterval:          5 * time.Minute,
		AssetGCInterval:           15 * time.Minute,
		StuckPaymentThreshold:     5 * time.Minute,
		BatchLimit:                50,
	}
}

func normalizeBackgroundWorkerConfig(cfg BackgroundWorkerConfig) BackgroundWorkerConfig {
	def := DefaultBackgroundWorkerConfig()
	if cfg.OutboxInterval <= 0 {
		cfg.OutboxInterval = def.OutboxInterval
	}
	if cfg.VideoPollInterval <= 0 {
		cfg.VideoPollInterval = def.VideoPollInterval
	}
	if cfg.ReservationExpiryInterval <= 0 {
		cfg.ReservationExpiryInterval = def.ReservationExpiryInterval
	}
	if cfg.WatchdogInterval <= 0 {
		cfg.WatchdogInterval = def.WatchdogInterval
	}
	if cfg.AssetGCInterval <= 0 {
		cfg.AssetGCInterval = def.AssetGCInterval
	}
	if cfg.StuckPaymentThreshold <= 0 {
		cfg.StuckPaymentThreshold = def.StuckPaymentThreshold
	}
	if cfg.BatchLimit <= 0 {
		cfg.BatchLimit = def.BatchLimit
	}
	return cfg
}

// WatchdogTickReport summarizes one execution of RunWatchdogTick.
type WatchdogTickReport struct {
	ExpiredReservations int
	ReconciledAccounts  int
	DriftedAccounts     []ReconciliationResult
	StuckPaymentEvents  []PaymentEvent
}

// workerPostRPCSettleTimeout decouples post-RPC DB settlement and outbox completion from
// process shutdown cancellation so an upstream 200 OK is never left unsettled.
var workerPostRPCSettleTimeout = 15 * time.Second

// workerMaxConcurrentRPCs bounds concurrent upstream RPCs within a single worker tick.
const workerMaxConcurrentRPCs = 4

// workerMaxRPCClaimBatch caps items claimed per tick so at most two concurrent RPC waves
// run inside a single 180s lease window (2 * (60s RPC + 15s settle) = 150s < 180s).
const workerMaxRPCClaimBatch = 8

var workerPostRPCSettleRetryDelay = 25 * time.Millisecond

func newPostRPCSettleContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithTimeout(context.WithoutCancel(ctx), workerPostRPCSettleTimeout)
}

func cleanupGeneratedOutputAssets(ctx context.Context, assets []GeneratedOutputAsset) {
	if len(assets) == 0 {
		return
	}
	storage := DefaultAssetStorage()
	if storage == nil {
		return
	}
	for _, a := range assets {
		if key := strings.TrimSpace(a.StorageKey); key != "" {
			_ = storage.Delete(ctx, key)
		}
	}
}

func workerRPCConcurrency(db *gorm.DB) int {
	if db != nil && db.Dialector != nil && db.Dialector.Name() == "sqlite" {
		return 1
	}
	return workerMaxConcurrentRPCs
}

func runWorkerBatch[T any](items []T, concurrency int, label string, fn func(T) (bool, error)) (int, []error) {
	if concurrency <= 1 || len(items) <= 1 {
		var (
			processed int
			errs      []error
		)
		for _, item := range items {
			handled, err := func() (handled bool, err error) {
				defer func() {
					if r := recover(); r != nil {
						common.SysError(common.LogText("maas %s worker panic: %v", label, r))
						handled = false
						err = fmt.Errorf("worker panic: %v", r)
					}
				}()
				return fn(item)
			}()
			if err != nil {
				errs = append(errs, err)
			}
			if handled {
				processed++
			}
		}
		return processed, errs
	}

	var (
		mu        sync.Mutex
		processed int
		errs      []error
		wg        sync.WaitGroup
	)
	sem := make(chan struct{}, concurrency)
	for _, item := range items {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			defer func() {
				if r := recover(); r != nil {
					common.SysError(common.LogText("maas %s worker panic: %v", label, r))
					mu.Lock()
					errs = append(errs, fmt.Errorf("worker panic: %v", r))
					mu.Unlock()
				}
			}()
			handled, err := fn(item)
			mu.Lock()
			if err != nil {
				errs = append(errs, err)
			}
			if handled {
				processed++
			}
			mu.Unlock()
		})
	}
	wg.Wait()
	return processed, errs
}

// RunOutboxTick claims pending outbox events, completes internal maas.billing.settled events,
// executes async media job and asset transfer events with bounded concurrency so claimed items
// never outlive their lease, and marks unknown or errored events as failed for backoff retry.
func RunOutboxTick(ctx context.Context, db *gorm.DB, limit int) (int, error) {
	if db == nil {
		return 0, ErrMaaSUnavailable
	}
	concurrency := workerRPCConcurrency(db)
	maxBatch := 2 * concurrency
	if limit <= 0 || limit > maxBatch {
		limit = maxBatch
	}

	outboxSvc := NewOutboxService(db)
	events, deadLettered, err := outboxSvc.ClaimPendingOutboxEventsWithDeadLetters(ctx, limit, workerOutboxLease)
	if err != nil {
		return 0, err
	}

	var (
		processed int
		errs      []error
		rpcEvents []OutboxEvent
	)
	for _, evt := range deadLettered {
		convCtx, convCancel := newPostRPCSettleContext(ctx)
		handled, convErr := convergeDeadLetteredOutboxEvent(convCtx, db, evt)
		if convErr != nil {
			errs = append(errs, convErr)
			common.SysError(common.LogText("maas dead-letter outbox convergence failed: event_id=%d type=%s err=%v", evt.ID, evt.EventType, convErr))
			if retryErr := outboxSvc.RetryOutboxDeadLetterConvergence(convCtx, evt.ID, evt.LeaseVersion, convErr.Error(), 30*time.Second); retryErr != nil {
				errs = append(errs, fmt.Errorf("reschedule dead-letter convergence for outbox event %d: %w", evt.ID, retryErr))
			}
			convCancel()
			continue
		}
		if dlqErr := outboxSvc.MarkOutboxDeadLetter(convCtx, evt.ID, evt.LeaseVersion, evt.LastError); dlqErr != nil {
			errs = append(errs, fmt.Errorf("mark outbox event %d dead_letter after convergence: %w", evt.ID, dlqErr))
			convCancel()
			continue
		}
		convCancel()
		if handled {
			processed++
		}
	}
	for _, evt := range events {
		if evt.Destination == outboxDestinationInternal && evt.EventType == outboxEventTypeBillingSettled {
			if completeErr := outboxSvc.MarkOutboxCompleted(ctx, evt.ID, evt.LeaseVersion); completeErr != nil {
				errs = append(errs, fmt.Errorf("complete outbox event %d: %w", evt.ID, completeErr))
				continue
			}
			processed++
			continue
		}
		if evt.Destination == outboxDestinationInternal && evt.EventType == OutboxEventTypeReconciliationRequired {
			common.SysError(common.LogText(
				"maas operation reconciliation required alert: outbox_id=%d aggregate_type=%s aggregate_id=%d event_key=%s payload=%s",
				evt.ID, evt.AggregateType, evt.AggregateID, evt.EventKey, truncateText(evt.Payload, 1024),
			))
			if completeErr := outboxSvc.MarkOutboxCompleted(ctx, evt.ID, evt.LeaseVersion); completeErr != nil {
				errs = append(errs, fmt.Errorf("complete reconciliation_required outbox event %d: %w", evt.ID, completeErr))
				continue
			}
			processed++
			continue
		}
		if evt.Destination == outboxDestinationInternal {
			switch evt.EventType {
			case OutboxEventTypeAssetTransfer,
				OutboxEventTypeImageJobExecute,
				OutboxEventTypeAudioJobExecute,
				OutboxEventTypeVideoJobSubmit,
				OutboxEventTypeVideoJobCancel:
				rpcEvents = append(rpcEvents, evt)
				continue
			}
		}

		reason := fmt.Sprintf("unsupported outbox event destination=%q type=%q", evt.Destination, evt.EventType)
		if failErr := outboxSvc.MarkOutboxFailed(ctx, evt.ID, evt.LeaseVersion, reason, 0); failErr != nil {
			errs = append(errs, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr))
		}
	}

	dispatchRPCEvent := func(evt OutboxEvent) (bool, error) {
		switch evt.EventType {
		case OutboxEventTypeAssetTransfer:
			return handleAssetTransferOutboxEvent(ctx, db, outboxSvc, evt)
		case OutboxEventTypeImageJobExecute:
			return handleImageJobExecuteOutboxEvent(ctx, db, outboxSvc, evt)
		case OutboxEventTypeAudioJobExecute:
			return handleAudioJobExecuteOutboxEvent(ctx, db, outboxSvc, evt)
		case OutboxEventTypeVideoJobSubmit:
			return handleVideoJobSubmitOutboxEvent(ctx, db, outboxSvc, evt)
		case OutboxEventTypeVideoJobCancel:
			return handleVideoJobCancelOutboxEvent(ctx, db, outboxSvc, evt)
		default:
			return false, nil
		}
	}

	rpcProcessed, rpcErrs := runWorkerBatch(rpcEvents, concurrency, "outbox", dispatchRPCEvent)
	processed += rpcProcessed
	errs = append(errs, rpcErrs...)

	return processed, errors.Join(errs...)
}

func convergeDeadLetteredOutboxEvent(ctx context.Context, db *gorm.DB, evt OutboxEvent) (bool, error) {
	if evt.Destination != outboxDestinationInternal {
		return false, nil
	}
	convCtx, convCancel := newPostRPCSettleContext(ctx)
	defer convCancel()

	switch evt.EventType {
	case OutboxEventTypeAssetTransfer:
		var payload assetTransferOutboxPayload
		if err := common.UnmarshalJsonStr(evt.Payload, &payload); err != nil || payload.AssetID <= 0 {
			common.SysError(common.LogText("maas dead-letter asset transfer outbox event %d has invalid payload: %v", evt.ID, err))
			return false, nil
		}
		if err := markAssetTransferFailed(convCtx, db, payload.AssetID, payload.OperationID, time.Now().UTC().Unix()); err != nil {
			return false, fmt.Errorf("converge dead-lettered asset transfer outbox event %d (asset %d): %w", evt.ID, payload.AssetID, err)
		}
		return true, nil

	case OutboxEventTypeVideoJobCancel:
		var req VideoJobCancelRequest
		if err := common.UnmarshalJsonStr(evt.Payload, &req); err != nil || req.OperationID <= 0 || req.OrganizationID <= 0 {
			common.SysError(common.LogText("maas dead-letter video cancel outbox event %d has invalid payload: %v", evt.ID, err))
			return false, nil
		}
		attemptID := req.AttemptID
		if attemptID <= 0 {
			var latest OperationAttempt
			if err := db.WithContext(convCtx).
				Select("id").
				Where("operation_id = ?", req.OperationID).
				Order("attempt_no DESC, id DESC").
				First(&latest).Error; err == nil {
				attemptID = latest.ID
			}
		}
		jobSvc := NewJobService(db, nil)
		if markErr := jobSvc.MarkJobOutcomeUnknown(
			convCtx,
			req.OrganizationID,
			req.OperationID,
			attemptID,
			truncateText("video job cancel outbox lease expired after reaching max_attempts", workerErrorMessageMaxBytes),
		); markErr != nil && !errors.Is(markErr, ErrConflict) && !errors.Is(markErr, ErrNotFound) {
			return false, fmt.Errorf("converge dead-lettered video cancel outbox event %d (op %d): %w", evt.ID, req.OperationID, markErr)
		}
		return true, nil

	case OutboxEventTypeImageJobExecute, OutboxEventTypeAudioJobExecute, OutboxEventTypeVideoJobSubmit:
		var req struct {
			OperationID    int64 `json:"operation_id"`
			AttemptID      int64 `json:"attempt_id"`
			OrganizationID int64 `json:"organization_id"`
		}
		if err := common.UnmarshalJsonStr(evt.Payload, &req); err != nil || req.OperationID <= 0 || req.AttemptID <= 0 || req.OrganizationID <= 0 {
			common.SysError(common.LogText("maas dead-letter job execute outbox event %d (%s) has invalid payload: %v", evt.ID, evt.EventType, err))
			return false, nil
		}
		reason := truncateText(fmt.Sprintf("%s outbox lease expired after reaching max_attempts", evt.EventType), workerErrorMessageMaxBytes)
		nowUnix := time.Now().UTC().Unix()
		var (
			updatedOp Operation
			mutated   bool
			handled   bool
		)
		if err := db.WithContext(convCtx).Transaction(func(tx *gorm.DB) error {
			// Global lock order: Operation -> OperationAttempt.
			var op Operation
			if err := lockForUpdate(tx).Where("id = ? AND organization_id = ?", req.OperationID, req.OrganizationID).First(&op).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return nil
				}
				return fmt.Errorf("%w: lock operation %d for dead-letter convergence: %v", ErrMaaSUnavailable, req.OperationID, err)
			}
			switch op.ExecutionState {
			case ExecStateSucceeded, ExecStateFailed, ExecStateCancelled:
				return nil
			}

			var attempt OperationAttempt
			if err := lockForUpdate(tx).
				Where("id = ? AND operation_id = ?", req.AttemptID, req.OperationID).
				First(&attempt).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return nil
				}
				return fmt.Errorf("%w: lock attempt %d for dead-letter convergence: %v", ErrMaaSUnavailable, req.AttemptID, err)
			}
			if attempt.SubmitState != AttemptSubmitPending &&
				attempt.SubmitState != AttemptSubmitSubmitting &&
				attempt.SubmitState != AttemptSubmitUnknown {
				return nil
			}
			if attempt.SubmitState == AttemptSubmitSubmitting {
				reason = truncateText(fmt.Sprintf("%s outbox lease expired after reaching max_attempts while submitting", evt.EventType), workerErrorMessageMaxBytes)
			}

			// Guard submit_state transition so any racing stale worker's pending -> submitting claim fails.
			attRes := tx.Model(&OperationAttempt{}).
				Where("id = ? AND operation_id = ? AND submit_state IN ?", req.AttemptID, req.OperationID, []string{AttemptSubmitPending, AttemptSubmitSubmitting, AttemptSubmitUnknown}).
				Updates(map[string]any{
					"submit_state":  AttemptSubmitUnknown,
					"next_run_at":   int64(0),
					"error_message": reason,
					"updated_at":    nowUnix,
				})
			if attRes.Error != nil {
				return fmt.Errorf("%w: mark attempt %d outcome_unknown for dead-letter convergence: %v", ErrMaaSUnavailable, req.AttemptID, attRes.Error)
			}
			if attRes.RowsAffected == 0 {
				return nil
			}

			if op.ExecutionState == ExecStateOutcomeUnknown {
				handled = true
				return nil
			}
			switch op.ExecutionState {
			case ExecStateDispatching, ExecStateQueued, ExecStateRunning, ExecStateCancelRequested:
			default:
				return nil
			}

			opRes := tx.Model(&Operation{}).
				Where("id = ? AND version = ?", op.ID, op.Version).
				Updates(map[string]any{
					"execution_state": ExecStateOutcomeUnknown,
					"error_code":      "outcome_unknown",
					"version":         op.Version + 1,
					"updated_at":      nowUnix,
				})
			if opRes.Error != nil {
				return fmt.Errorf("%w: transition operation %d to outcome_unknown for dead-letter convergence: %v", ErrMaaSUnavailable, op.ID, opRes.Error)
			}
			if opRes.RowsAffected == 0 {
				return ErrVersionConflict
			}
			updatedOp = op
			mutated = true
			handled = true
			return nil
		}); err != nil {
			return false, fmt.Errorf("converge dead-lettered job execute outbox event %d (op %d): %w", evt.ID, req.OperationID, err)
		}
		if mutated {
			InvalidateJobStatusCache(convCtx, updatedOp.OrganizationID, updatedOp.ProjectID, updatedOp.PublicID)
		}
		return handled, nil

	default:
		return false, nil
	}
}

func classifyPostRPCSettleError(ctx context.Context, db *gorm.DB, opID int64, settleErr error) (shouldEscalate bool, alreadyOutcomeUnknown bool) {
	if settleErr == nil {
		return false, false
	}
	if !errors.Is(settleErr, ErrConflict) {
		return true, false
	}
	var curOp Operation
	loadErr := db.WithContext(ctx).Select("id", "execution_state").Where("id = ?", opID).First(&curOp).Error
	if loadErr != nil && !errors.Is(loadErr, gorm.ErrRecordNotFound) {
		return true, false
	}
	if loadErr == nil && curOp.ExecutionState == ExecStateOutcomeUnknown {
		return true, true
	}
	return false, false
}

func handleImageJobExecuteOutboxEvent(ctx context.Context, db *gorm.DB, outboxSvc *OutboxService, evt OutboxEvent) (bool, error) {
	var req ImageJobExecutionRequest
	if err := common.UnmarshalJsonStr(evt.Payload, &req); err != nil || req.OperationID <= 0 || req.AttemptID <= 0 || req.OrganizationID <= 0 {
		reason := "invalid image job execute payload: missing operation_id, attempt_id, or organization_id"
		if err != nil {
			reason = fmt.Sprintf("invalid image job execute payload: %v", err)
		}
		if failErr := outboxSvc.MarkOutboxFailed(ctx, evt.ID, evt.LeaseVersion, reason, 0); failErr != nil {
			return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
		}
		return false, nil
	}

	var op Operation
	if err := db.WithContext(ctx).Where("id = ? AND organization_id = ?", req.OperationID, req.OrganizationID).First(&op).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			if completeErr := outboxSvc.MarkOutboxCompleted(ctx, evt.ID, evt.LeaseVersion); completeErr != nil {
				return false, fmt.Errorf("complete outbox event %d: %w", evt.ID, completeErr)
			}
			return true, nil
		}
		if failErr := outboxSvc.MarkOutboxFailed(ctx, evt.ID, evt.LeaseVersion, fmt.Sprintf("load operation %d: %v", req.OperationID, err), 0); failErr != nil {
			return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
		}
		return false, nil
	}
	if slices.Contains(validTerminalExecStates, op.ExecutionState) {
		if completeErr := outboxSvc.MarkOutboxCompleted(ctx, evt.ID, evt.LeaseVersion); completeErr != nil {
			return false, fmt.Errorf("complete outbox event %d: %w", evt.ID, completeErr)
		}
		return true, nil
	}

	admissionSvc := NewAdmissionService(db, nil)
	executor := getDefaultImageJobExecutor()
	if executor == nil {
		if failOpErr := admissionSvc.FailAndReleaseLanguageOperation(ctx, FailLanguageInput{
			OrganizationID: req.OrganizationID,
			OperationID:    req.OperationID,
			AttemptID:      req.AttemptID,
			SubmitState:    AttemptSubmitFailed,
			ErrorCode:      ErrorCode(ErrMaaSUnavailable),
			ErrorMessage:   "image job executor is not configured",
			ReleaseReason:  "image_job_executor_unconfigured",
		}); failOpErr != nil && !errors.Is(failOpErr, ErrConflict) && !errors.Is(failOpErr, ErrNotFound) {
			if failErr := outboxSvc.MarkOutboxFailed(ctx, evt.ID, evt.LeaseVersion, failOpErr.Error(), 0); failErr != nil {
				return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
			}
			return false, fmt.Errorf("fail and release operation %d without executor: %w", req.OperationID, failOpErr)
		}
		InvalidateJobStatusCache(ctx, op.OrganizationID, op.ProjectID, op.PublicID)
		if completeErr := outboxSvc.MarkOutboxCompleted(ctx, evt.ID, evt.LeaseVersion); completeErr != nil {
			return false, fmt.Errorf("complete outbox event %d: %w", evt.ID, completeErr)
		}
		return true, nil
	}

	// Durable submit-before-RPC fence: atomically claim pending -> submitting BEFORE invoking
	// the upstream provider so a crash/lease-loss retry never triggers a blind duplicate paid call.
	claimNow := time.Now().UTC().Unix()
	claimRes := db.WithContext(ctx).Model(&OperationAttempt{}).
		Where("id = ? AND operation_id = ? AND submit_state = ?", req.AttemptID, req.OperationID, AttemptSubmitPending).
		Updates(map[string]any{
			"submit_state": AttemptSubmitSubmitting,
			"updated_at":   claimNow,
		})
	if claimRes.Error != nil {
		if failErr := outboxSvc.MarkOutboxFailed(ctx, evt.ID, evt.LeaseVersion, fmt.Sprintf("claim attempt %d for image execute: %v", req.AttemptID, claimRes.Error), 0); failErr != nil {
			return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
		}
		return false, nil
	}
	if claimRes.RowsAffected == 0 {
		jobSvc := NewJobService(db, nil)
		if markErr := jobSvc.MarkJobOutcomeUnknown(ctx, req.OrganizationID, req.OperationID, req.AttemptID, "image attempt already in progress or submitted on prior worker; refusing blind duplicate retry"); markErr != nil && !errors.Is(markErr, ErrConflict) && !errors.Is(markErr, ErrNotFound) {
			if failErr := outboxSvc.MarkOutboxFailed(ctx, evt.ID, evt.LeaseVersion, markErr.Error(), 0); failErr != nil {
				return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
			}
			return false, fmt.Errorf("mark image operation %d outcome_unknown on duplicate submit guard: %w", req.OperationID, markErr)
		}
		InvalidateJobStatusCache(ctx, op.OrganizationID, op.ProjectID, op.PublicID)
		if completeErr := outboxSvc.MarkOutboxCompleted(ctx, evt.ID, evt.LeaseVersion); completeErr != nil {
			return false, fmt.Errorf("complete outbox event %d: %w", evt.ID, completeErr)
		}
		return true, nil
	}

	rpcCtx, rpcCancel := context.WithTimeout(ctx, workerExecutorRPCTimeout)
	res, execErr := executor(rpcCtx, req)
	rpcCancel()

	// Decouple post-RPC settlement from shutdown cancellation so an upstream 200 OK
	// or uncertain failure is always persisted cleanly to the DB.
	settleCtx, settleCancel := newPostRPCSettleContext(ctx)
	defer func() { settleCancel() }()
	refreshSettleCtx := func() {
		if settleCtx.Err() != nil {
			settleCancel()
			settleCtx, settleCancel = newPostRPCSettleContext(ctx)
		}
	}

	if execErr == nil && res == nil {
		execErr = fmt.Errorf("%w: image job executor returned nil result", ErrInvalidInput)
	}
	if execErr == nil {
		jobSvc := NewJobService(db, nil)
		settleIn := SettleImageInput{
			OrganizationID:    req.OrganizationID,
			OperationID:       req.OperationID,
			AttemptID:         req.AttemptID,
			ProviderRequestID: res.ProviderRequestID,
			HTTPStatus:        res.HTTPStatus,
			LatencyMs:         res.LatencyMs,
			ActualImageCount:  res.ActualImageCount,
			PromptTokens:      res.PromptTokens,
			CompletionTokens:  res.CompletionTokens,
			ImageInputTokens:  res.ImageInputTokens,
			ImageOutputTokens: res.ImageOutputTokens,
			OutputURLs:        res.OutputURLs,
			OutputBase64Count: res.OutputBase64Count,
			OutputAssets:      res.OutputAssets,
			Body:              []byte(req.RequestBody),
		}
		_, settleErr := jobSvc.SettleImageOperation(settleCtx, settleIn)
		shouldEscalate, alreadyOutcomeUnknown := classifyPostRPCSettleError(settleCtx, db, op.ID, settleErr)
		if shouldEscalate && !alreadyOutcomeUnknown {
			if workerPostRPCSettleRetryDelay > 0 {
				time.Sleep(workerPostRPCSettleRetryDelay)
			}
			retryCtx, retryCancel := newPostRPCSettleContext(ctx)
			_, retryErr := jobSvc.SettleImageOperation(retryCtx, settleIn)
			shouldEscalate, _ = classifyPostRPCSettleError(retryCtx, db, op.ID, retryErr)
			retryCancel()
			if shouldEscalate {
				settleErr = retryErr
			} else {
				settleErr = nil
			}
		}
		refreshSettleCtx()
		if shouldEscalate {
			// Preserve generated output assets on disk and escalate to outcome_unknown / reconciliation_required
			// instead of deleting assets or retrying a fenced submitting attempt.
			capturedUsage := map[string]any{
				"actual_image_count":  res.ActualImageCount,
				"prompt_tokens":       res.PromptTokens,
				"completion_tokens":   res.CompletionTokens,
				"image_input_tokens":  res.ImageInputTokens,
				"image_output_tokens": res.ImageOutputTokens,
				"output_urls":         res.OutputURLs,
				"output_base64_count": res.OutputBase64Count,
				"output_assets":       res.OutputAssets,
				"output_asset_ids":    loadExistingOutputAssetPublicIDs(settleCtx, db, req.OperationID),
				"storage_keys":        extractOutputAssetStorageKeys(res.OutputAssets),
			}
			if err := finalizePostRPCWithRetry(
				ctx,
				settleCtx,
				db,
				outboxSvc,
				jobSvc,
				evt,
				op,
				req.AttemptID,
				res.ProviderRequestID,
				res.HTTPStatus,
				res.LatencyMs,
				"image",
				capturedUsage,
				settleErr,
			); err != nil {
				return false, err
			}
			refreshSettleCtx()
			InvalidateJobStatusCache(settleCtx, op.OrganizationID, op.ProjectID, op.PublicID)
			if completeErr := outboxSvc.MarkOutboxCompleted(settleCtx, evt.ID, evt.LeaseVersion); completeErr != nil {
				return false, fmt.Errorf("complete outbox event %d: %w", evt.ID, completeErr)
			}
			return true, nil
		}
		InvalidateJobStatusCache(settleCtx, op.OrganizationID, op.ProjectID, op.PublicID)
		if completeErr := outboxSvc.MarkOutboxCompleted(settleCtx, evt.ID, evt.LeaseVersion); completeErr != nil {
			return false, fmt.Errorf("complete outbox event %d: %w", evt.ID, completeErr)
		}
		return true, nil
	}

	// Uncertain timeout/network/5xx/shutdown errors after submit-fence claim MUST transition to
	// outcome_unknown while preserving the fund reservation — NEVER blind-retry a paid call.
	if errors.Is(execErr, ErrMaaSUnavailable) || errors.Is(execErr, context.DeadlineExceeded) || errors.Is(execErr, context.Canceled) {
		jobSvc := NewJobService(db, nil)
		if markErr := jobSvc.MarkJobOutcomeUnknown(settleCtx, req.OrganizationID, req.OperationID, req.AttemptID, truncateText(execErr.Error(), workerErrorMessageMaxBytes)); markErr != nil && !errors.Is(markErr, ErrConflict) && !errors.Is(markErr, ErrNotFound) {
			if failErr := outboxSvc.MarkOutboxFailed(settleCtx, evt.ID, evt.LeaseVersion, markErr.Error(), 0); failErr != nil {
				return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
			}
			return false, fmt.Errorf("mark image operation %d outcome_unknown: %w", req.OperationID, markErr)
		}
		InvalidateJobStatusCache(settleCtx, op.OrganizationID, op.ProjectID, op.PublicID)
		if completeErr := outboxSvc.MarkOutboxCompleted(settleCtx, evt.ID, evt.LeaseVersion); completeErr != nil {
			return false, fmt.Errorf("complete outbox event %d: %w", evt.ID, completeErr)
		}
		return true, nil
	}

	if failOpErr := admissionSvc.FailAndReleaseLanguageOperation(settleCtx, FailLanguageInput{
		OrganizationID: req.OrganizationID,
		OperationID:    req.OperationID,
		AttemptID:      req.AttemptID,
		SubmitState:    AttemptSubmitFailed,
		ErrorCode:      ErrorCode(execErr),
		ErrorMessage:   truncateText(execErr.Error(), workerErrorMessageMaxBytes),
		ReleaseReason:  "image_job_execution_failed",
	}); failOpErr != nil && !errors.Is(failOpErr, ErrConflict) && !errors.Is(failOpErr, ErrNotFound) {
		if failErr := outboxSvc.MarkOutboxFailed(settleCtx, evt.ID, evt.LeaseVersion, failOpErr.Error(), 0); failErr != nil {
			return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
		}
		return false, fmt.Errorf("fail and release operation %d: %w", req.OperationID, failOpErr)
	}

	if completeErr := outboxSvc.MarkOutboxCompleted(settleCtx, evt.ID, evt.LeaseVersion); completeErr != nil {
		return false, fmt.Errorf("complete outbox event %d: %w", evt.ID, completeErr)
	}
	InvalidateJobStatusCache(settleCtx, op.OrganizationID, op.ProjectID, op.PublicID)
	return true, nil
}

func handleAudioJobExecuteOutboxEvent(ctx context.Context, db *gorm.DB, outboxSvc *OutboxService, evt OutboxEvent) (bool, error) {
	var req AudioJobExecutionRequest
	if err := common.UnmarshalJsonStr(evt.Payload, &req); err != nil || req.OperationID <= 0 || req.AttemptID <= 0 || req.OrganizationID <= 0 {
		reason := "invalid audio job execute payload: missing operation_id, attempt_id, or organization_id"
		if err != nil {
			reason = fmt.Sprintf("invalid audio job execute payload: %v", err)
		}
		if failErr := outboxSvc.MarkOutboxFailed(ctx, evt.ID, evt.LeaseVersion, reason, 0); failErr != nil {
			return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
		}
		return false, nil
	}

	var op Operation
	if err := db.WithContext(ctx).Where("id = ? AND organization_id = ?", req.OperationID, req.OrganizationID).First(&op).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			if completeErr := outboxSvc.MarkOutboxCompleted(ctx, evt.ID, evt.LeaseVersion); completeErr != nil {
				return false, fmt.Errorf("complete outbox event %d: %w", evt.ID, completeErr)
			}
			return true, nil
		}
		if failErr := outboxSvc.MarkOutboxFailed(ctx, evt.ID, evt.LeaseVersion, fmt.Sprintf("load operation %d: %v", req.OperationID, err), 0); failErr != nil {
			return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
		}
		return false, nil
	}
	if slices.Contains(validTerminalExecStates, op.ExecutionState) {
		if completeErr := outboxSvc.MarkOutboxCompleted(ctx, evt.ID, evt.LeaseVersion); completeErr != nil {
			return false, fmt.Errorf("complete outbox event %d: %w", evt.ID, completeErr)
		}
		return true, nil
	}

	admissionSvc := NewAdmissionService(db, nil)
	executor := getDefaultAudioJobExecutor()
	if executor == nil {
		if failOpErr := admissionSvc.FailAndReleaseLanguageOperation(ctx, FailLanguageInput{
			OrganizationID: req.OrganizationID,
			OperationID:    req.OperationID,
			AttemptID:      req.AttemptID,
			SubmitState:    AttemptSubmitFailed,
			ErrorCode:      ErrorCode(ErrMaaSUnavailable),
			ErrorMessage:   "audio job executor is not configured",
			ReleaseReason:  "audio_job_executor_unconfigured",
		}); failOpErr != nil && !errors.Is(failOpErr, ErrConflict) && !errors.Is(failOpErr, ErrNotFound) {
			if failErr := outboxSvc.MarkOutboxFailed(ctx, evt.ID, evt.LeaseVersion, failOpErr.Error(), 0); failErr != nil {
				return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
			}
			return false, fmt.Errorf("fail and release audio operation %d without executor: %w", req.OperationID, failOpErr)
		}
		InvalidateJobStatusCache(ctx, op.OrganizationID, op.ProjectID, op.PublicID)
		if completeErr := outboxSvc.MarkOutboxCompleted(ctx, evt.ID, evt.LeaseVersion); completeErr != nil {
			return false, fmt.Errorf("complete outbox event %d: %w", evt.ID, completeErr)
		}
		return true, nil
	}

	// Durable submit-before-RPC fence: atomically claim pending -> submitting BEFORE invoking
	// the upstream provider so a crash/lease-loss retry never triggers a blind duplicate paid call.
	claimNow := time.Now().UTC().Unix()
	claimRes := db.WithContext(ctx).Model(&OperationAttempt{}).
		Where("id = ? AND operation_id = ? AND submit_state = ?", req.AttemptID, req.OperationID, AttemptSubmitPending).
		Updates(map[string]any{
			"submit_state": AttemptSubmitSubmitting,
			"updated_at":   claimNow,
		})
	if claimRes.Error != nil {
		if failErr := outboxSvc.MarkOutboxFailed(ctx, evt.ID, evt.LeaseVersion, fmt.Sprintf("claim attempt %d for audio execute: %v", req.AttemptID, claimRes.Error), 0); failErr != nil {
			return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
		}
		return false, nil
	}
	if claimRes.RowsAffected == 0 {
		jobSvc := NewJobService(db, nil)
		if markErr := jobSvc.MarkJobOutcomeUnknown(ctx, req.OrganizationID, req.OperationID, req.AttemptID, "audio attempt already in progress or submitted on prior worker; refusing blind duplicate retry"); markErr != nil && !errors.Is(markErr, ErrConflict) && !errors.Is(markErr, ErrNotFound) {
			if failErr := outboxSvc.MarkOutboxFailed(ctx, evt.ID, evt.LeaseVersion, markErr.Error(), 0); failErr != nil {
				return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
			}
			return false, fmt.Errorf("mark audio operation %d outcome_unknown on duplicate submit guard: %w", req.OperationID, markErr)
		}
		InvalidateJobStatusCache(ctx, op.OrganizationID, op.ProjectID, op.PublicID)
		if completeErr := outboxSvc.MarkOutboxCompleted(ctx, evt.ID, evt.LeaseVersion); completeErr != nil {
			return false, fmt.Errorf("complete outbox event %d: %w", evt.ID, completeErr)
		}
		return true, nil
	}

	rpcCtx, rpcCancel := context.WithTimeout(ctx, workerExecutorRPCTimeout)
	res, execErr := executor(rpcCtx, req)
	rpcCancel()

	settleCtx, settleCancel := newPostRPCSettleContext(ctx)
	defer func() { settleCancel() }()
	refreshSettleCtx := func() {
		if settleCtx.Err() != nil {
			settleCancel()
			settleCtx, settleCancel = newPostRPCSettleContext(ctx)
		}
	}

	if execErr == nil && res == nil {
		execErr = fmt.Errorf("%w: audio job executor returned nil result", ErrInvalidInput)
	}
	if execErr == nil {
		jobSvc := NewJobService(db, nil)
		settleIn := SettleAudioInput{
			OrganizationID:        req.OrganizationID,
			OperationID:           req.OperationID,
			AttemptID:             req.AttemptID,
			ProviderRequestID:     res.ProviderRequestID,
			HTTPStatus:            res.HTTPStatus,
			LatencyMs:             res.LatencyMs,
			ActualCharacters:      res.ActualCharacters,
			ActualDurationSeconds: res.ActualDurationSeconds,
			PromptTokens:          res.PromptTokens,
			CompletionTokens:      res.CompletionTokens,
			AudioInputTokens:      res.AudioInputTokens,
			AudioOutputTokens:     res.AudioOutputTokens,
			OutputAudioBytes:      res.OutputAudioBytes,
			PartialOutput:         res.PartialOutput,
			OutputAssets:          res.OutputAssets,
			Body:                  []byte(req.RequestBody),
		}
		_, settleErr := jobSvc.SettleAudioOperation(settleCtx, settleIn)
		shouldEscalate, alreadyOutcomeUnknown := classifyPostRPCSettleError(settleCtx, db, op.ID, settleErr)
		if shouldEscalate && !alreadyOutcomeUnknown {
			if workerPostRPCSettleRetryDelay > 0 {
				time.Sleep(workerPostRPCSettleRetryDelay)
			}
			retryCtx, retryCancel := newPostRPCSettleContext(ctx)
			_, retryErr := jobSvc.SettleAudioOperation(retryCtx, settleIn)
			shouldEscalate, _ = classifyPostRPCSettleError(retryCtx, db, op.ID, retryErr)
			retryCancel()
			if shouldEscalate {
				settleErr = retryErr
			} else {
				settleErr = nil
			}
		}
		refreshSettleCtx()
		if shouldEscalate {
			// Preserve generated output assets on disk and escalate to outcome_unknown / reconciliation_required
			// instead of deleting assets or retrying a fenced submitting attempt.
			capturedUsage := map[string]any{
				"actual_characters":       res.ActualCharacters,
				"actual_duration_seconds": res.ActualDurationSeconds,
				"prompt_tokens":           res.PromptTokens,
				"completion_tokens":       res.CompletionTokens,
				"audio_input_tokens":      res.AudioInputTokens,
				"audio_output_tokens":     res.AudioOutputTokens,
				"output_audio_bytes":      res.OutputAudioBytes,
				"partial_output":          res.PartialOutput,
				"output_assets":           res.OutputAssets,
				"output_asset_ids":        loadExistingOutputAssetPublicIDs(settleCtx, db, req.OperationID),
				"storage_keys":            extractOutputAssetStorageKeys(res.OutputAssets),
			}
			if err := finalizePostRPCWithRetry(
				ctx,
				settleCtx,
				db,
				outboxSvc,
				jobSvc,
				evt,
				op,
				req.AttemptID,
				res.ProviderRequestID,
				res.HTTPStatus,
				res.LatencyMs,
				"audio",
				capturedUsage,
				settleErr,
			); err != nil {
				return false, err
			}
			refreshSettleCtx()
			InvalidateJobStatusCache(settleCtx, op.OrganizationID, op.ProjectID, op.PublicID)
			if completeErr := outboxSvc.MarkOutboxCompleted(settleCtx, evt.ID, evt.LeaseVersion); completeErr != nil {
				return false, fmt.Errorf("complete outbox event %d: %w", evt.ID, completeErr)
			}
			return true, nil
		}
		InvalidateJobStatusCache(settleCtx, op.OrganizationID, op.ProjectID, op.PublicID)
		if completeErr := outboxSvc.MarkOutboxCompleted(settleCtx, evt.ID, evt.LeaseVersion); completeErr != nil {
			return false, fmt.Errorf("complete outbox event %d: %w", evt.ID, completeErr)
		}
		return true, nil
	}

	// Uncertain timeout/network/5xx/shutdown errors after submit-fence claim MUST transition to
	// outcome_unknown while preserving the fund reservation — NEVER blind-retry a paid call.
	if errors.Is(execErr, ErrMaaSUnavailable) || errors.Is(execErr, context.DeadlineExceeded) || errors.Is(execErr, context.Canceled) {
		jobSvc := NewJobService(db, nil)
		if markErr := jobSvc.MarkJobOutcomeUnknown(settleCtx, req.OrganizationID, req.OperationID, req.AttemptID, truncateText(execErr.Error(), workerErrorMessageMaxBytes)); markErr != nil && !errors.Is(markErr, ErrConflict) && !errors.Is(markErr, ErrNotFound) {
			if failErr := outboxSvc.MarkOutboxFailed(settleCtx, evt.ID, evt.LeaseVersion, markErr.Error(), 0); failErr != nil {
				return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
			}
			return false, fmt.Errorf("mark audio operation %d outcome_unknown: %w", req.OperationID, markErr)
		}
		InvalidateJobStatusCache(settleCtx, op.OrganizationID, op.ProjectID, op.PublicID)
		if completeErr := outboxSvc.MarkOutboxCompleted(settleCtx, evt.ID, evt.LeaseVersion); completeErr != nil {
			return false, fmt.Errorf("complete outbox event %d: %w", evt.ID, completeErr)
		}
		return true, nil
	}

	if failOpErr := admissionSvc.FailAndReleaseLanguageOperation(settleCtx, FailLanguageInput{
		OrganizationID: req.OrganizationID,
		OperationID:    req.OperationID,
		AttemptID:      req.AttemptID,
		SubmitState:    AttemptSubmitFailed,
		ErrorCode:      ErrorCode(execErr),
		ErrorMessage:   truncateText(execErr.Error(), workerErrorMessageMaxBytes),
		ReleaseReason:  "audio_job_execution_failed",
	}); failOpErr != nil && !errors.Is(failOpErr, ErrConflict) && !errors.Is(failOpErr, ErrNotFound) {
		if failErr := outboxSvc.MarkOutboxFailed(settleCtx, evt.ID, evt.LeaseVersion, failOpErr.Error(), 0); failErr != nil {
			return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
		}
		return false, fmt.Errorf("fail and release audio operation %d: %w", req.OperationID, failOpErr)
	}
	InvalidateJobStatusCache(settleCtx, op.OrganizationID, op.ProjectID, op.PublicID)

	if completeErr := outboxSvc.MarkOutboxCompleted(settleCtx, evt.ID, evt.LeaseVersion); completeErr != nil {
		return false, fmt.Errorf("complete outbox event %d: %w", evt.ID, completeErr)
	}
	return true, nil
}

func normalizeVideoProviderStatus(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", ExecStateQueued, "pending", "submitted":
		return ExecStateQueued
	case ExecStateRunning, "in_progress", "processing":
		return ExecStateRunning
	case ExecStateSucceeded, "completed", "success":
		return ExecStateSucceeded
	case ExecStateFailed, "error":
		return ExecStateFailed
	case ExecStateCancelled, "canceled":
		return ExecStateCancelled
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

func handleVideoJobSubmitOutboxEvent(ctx context.Context, db *gorm.DB, outboxSvc *OutboxService, evt OutboxEvent) (bool, error) {
	var req VideoJobSubmitRequest
	if err := common.UnmarshalJsonStr(evt.Payload, &req); err != nil || req.OperationID <= 0 || req.AttemptID <= 0 || req.OrganizationID <= 0 {
		reason := "invalid video job submit payload: missing operation_id, attempt_id, or organization_id"
		if err != nil {
			reason = fmt.Sprintf("invalid video job submit payload: %v", err)
		}
		if failErr := outboxSvc.MarkOutboxFailed(ctx, evt.ID, evt.LeaseVersion, reason, 0); failErr != nil {
			return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
		}
		return false, nil
	}

	var op Operation
	if err := db.WithContext(ctx).Where("id = ? AND organization_id = ?", req.OperationID, req.OrganizationID).First(&op).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			if completeErr := outboxSvc.MarkOutboxCompleted(ctx, evt.ID, evt.LeaseVersion); completeErr != nil {
				return false, fmt.Errorf("complete outbox event %d: %w", evt.ID, completeErr)
			}
			return true, nil
		}
		if failErr := outboxSvc.MarkOutboxFailed(ctx, evt.ID, evt.LeaseVersion, fmt.Sprintf("load operation %d: %v", req.OperationID, err), 0); failErr != nil {
			return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
		}
		return false, nil
	}
	if slices.Contains(validTerminalExecStates, op.ExecutionState) {
		if completeErr := outboxSvc.MarkOutboxCompleted(ctx, evt.ID, evt.LeaseVersion); completeErr != nil {
			return false, fmt.Errorf("complete outbox event %d: %w", evt.ID, completeErr)
		}
		return true, nil
	}
	if op.ExecutionState == ExecStateCancelRequested {
		var curAttempt OperationAttempt
		attErr := db.WithContext(ctx).Where("id = ? AND operation_id = ?", req.AttemptID, req.OperationID).First(&curAttempt).Error
		if attErr != nil && !errors.Is(attErr, gorm.ErrRecordNotFound) {
			if failErr := outboxSvc.MarkOutboxFailed(ctx, evt.ID, evt.LeaseVersion, fmt.Sprintf("load attempt %d: %v", req.AttemptID, attErr), 0); failErr != nil {
				return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
			}
			return false, fmt.Errorf("load attempt %d for operation %d: %w", req.AttemptID, req.OperationID, attErr)
		}
		if attErr == nil && curAttempt.SubmitState != AttemptSubmitPending {
			jobSvc := NewJobService(db, nil)
			if markErr := jobSvc.MarkJobOutcomeUnknown(ctx, req.OrganizationID, req.OperationID, req.AttemptID, "cancel requested after submit RPC was already initiated"); markErr != nil && !errors.Is(markErr, ErrConflict) && !errors.Is(markErr, ErrNotFound) {
				if failErr := outboxSvc.MarkOutboxFailed(ctx, evt.ID, evt.LeaseVersion, markErr.Error(), 0); failErr != nil {
					return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
				}
				return false, fmt.Errorf("mark video operation %d outcome_unknown: %w", req.OperationID, markErr)
			}
			InvalidateJobStatusCache(ctx, op.OrganizationID, op.ProjectID, op.PublicID)
			if completeErr := outboxSvc.MarkOutboxCompleted(ctx, evt.ID, evt.LeaseVersion); completeErr != nil {
				return false, fmt.Errorf("complete outbox event %d: %w", evt.ID, completeErr)
			}
			return true, nil
		}
		if cancelErr := cancelAndReleaseVideoOperation(ctx, db, op, req.AttemptID, "cancelled_before_submit", true); cancelErr != nil && !errors.Is(cancelErr, ErrNotFound) {
			if errors.Is(cancelErr, ErrConflict) {
				jobSvc := NewJobService(db, nil)
				if markErr := jobSvc.MarkJobOutcomeUnknown(ctx, req.OrganizationID, req.OperationID, req.AttemptID, "cancel conflicted with concurrent submit initiation"); markErr != nil && !errors.Is(markErr, ErrConflict) && !errors.Is(markErr, ErrNotFound) {
					if failErr := outboxSvc.MarkOutboxFailed(ctx, evt.ID, evt.LeaseVersion, markErr.Error(), 0); failErr != nil {
						return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
					}
					return false, fmt.Errorf("mark video operation %d outcome_unknown after cancel conflict: %w", req.OperationID, markErr)
				}
				InvalidateJobStatusCache(ctx, op.OrganizationID, op.ProjectID, op.PublicID)
				if completeErr := outboxSvc.MarkOutboxCompleted(ctx, evt.ID, evt.LeaseVersion); completeErr != nil {
					return false, fmt.Errorf("complete outbox event %d: %w", evt.ID, completeErr)
				}
				return true, nil
			}
			if failErr := outboxSvc.MarkOutboxFailed(ctx, evt.ID, evt.LeaseVersion, cancelErr.Error(), 0); failErr != nil {
				return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
			}
			return false, fmt.Errorf("cancel operation %d before submit: %w", req.OperationID, cancelErr)
		}
		InvalidateJobStatusCache(ctx, op.OrganizationID, op.ProjectID, op.PublicID)
		if completeErr := outboxSvc.MarkOutboxCompleted(ctx, evt.ID, evt.LeaseVersion); completeErr != nil {
			return false, fmt.Errorf("complete outbox event %d: %w", evt.ID, completeErr)
		}
		return true, nil
	}

	admissionSvc := NewAdmissionService(db, nil)
	submitter := getDefaultVideoJobSubmitter()
	if submitter == nil {
		if failOpErr := admissionSvc.FailAndReleaseLanguageOperation(ctx, FailLanguageInput{
			OrganizationID: req.OrganizationID,
			OperationID:    req.OperationID,
			AttemptID:      req.AttemptID,
			SubmitState:    AttemptSubmitFailed,
			ErrorCode:      ErrorCode(ErrMaaSUnavailable),
			ErrorMessage:   "video job submitter is not configured",
			ReleaseReason:  "video_job_submitter_unconfigured",
		}); failOpErr != nil && !errors.Is(failOpErr, ErrConflict) && !errors.Is(failOpErr, ErrNotFound) {
			if failErr := outboxSvc.MarkOutboxFailed(ctx, evt.ID, evt.LeaseVersion, failOpErr.Error(), 0); failErr != nil {
				return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
			}
			return false, fmt.Errorf("fail and release video operation %d without submitter: %w", req.OperationID, failOpErr)
		}
		InvalidateJobStatusCache(ctx, op.OrganizationID, op.ProjectID, op.PublicID)
		if completeErr := outboxSvc.MarkOutboxCompleted(ctx, evt.ID, evt.LeaseVersion); completeErr != nil {
			return false, fmt.Errorf("complete outbox event %d: %w", evt.ID, completeErr)
		}
		return true, nil
	}

	// Durable submit-before-RPC fence: atomically claim pending -> submitting BEFORE invoking
	// the upstream provider so a crash/lease-loss retry never triggers a blind duplicate submit.
	claimNow := time.Now().UTC().Unix()
	claimRes := db.WithContext(ctx).Model(&OperationAttempt{}).
		Where("id = ? AND operation_id = ? AND submit_state = ?", req.AttemptID, req.OperationID, AttemptSubmitPending).
		Updates(map[string]any{
			"submit_state": AttemptSubmitSubmitting,
			"updated_at":   claimNow,
		})
	if claimRes.Error != nil {
		if failErr := outboxSvc.MarkOutboxFailed(ctx, evt.ID, evt.LeaseVersion, fmt.Sprintf("claim attempt %d for submit: %v", req.AttemptID, claimRes.Error), 0); failErr != nil {
			return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
		}
		return false, nil
	}
	if claimRes.RowsAffected == 0 {
		jobSvc := NewJobService(db, nil)
		if markErr := jobSvc.MarkJobOutcomeUnknown(ctx, req.OrganizationID, req.OperationID, req.AttemptID, "submit attempt already in progress or submitted on prior worker; refusing blind duplicate retry"); markErr != nil && !errors.Is(markErr, ErrConflict) && !errors.Is(markErr, ErrNotFound) {
			if failErr := outboxSvc.MarkOutboxFailed(ctx, evt.ID, evt.LeaseVersion, markErr.Error(), 0); failErr != nil {
				return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
			}
			return false, fmt.Errorf("mark video operation %d outcome_unknown on duplicate submit guard: %w", req.OperationID, markErr)
		}
		InvalidateJobStatusCache(ctx, op.OrganizationID, op.ProjectID, op.PublicID)
		if completeErr := outboxSvc.MarkOutboxCompleted(ctx, evt.ID, evt.LeaseVersion); completeErr != nil {
			return false, fmt.Errorf("complete outbox event %d: %w", evt.ID, completeErr)
		}
		return true, nil
	}

	rpcCtx, rpcCancel := context.WithTimeout(ctx, workerExecutorRPCTimeout)
	res, submitErr := submitter(rpcCtx, req)
	rpcCancel()

	settleCtx, settleCancel := newPostRPCSettleContext(ctx)
	defer settleCancel()

	if submitErr != nil {
		// Section 4.2: uncertain timeout/network/shutdown errors MUST transition to outcome_unknown
		// while preserving the fund reservation — NEVER blind retry!
		if errors.Is(submitErr, ErrMaaSUnavailable) || errors.Is(submitErr, context.DeadlineExceeded) || errors.Is(submitErr, context.Canceled) {
			jobSvc := NewJobService(db, nil)
			if markErr := jobSvc.MarkJobOutcomeUnknown(settleCtx, req.OrganizationID, req.OperationID, req.AttemptID, truncateText(submitErr.Error(), workerErrorMessageMaxBytes)); markErr != nil && !errors.Is(markErr, ErrConflict) && !errors.Is(markErr, ErrNotFound) {
				if failErr := outboxSvc.MarkOutboxFailed(settleCtx, evt.ID, evt.LeaseVersion, markErr.Error(), 0); failErr != nil {
					return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
				}
				return false, fmt.Errorf("mark video operation %d outcome_unknown: %w", req.OperationID, markErr)
			}
			InvalidateJobStatusCache(settleCtx, op.OrganizationID, op.ProjectID, op.PublicID)
			if completeErr := outboxSvc.MarkOutboxCompleted(settleCtx, evt.ID, evt.LeaseVersion); completeErr != nil {
				return false, fmt.Errorf("complete outbox event %d: %w", evt.ID, completeErr)
			}
			return true, nil
		}

		// Permanent 4xx / invalid input error: fail and release reservation cleanly.
		if failOpErr := admissionSvc.FailAndReleaseLanguageOperation(settleCtx, FailLanguageInput{
			OrganizationID: req.OrganizationID,
			OperationID:    req.OperationID,
			AttemptID:      req.AttemptID,
			SubmitState:    AttemptSubmitFailed,
			ErrorCode:      ErrorCode(submitErr),
			ErrorMessage:   truncateText(submitErr.Error(), workerErrorMessageMaxBytes),
			ReleaseReason:  "video_job_submit_failed",
		}); failOpErr != nil && !errors.Is(failOpErr, ErrConflict) && !errors.Is(failOpErr, ErrNotFound) {
			if failErr := outboxSvc.MarkOutboxFailed(settleCtx, evt.ID, evt.LeaseVersion, failOpErr.Error(), 0); failErr != nil {
				return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
			}
			return false, fmt.Errorf("fail and release video operation %d: %w", req.OperationID, failOpErr)
		}
		InvalidateJobStatusCache(settleCtx, op.OrganizationID, op.ProjectID, op.PublicID)
		if completeErr := outboxSvc.MarkOutboxCompleted(settleCtx, evt.ID, evt.LeaseVersion); completeErr != nil {
			return false, fmt.Errorf("complete outbox event %d: %w", evt.ID, completeErr)
		}
		return true, nil
	}

	if res == nil {
		if failOpErr := admissionSvc.FailAndReleaseLanguageOperation(settleCtx, FailLanguageInput{
			OrganizationID: req.OrganizationID,
			OperationID:    req.OperationID,
			AttemptID:      req.AttemptID,
			SubmitState:    AttemptSubmitFailed,
			ErrorCode:      ErrorCode(ErrInvalidInput),
			ErrorMessage:   "video job submitter returned nil result",
			ReleaseReason:  "video_job_submit_nil_result",
		}); failOpErr != nil && !errors.Is(failOpErr, ErrConflict) && !errors.Is(failOpErr, ErrNotFound) {
			if failErr := outboxSvc.MarkOutboxFailed(settleCtx, evt.ID, evt.LeaseVersion, failOpErr.Error(), 0); failErr != nil {
				return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
			}
			return false, fmt.Errorf("fail and release video operation %d: %w", req.OperationID, failOpErr)
		}
		InvalidateJobStatusCache(settleCtx, op.OrganizationID, op.ProjectID, op.PublicID)
		if completeErr := outboxSvc.MarkOutboxCompleted(settleCtx, evt.ID, evt.LeaseVersion); completeErr != nil {
			return false, fmt.Errorf("complete outbox event %d: %w", evt.ID, completeErr)
		}
		return true, nil
	}

	status := normalizeVideoProviderStatus(res.Status)
	switch status {
	case ExecStateSucceeded:
		jobSvc := NewJobService(db, nil)
		_, settleErr := jobSvc.SettleVideoOperation(settleCtx, SettleVideoInput{
			OrganizationID:        req.OrganizationID,
			OperationID:           req.OperationID,
			AttemptID:             req.AttemptID,
			ProviderRequestID:     res.ProviderRequestID,
			HTTPStatus:            res.HTTPStatus,
			LatencyMs:             res.LatencyMs,
			ActualDurationSeconds: res.ActualDurationSeconds,
			OutputURLs:            res.OutputURLs,
			Body:                  []byte(req.RequestBody),
		})
		if settleErr != nil {
			shouldEscalate := !errors.Is(settleErr, ErrConflict)
			reloadedOutcomeUnknown := false
			if errors.Is(settleErr, ErrConflict) {
				var curOp Operation
				loadErr := db.WithContext(settleCtx).Select("id", "execution_state").Where("id = ?", op.ID).First(&curOp).Error
				if loadErr != nil && !errors.Is(loadErr, gorm.ErrRecordNotFound) {
					shouldEscalate = true
				} else if loadErr == nil && curOp.ExecutionState == ExecStateOutcomeUnknown {
					shouldEscalate = true
					reloadedOutcomeUnknown = true
				}
			}
			if shouldEscalate && !reloadedOutcomeUnknown {
				retryCtx, retryCancel := newPostRPCSettleContext(ctx)
				_, retryErr := jobSvc.SettleVideoOperation(retryCtx, SettleVideoInput{
					OrganizationID:        req.OrganizationID,
					OperationID:           req.OperationID,
					AttemptID:             req.AttemptID,
					ProviderRequestID:     res.ProviderRequestID,
					HTTPStatus:            res.HTTPStatus,
					LatencyMs:             res.LatencyMs,
					ActualDurationSeconds: res.ActualDurationSeconds,
					OutputURLs:            res.OutputURLs,
					Body:                  []byte(req.RequestBody),
				})
				retryCancel()
				if retryErr == nil || (errors.Is(retryErr, ErrConflict) && func() bool {
					var curOp Operation
					return db.WithContext(settleCtx).Select("id", "execution_state").Where("id = ?", op.ID).First(&curOp).Error == nil && curOp.ExecutionState != ExecStateOutcomeUnknown
				}()) {
					settleErr = nil
					shouldEscalate = false
				} else {
					settleErr = retryErr
				}
			}
			if shouldEscalate {
				if settleCtx.Err() != nil {
					settleCtx, settleCancel = newPostRPCSettleContext(ctx)
					defer settleCancel()
				}
				outputAssetIDs := loadExistingOutputAssetPublicIDs(settleCtx, db, req.OperationID)
				capturedUsage := map[string]any{
					"actual_duration_seconds": res.ActualDurationSeconds,
					"output_urls":             res.OutputURLs,
					"output_asset_ids":        outputAssetIDs,
				}
				finErr := finalizePostRPCSettlementFailure(
					settleCtx,
					db,
					op,
					req.AttemptID,
					res.ProviderRequestID,
					res.HTTPStatus,
					max(res.LatencyMs, int64(0)),
					"video",
					capturedUsage,
					settleErr,
				)
				if finErr != nil && !errors.Is(finErr, ErrConflict) && !errors.Is(finErr, ErrNotFound) {
					finRetryCtx, finRetryCancel := newPostRPCSettleContext(ctx)
					finErr = finalizePostRPCSettlementFailure(
						finRetryCtx,
						db,
						op,
						req.AttemptID,
						res.ProviderRequestID,
						res.HTTPStatus,
						max(res.LatencyMs, int64(0)),
						"video",
						capturedUsage,
						settleErr,
					)
					finRetryCancel()
					if finErr != nil && !errors.Is(finErr, ErrConflict) && !errors.Is(finErr, ErrNotFound) {
						combinedErr := fmt.Sprintf("%s; finalize: %s", settleErr.Error(), finErr.Error())
						truncatedErr := truncateText(combinedErr, workerErrorMessageMaxBytes)
						errPersistCtx, errPersistCancel := newPostRPCSettleContext(ctx)
						// Durably persist combinedErr before scheduling a retry: Attempt #2
						// hits claimRes.RowsAffected==0 and MarkOutboxCompleted clears last_error.
						if markErr := jobSvc.MarkJobOutcomeUnknown(errPersistCtx, req.OrganizationID, req.OperationID, req.AttemptID, truncatedErr); markErr != nil && !errors.Is(markErr, ErrConflict) && !errors.Is(markErr, ErrNotFound) {
							common.SysError(common.LogText("maas video finalize retry failed to persist outcome_unknown error for operation %d: %v", req.OperationID, markErr))
						} else if req.AttemptID > 0 {
							// MarkJobOutcomeUnknown returns early when op is already outcome_unknown;
							// explicitly record combinedErr on the attempt so diagnostics are retained.
							if updErr := db.WithContext(errPersistCtx).Model(&OperationAttempt{}).
								Where("id = ? AND operation_id = ?", req.AttemptID, req.OperationID).
								Updates(map[string]any{
									"submit_state":  AttemptSubmitUnknown,
									"error_message": truncatedErr,
									"updated_at":    time.Now().UTC().Unix(),
								}).Error; updErr != nil {
								common.SysError(common.LogText("maas video finalize retry failed to update attempt error for operation %d: %v", req.OperationID, updErr))
							}
						}
						common.SysError(common.LogText("maas video finalize retry exhausted for operation %d (duration=%ds, assets=%d): %s", req.OperationID, res.ActualDurationSeconds, len(outputAssetIDs), truncatedErr))
						if failErr := outboxSvc.MarkOutboxFailed(errPersistCtx, evt.ID, evt.LeaseVersion, combinedErr, 0); failErr != nil {
							errPersistCancel()
							return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
						}
						errPersistCancel()
						return false, fmt.Errorf("settle video operation %d: %w", req.OperationID, settleErr)
					}
				}
				if settleCtx.Err() != nil {
					settleCtx, settleCancel = newPostRPCSettleContext(ctx)
					defer settleCancel()
				}
				InvalidateJobStatusCache(settleCtx, op.OrganizationID, op.ProjectID, op.PublicID)
				if completeErr := outboxSvc.MarkOutboxCompleted(settleCtx, evt.ID, evt.LeaseVersion); completeErr != nil {
					return false, fmt.Errorf("complete outbox event %d: %w", evt.ID, completeErr)
				}
				return true, nil
			}
		}
		InvalidateJobStatusCache(settleCtx, op.OrganizationID, op.ProjectID, op.PublicID)

	case ExecStateQueued, ExecStateRunning:
		if strings.TrimSpace(res.ProviderTaskID) == "" {
			jobSvc := NewJobService(db, nil)
			if markErr := jobSvc.MarkJobOutcomeUnknown(settleCtx, req.OrganizationID, req.OperationID, req.AttemptID, fmt.Sprintf("video job submit returned %s without provider_task_id", status)); markErr != nil && !errors.Is(markErr, ErrConflict) && !errors.Is(markErr, ErrNotFound) {
				if failErr := outboxSvc.MarkOutboxFailed(settleCtx, evt.ID, evt.LeaseVersion, markErr.Error(), 0); failErr != nil {
					return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
				}
				return false, fmt.Errorf("mark video operation %d outcome_unknown for empty provider_task_id: %w", req.OperationID, markErr)
			}
			InvalidateJobStatusCache(settleCtx, op.OrganizationID, op.ProjectID, op.PublicID)
			break
		}
		now := time.Now().UTC().Unix()
		if err := markVideoAttemptSubmitted(settleCtx, db, req.OrganizationID, req.OperationID, req.AttemptID, status, res, now); err != nil && !errors.Is(err, ErrConflict) {
			if failErr := outboxSvc.MarkOutboxFailed(settleCtx, evt.ID, evt.LeaseVersion, err.Error(), 0); failErr != nil {
				return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
			}
			return false, fmt.Errorf("mark video operation %d submitted: %w", req.OperationID, err)
		}
		InvalidateJobStatusCache(settleCtx, op.OrganizationID, op.ProjectID, op.PublicID)

	case ExecStateCancelled:
		if cancelErr := cancelAndReleaseVideoOperation(settleCtx, db, op, req.AttemptID, "provider_cancelled_on_submit", false); cancelErr != nil && !errors.Is(cancelErr, ErrConflict) && !errors.Is(cancelErr, ErrNotFound) {
			if failErr := outboxSvc.MarkOutboxFailed(settleCtx, evt.ID, evt.LeaseVersion, cancelErr.Error(), 0); failErr != nil {
				return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
			}
			return false, fmt.Errorf("cancel video operation %d: %w", req.OperationID, cancelErr)
		}
		InvalidateJobStatusCache(settleCtx, op.OrganizationID, op.ProjectID, op.PublicID)

	case ExecStateFailed:
		if failOpErr := admissionSvc.FailAndReleaseLanguageOperation(settleCtx, FailLanguageInput{
			OrganizationID:    req.OrganizationID,
			OperationID:       req.OperationID,
			AttemptID:         req.AttemptID,
			SubmitState:       AttemptSubmitFailed,
			ProviderRequestID: res.ProviderRequestID,
			ProviderTaskID:    res.ProviderTaskID,
			HTTPStatus:        res.HTTPStatus,
			LatencyMs:         res.LatencyMs,
			ErrorCode:         "upstream_failed",
			ErrorMessage:      fmt.Sprintf("video job submit returned status %q", res.Status),
			ReleaseReason:     "video_job_submit_provider_failed",
		}); failOpErr != nil && !errors.Is(failOpErr, ErrConflict) && !errors.Is(failOpErr, ErrNotFound) {
			if failErr := outboxSvc.MarkOutboxFailed(settleCtx, evt.ID, evt.LeaseVersion, failOpErr.Error(), 0); failErr != nil {
				return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
			}
			return false, fmt.Errorf("fail and release video operation %d: %w", req.OperationID, failOpErr)
		}
		InvalidateJobStatusCache(settleCtx, op.OrganizationID, op.ProjectID, op.PublicID)

	default:
		jobSvc := NewJobService(db, nil)
		if markErr := jobSvc.MarkJobOutcomeUnknown(settleCtx, req.OrganizationID, req.OperationID, req.AttemptID, truncateText(fmt.Sprintf("video job submit returned unrecognized status %q", res.Status), workerErrorMessageMaxBytes)); markErr != nil && !errors.Is(markErr, ErrConflict) && !errors.Is(markErr, ErrNotFound) {
			if failErr := outboxSvc.MarkOutboxFailed(settleCtx, evt.ID, evt.LeaseVersion, markErr.Error(), 0); failErr != nil {
				return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
			}
			return false, fmt.Errorf("mark video operation %d outcome_unknown for unrecognized status %q: %w", req.OperationID, res.Status, markErr)
		}
		InvalidateJobStatusCache(settleCtx, op.OrganizationID, op.ProjectID, op.PublicID)
	}

	if completeErr := outboxSvc.MarkOutboxCompleted(settleCtx, evt.ID, evt.LeaseVersion); completeErr != nil {
		return false, fmt.Errorf("complete outbox event %d: %w", evt.ID, completeErr)
	}
	return true, nil
}

func markVideoAttemptSubmitted(ctx context.Context, db *gorm.DB, orgID, opID, attemptID int64, execState string, res *VideoJobSubmitResult, now int64) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var lockedOp Operation
		if err := lockForUpdate(tx).Where("id = ? AND organization_id = ?", opID, orgID).First(&lockedOp).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return fmt.Errorf("%w: lock video operation %d: %v", ErrMaaSUnavailable, opID, err)
		}
		if slices.Contains(validTerminalExecStates, lockedOp.ExecutionState) {
			return fmt.Errorf("%w: operation %d already terminal %s", ErrConflict, opID, lockedOp.ExecutionState)
		}

		// Preserve cancel_requested if a cancellation arrived while submit was in flight.
		if lockedOp.ExecutionState != ExecStateCancelRequested && lockedOp.ExecutionState != execState {
			opRes := tx.Model(&Operation{}).
				Where("id = ? AND version = ?", lockedOp.ID, lockedOp.Version).
				Updates(map[string]any{
					"execution_state": execState,
					"version":         lockedOp.Version + 1,
					"updated_at":      now,
				})
			if opRes.Error != nil {
				return fmt.Errorf("%w: update video operation state: %v", ErrMaaSUnavailable, opRes.Error)
			}
			if opRes.RowsAffected == 0 {
				return ErrVersionConflict
			}
		}

		var lockedAttempt OperationAttempt
		if err := lockForUpdate(tx).Where("id = ? AND operation_id = ?", attemptID, opID).First(&lockedAttempt).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return fmt.Errorf("%w: lock video attempt %d: %v", ErrMaaSUnavailable, attemptID, err)
		}
		updates := map[string]any{
			"provider_task_id": strings.TrimSpace(res.ProviderTaskID),
			"submit_state":     AttemptSubmitSubmitted,
			"http_status":      res.HTTPStatus,
			"next_run_at":      now + videoInitialPollDelaySeconds,
			"lease_version":    lockedAttempt.LeaseVersion + 1,
			"updated_at":       now,
		}
		if reqID := strings.TrimSpace(res.ProviderRequestID); reqID != "" {
			updates["provider_request_id"] = reqID
		}
		attRes := tx.Model(&OperationAttempt{}).
			Where("id = ? AND lease_version = ?", lockedAttempt.ID, lockedAttempt.LeaseVersion).
			Updates(updates)
		if attRes.Error != nil {
			return fmt.Errorf("%w: update video attempt %d: %v", ErrMaaSUnavailable, attemptID, attRes.Error)
		}
		if attRes.RowsAffected == 0 {
			return ErrVersionConflict
		}
		return nil
	})
}

func handleVideoJobCancelOutboxEvent(ctx context.Context, db *gorm.DB, outboxSvc *OutboxService, evt OutboxEvent) (bool, error) {
	var req VideoJobCancelRequest
	if err := common.UnmarshalJsonStr(evt.Payload, &req); err != nil || req.OperationID <= 0 || req.OrganizationID <= 0 {
		reason := "invalid video job cancel payload: missing operation_id or organization_id"
		if err != nil {
			reason = fmt.Sprintf("invalid video job cancel payload: %v", err)
		}
		if failErr := outboxSvc.MarkOutboxFailed(ctx, evt.ID, evt.LeaseVersion, reason, 0); failErr != nil {
			return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
		}
		return false, nil
	}

	var op Operation
	if err := db.WithContext(ctx).Where("id = ? AND organization_id = ?", req.OperationID, req.OrganizationID).First(&op).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			if completeErr := outboxSvc.MarkOutboxCompleted(ctx, evt.ID, evt.LeaseVersion); completeErr != nil {
				return false, fmt.Errorf("complete outbox event %d: %w", evt.ID, completeErr)
			}
			return true, nil
		}
		if failErr := outboxSvc.MarkOutboxFailed(ctx, evt.ID, evt.LeaseVersion, fmt.Sprintf("load operation %d: %v", req.OperationID, err), 0); failErr != nil {
			return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
		}
		return false, nil
	}
	if slices.Contains(validTerminalExecStates, op.ExecutionState) {
		if completeErr := outboxSvc.MarkOutboxCompleted(ctx, evt.ID, evt.LeaseVersion); completeErr != nil {
			return false, fmt.Errorf("complete outbox event %d: %w", evt.ID, completeErr)
		}
		return true, nil
	}

	var attempt OperationAttempt
	attemptLoaded := false
	if req.AttemptID > 0 {
		if err := db.WithContext(ctx).Where("id = ? AND operation_id = ?", req.AttemptID, op.ID).First(&attempt).Error; err == nil {
			attemptLoaded = true
		}
	} else {
		if err := db.WithContext(ctx).Where("operation_id = ?", op.ID).Order("attempt_no DESC").First(&attempt).Error; err == nil {
			attemptLoaded = true
		}
	}
	if attemptLoaded {
		req.AttemptID = attempt.ID
		if strings.TrimSpace(req.ProviderTaskID) == "" {
			req.ProviderTaskID = strings.TrimSpace(attempt.ProviderTaskID)
		}
		if req.ChannelID <= 0 {
			req.ChannelID = attempt.ChannelID
		}
		if req.BindingID <= 0 {
			req.BindingID = attempt.BindingID
		}
	}

	effectiveMaxTries := evt.MaxAttempts
	if effectiveMaxTries <= 0 {
		effectiveMaxTries = defaultOutboxMaxTries
	}
	retriesExhausted := evt.Attempts >= effectiveMaxTries || evt.Attempts >= defaultOutboxMaxTries

	escalateCancelToOutcomeUnknown := func(escCtx context.Context, reason string) (bool, error) {
		jobSvc := NewJobService(db, nil)
		if markErr := jobSvc.MarkJobOutcomeUnknown(escCtx, op.OrganizationID, op.ID, req.AttemptID, truncateText(reason, workerErrorMessageMaxBytes)); markErr != nil && !errors.Is(markErr, ErrConflict) && !errors.Is(markErr, ErrNotFound) {
			if failErr := outboxSvc.MarkOutboxFailed(escCtx, evt.ID, evt.LeaseVersion, markErr.Error(), 0); failErr != nil {
				return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
			}
			return false, fmt.Errorf("mark video operation %d outcome_unknown on cancel escalation: %w", op.ID, markErr)
		}
		InvalidateJobStatusCache(escCtx, op.OrganizationID, op.ProjectID, op.PublicID)
		if completeErr := outboxSvc.MarkOutboxCompleted(escCtx, evt.ID, evt.LeaseVersion); completeErr != nil {
			return false, fmt.Errorf("complete outbox event %d: %w", evt.ID, completeErr)
		}
		return true, nil
	}

	// Only cancel-and-release immediately when provider_task_id is empty AND submit_state is strictly pending.
	// If submit_state is submitting, a submit RPC is in flight — defer while fresh, or escalate to
	// outcome_unknown once submitting is stale past workerOutboxLease (180s) or cancel retries are exhausted.
	if strings.TrimSpace(req.ProviderTaskID) == "" {
		if attemptLoaded && attempt.SubmitState == AttemptSubmitSubmitting {
			staleSubmitting := attempt.UpdatedAt > 0 && time.Now().UTC().Unix()-attempt.UpdatedAt >= int64(workerOutboxLease.Seconds())
			if staleSubmitting || retriesExhausted {
				return escalateCancelToOutcomeUnknown(ctx, "video job submit remained in submitting state without provider_task_id past lease or cancel retry limit")
			}
			if failErr := outboxSvc.MarkOutboxFailed(ctx, evt.ID, evt.LeaseVersion, "video job submit RPC is in flight; retrying cancellation after submit settles", 0); failErr != nil {
				return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
			}
			return false, nil
		}
		if attemptLoaded && attempt.SubmitState == AttemptSubmitPending {
			if cancelErr := cancelAndReleaseVideoOperation(ctx, db, op, req.AttemptID, req.Reason, true); cancelErr != nil && !errors.Is(cancelErr, ErrNotFound) {
				if errors.Is(cancelErr, ErrConflict) {
					return escalateCancelToOutcomeUnknown(ctx, "video job submit state changed concurrently before unsubmitted cancel could commit")
				}
				if failErr := outboxSvc.MarkOutboxFailed(ctx, evt.ID, evt.LeaseVersion, cancelErr.Error(), 0); failErr != nil {
					return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
				}
				return false, fmt.Errorf("cancel unsubmitted video operation %d: %w", op.ID, cancelErr)
			}
			InvalidateJobStatusCache(ctx, op.OrganizationID, op.ProjectID, op.PublicID)
			if completeErr := outboxSvc.MarkOutboxCompleted(ctx, evt.ID, evt.LeaseVersion); completeErr != nil {
				return false, fmt.Errorf("complete outbox event %d: %w", evt.ID, completeErr)
			}
			return true, nil
		}
		return escalateCancelToOutcomeUnknown(ctx, "cannot cancel video job without provider_task_id in non-pending submit state")
	}

	canceller := getDefaultVideoJobCanceller()
	if canceller == nil {
		if retriesExhausted {
			return escalateCancelToOutcomeUnknown(ctx, "video job canceller is not configured and cancel retries exhausted")
		}
		if failErr := outboxSvc.MarkOutboxFailed(ctx, evt.ID, evt.LeaseVersion, "video job canceller is not configured", 0); failErr != nil {
			return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
		}
		return false, nil
	}

	rpcCtx, rpcCancel := context.WithTimeout(ctx, workerExecutorRPCTimeout)
	res, cancelErr := canceller(rpcCtx, req)
	rpcCancel()

	settleCtx, settleCancel := newPostRPCSettleContext(ctx)
	defer settleCancel()

	if cancelErr != nil {
		if retriesExhausted {
			return escalateCancelToOutcomeUnknown(settleCtx, fmt.Sprintf("video job cancel retries exhausted: %v", cancelErr))
		}
		if failErr := outboxSvc.MarkOutboxFailed(settleCtx, evt.ID, evt.LeaseVersion, cancelErr.Error(), 0); failErr != nil {
			return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
		}
		return false, nil
	}
	if res == nil {
		if retriesExhausted {
			return escalateCancelToOutcomeUnknown(settleCtx, "video job canceller returned nil result and cancel retries exhausted")
		}
		if failErr := outboxSvc.MarkOutboxFailed(settleCtx, evt.ID, evt.LeaseVersion, "video job canceller returned nil result", 0); failErr != nil {
			return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
		}
		return false, nil
	}

	if res.AlreadySucceeded {
		jobSvc := NewJobService(db, nil)
		_, settleErr := jobSvc.SettleVideoOperation(settleCtx, SettleVideoInput{
			OrganizationID:        op.OrganizationID,
			OperationID:           op.ID,
			AttemptID:             req.AttemptID,
			HTTPStatus:            res.HTTPStatus,
			LatencyMs:             res.LatencyMs,
			ActualDurationSeconds: res.ActualDurationSeconds,
			OutputURLs:            res.OutputURLs,
			Body:                  jobSvc.loadOriginalJobRequestBody(settleCtx, db, op.ID),
		})
		if settleErr != nil {
			shouldEscalate := !errors.Is(settleErr, ErrConflict)
			if errors.Is(settleErr, ErrConflict) {
				var curOp Operation
				loadErr := db.WithContext(settleCtx).Select("id", "execution_state").Where("id = ?", op.ID).First(&curOp).Error
				if (loadErr != nil && !errors.Is(loadErr, gorm.ErrRecordNotFound)) || (loadErr == nil && curOp.ExecutionState == ExecStateOutcomeUnknown) {
					shouldEscalate = true
				}
			}
			if shouldEscalate {
				capturedUsage := map[string]any{
					"actual_duration_seconds": res.ActualDurationSeconds,
					"output_urls":             res.OutputURLs,
					"output_asset_ids":        loadExistingOutputAssetPublicIDs(settleCtx, db, op.ID),
				}
				if finErr := finalizePostRPCSettlementFailure(
					settleCtx,
					db,
					op,
					req.AttemptID,
					"",
					res.HTTPStatus,
					max(res.LatencyMs, int64(0)),
					"video_cancel",
					capturedUsage,
					settleErr,
				); finErr != nil && !errors.Is(finErr, ErrConflict) && !errors.Is(finErr, ErrNotFound) {
					combinedErr := fmt.Sprintf("%s; finalize: %s", settleErr.Error(), finErr.Error())
					if failErr := outboxSvc.MarkOutboxFailed(settleCtx, evt.ID, evt.LeaseVersion, combinedErr, 0); failErr != nil {
						return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
					}
					return false, fmt.Errorf("settle late-completed video operation %d: %w", op.ID, settleErr)
				}
				InvalidateJobStatusCache(settleCtx, op.OrganizationID, op.ProjectID, op.PublicID)
				if completeErr := outboxSvc.MarkOutboxCompleted(settleCtx, evt.ID, evt.LeaseVersion); completeErr != nil {
					return false, fmt.Errorf("complete outbox event %d: %w", evt.ID, completeErr)
				}
				return true, nil
			}
		}
		InvalidateJobStatusCache(settleCtx, op.OrganizationID, op.ProjectID, op.PublicID)
		if completeErr := outboxSvc.MarkOutboxCompleted(settleCtx, evt.ID, evt.LeaseVersion); completeErr != nil {
			return false, fmt.Errorf("complete outbox event %d: %w", evt.ID, completeErr)
		}
		return true, nil
	}

	if res.ConfirmedCancelled {
		if releaseErr := cancelAndReleaseVideoOperation(settleCtx, db, op, req.AttemptID, req.Reason, false); releaseErr != nil && !errors.Is(releaseErr, ErrConflict) && !errors.Is(releaseErr, ErrNotFound) {
			if failErr := outboxSvc.MarkOutboxFailed(settleCtx, evt.ID, evt.LeaseVersion, releaseErr.Error(), 0); failErr != nil {
				return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
			}
			return false, fmt.Errorf("release cancelled video operation %d: %w", op.ID, releaseErr)
		}
		InvalidateJobStatusCache(settleCtx, op.OrganizationID, op.ProjectID, op.PublicID)
		if completeErr := outboxSvc.MarkOutboxCompleted(settleCtx, evt.ID, evt.LeaseVersion); completeErr != nil {
			return false, fmt.Errorf("complete outbox event %d: %w", evt.ID, completeErr)
		}
		return true, nil
	}

	// Cancellation was not yet confirmed by the provider; escalate once retries are exhausted, otherwise retry with backoff.
	if retriesExhausted {
		return escalateCancelToOutcomeUnknown(settleCtx, "provider did not confirm cancellation before retry limit")
	}
	if failErr := outboxSvc.MarkOutboxFailed(settleCtx, evt.ID, evt.LeaseVersion, "provider has not confirmed cancellation yet", 0); failErr != nil {
		return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
	}
	return false, nil
}

func extractOutputAssetStorageKeys(assets []GeneratedOutputAsset) []string {
	if len(assets) == 0 {
		return nil
	}
	keys := make([]string, 0, len(assets))
	for _, a := range assets {
		if key := strings.TrimSpace(a.StorageKey); key != "" {
			keys = append(keys, key)
		}
	}
	return keys
}

func loadExistingOutputAssetPublicIDs(ctx context.Context, db *gorm.DB, opID int64) []string {
	if db == nil || opID <= 0 {
		return nil
	}
	var links []OperationAsset
	if err := db.WithContext(ctx).
		Where("operation_id = ? AND role = ?", opID, OperationAssetRoleOutput).
		Order("position ASC, id ASC").
		Find(&links).Error; err != nil || len(links) == 0 {
		return nil
	}
	assetIDs := make([]int64, 0, len(links))
	for _, l := range links {
		assetIDs = append(assetIDs, l.AssetID)
	}
	assetIDs = dedupeSortedInt64s(assetIDs)
	pubIDs := make([]string, 0, len(assetIDs))
	for chunk := range slices.Chunk(assetIDs, maxSQLInChunkSize) {
		var assets []Asset
		if err := db.WithContext(ctx).Select("id", "public_id").Where("id IN ?", chunk).Find(&assets).Error; err != nil {
			return nil
		}
		for _, a := range assets {
			if id := strings.TrimSpace(a.PublicID); id != "" {
				pubIDs = append(pubIDs, id)
			}
		}
	}
	return pubIDs
}

func finalizePostRPCWithRetry(
	ctx context.Context,
	settleCtx context.Context,
	db *gorm.DB,
	outboxSvc *OutboxService,
	jobSvc *JobService,
	evt OutboxEvent,
	op Operation,
	attemptID int64,
	providerReqID string,
	httpStatus int,
	latencyMs int64,
	kind string,
	capturedUsage map[string]any,
	settleErr error,
) error {
	finErr := finalizePostRPCSettlementFailure(
		settleCtx,
		db,
		op,
		attemptID,
		providerReqID,
		httpStatus,
		max(latencyMs, int64(0)),
		kind,
		capturedUsage,
		settleErr,
	)
	if finErr == nil || errors.Is(finErr, ErrConflict) || errors.Is(finErr, ErrNotFound) {
		return nil
	}

	finRetryCtx, finRetryCancel := newPostRPCSettleContext(ctx)
	finErr = finalizePostRPCSettlementFailure(
		finRetryCtx,
		db,
		op,
		attemptID,
		providerReqID,
		httpStatus,
		max(latencyMs, int64(0)),
		kind,
		capturedUsage,
		settleErr,
	)
	finRetryCancel()
	if finErr == nil || errors.Is(finErr, ErrConflict) || errors.Is(finErr, ErrNotFound) {
		return nil
	}

	combinedErr := fmt.Sprintf("%s; finalize: %s", settleErr.Error(), finErr.Error())
	truncatedErr := truncateText(combinedErr, workerErrorMessageMaxBytes)
	errPersistCtx, errPersistCancel := newPostRPCSettleContext(ctx)
	defer errPersistCancel()

	// Durably persist combinedErr before scheduling a retry: Attempt #2
	// hits claimRes.RowsAffected==0 and MarkOutboxCompleted clears last_error.
	if markErr := jobSvc.MarkJobOutcomeUnknown(errPersistCtx, op.OrganizationID, op.ID, attemptID, truncatedErr); markErr != nil && !errors.Is(markErr, ErrConflict) && !errors.Is(markErr, ErrNotFound) {
		common.SysError(common.LogText("maas %s finalize retry failed to persist outcome_unknown error for operation %d: %v", kind, op.ID, markErr))
	} else if markErr == nil && attemptID > 0 {
		// MarkJobOutcomeUnknown returns early when op is already outcome_unknown;
		// explicitly record combinedErr on non-terminal attempts only so diagnostics
		// are retained without clobbering concurrent terminal reconciliations.
		if updErr := db.WithContext(errPersistCtx).Model(&OperationAttempt{}).
			Where("id = ? AND operation_id = ? AND submit_state IN ?", attemptID, op.ID, []string{AttemptSubmitPending, AttemptSubmitSubmitting, AttemptSubmitUnknown}).
			Updates(map[string]any{
				"submit_state":  AttemptSubmitUnknown,
				"error_message": truncatedErr,
				"updated_at":    time.Now().UTC().Unix(),
			}).Error; updErr != nil {
			common.SysError(common.LogText("maas %s finalize retry failed to update attempt error for operation %d: %v", kind, op.ID, updErr))
		}
	}
	common.SysError(common.LogText("maas %s finalize retry exhausted for operation %d: %s", kind, op.ID, truncatedErr))
	if failErr := outboxSvc.MarkOutboxFailed(errPersistCtx, evt.ID, evt.LeaseVersion, combinedErr, 0); failErr != nil {
		return fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
	}
	return fmt.Errorf("settle %s operation %d: %w", kind, op.ID, settleErr)
}

func finalizePostRPCSettlementFailure(
	ctx context.Context,
	db *gorm.DB,
	op Operation,
	attemptID int64,
	providerReqID string,
	httpStatus int,
	latencyMs int64,
	kind string,
	capturedUsage map[string]any,
	settleErr error,
) error {
	deliveryState := strings.TrimSpace(op.DeliveryState)
	if deliveryState == "" {
		deliveryState = DeliveryStatePending
	}
	payloadMap := map[string]any{
		"operation_id":    op.ID,
		"public_id":       op.PublicID,
		"organization_id": op.OrganizationID,
		"project_id":      op.ProjectID,
		"execution_state": ExecStateOutcomeUnknown,
		"delivery_state":  deliveryState,
		"funding_state":   FundingStateReconciliationRequired,
		"error_code":      "settlement_failed",
		"error_message":   truncateText(settleErr.Error(), 512),
	}
	if len(capturedUsage) > 0 {
		payloadMap["captured_usage"] = capturedUsage
	}
	payloadBytes, _ := common.Marshal(payloadMap)
	if len(payloadBytes) > maxOperationTextBytes && len(capturedUsage) > 0 {
		trimmedUsage := make(map[string]any, len(capturedUsage))
		for k, v := range capturedUsage {
			if k == "output_urls" {
				continue
			}
			trimmedUsage[k] = v
		}
		trimmedUsage["output_urls_truncated"] = true
		payloadMap["captured_usage"] = trimmedUsage
		payloadBytes, _ = common.Marshal(payloadMap)
	}

	_, _, finErr := NewOperationService(db).finalizeOperationAndEnqueueOutboxWithHook(ctx, FinalizeOperationInput{
		OperationID:     op.ID,
		ExecutionState:  ExecStateOutcomeUnknown,
		DeliveryState:   deliveryState,
		FundingState:    FundingStateReconciliationRequired,
		LatencyMs:       max(latencyMs, int64(0)),
		ErrorCode:       "settlement_failed",
		OutboxEventType: OutboxEventTypeReconciliationRequired,
		OutboxPayload:   string(payloadBytes),
	}, func(tx *gorm.DB, finalizedOp *Operation) error {
		if attemptID <= 0 {
			return nil
		}
		updates := map[string]any{
			"submit_state":  AttemptSubmitUnknown,
			"error_message": truncateText(fmt.Sprintf("post-RPC %s settlement failed: %v", kind, settleErr), workerErrorMessageMaxBytes),
			"updated_at":    time.Now().UTC().Unix(),
		}
		if reqID := strings.TrimSpace(providerReqID); reqID != "" {
			updates["provider_request_id"] = reqID
		}
		if httpStatus > 0 {
			updates["http_status"] = httpStatus
		}
		if err := tx.Model(&OperationAttempt{}).
			Where("id = ? AND operation_id = ?", attemptID, finalizedOp.ID).
			Updates(updates).Error; err != nil {
			return fmt.Errorf("%w: update attempt %d after settlement failure: %v", ErrMaaSUnavailable, attemptID, err)
		}
		return nil
	})
	if finErr != nil {
		return finErr
	}
	common.SysError(common.LogText("maas %s post-RPC settlement failed for operation %d; preserved output assets and escalated to reconciliation_required: %v", kind, op.ID, settleErr))
	return nil
}

func cancelAndReleaseVideoOperation(ctx context.Context, db *gorm.DB, op Operation, attemptID int64, reason string, requirePending bool) error {
	releaseReason := strings.TrimSpace(reason)
	if releaseReason == "" {
		releaseReason = "video_job_cancelled"
	}

	ledgerSvc := NewLedgerService(db, nil)
	now := time.Now().UTC().Unix()
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Global lock order: BillingAccount -> FundReservation -> BudgetPeriod -> Operation -> OperationAttempt.
		// Check attempt state right after locking Operation (and rollback release if conflict).
		if _, err := ledgerSvc.releaseReservationOrExpiredTx(tx, ReleaseReservationInput{
			BusinessKey:    fmt.Sprintf("release:op:%d", op.ID),
			OrganizationID: op.OrganizationID,
			OperationID:    op.ID,
			Reason:         releaseReason,
		}); err != nil && !errors.Is(err, ErrNotFound) {
			if errors.Is(err, ErrBillingIntentMismatch) {
				var curOp Operation
				if opErr := lockForUpdate(tx).Where("id = ? AND organization_id = ?", op.ID, op.OrganizationID).First(&curOp).Error; opErr == nil && curOp.ExecutionState == ExecStateCancelled {
					return nil
				}
			}
			return err
		}

		var lockedOp Operation
		if err := lockForUpdate(tx).Where("id = ? AND organization_id = ?", op.ID, op.OrganizationID).First(&lockedOp).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return fmt.Errorf("%w: lock operation %d for cancel release: %v", ErrMaaSUnavailable, op.ID, err)
		}
		if slices.Contains(validTerminalExecStates, lockedOp.ExecutionState) {
			if lockedOp.ExecutionState == ExecStateCancelled {
				return nil
			}
			return fmt.Errorf("%w: operation %d is already in terminal state %s", ErrConflict, lockedOp.ID, lockedOp.ExecutionState)
		}

		var (
			lockedAttempt OperationAttempt
			attemptFound  bool
		)
		if attemptID > 0 {
			attErr := lockForUpdate(tx).Where("id = ? AND operation_id = ?", attemptID, lockedOp.ID).First(&lockedAttempt).Error
			if attErr != nil && !errors.Is(attErr, gorm.ErrRecordNotFound) {
				return fmt.Errorf("%w: lock attempt %d for cancel release: %v", ErrMaaSUnavailable, attemptID, attErr)
			}
			attemptFound = attErr == nil
		}
		if requirePending {
			if !attemptFound || lockedAttempt.SubmitState != AttemptSubmitPending || strings.TrimSpace(lockedAttempt.ProviderTaskID) != "" {
				return fmt.Errorf("%w: operation %d attempt %d is no longer pending without provider_task_id", ErrConflict, lockedOp.ID, attemptID)
			}
		}

		opRes := tx.Model(&Operation{}).
			Where("id = ? AND version = ?", lockedOp.ID, lockedOp.Version).
			Updates(map[string]any{
				"execution_state": ExecStateCancelled,
				"funding_state":   FundingStateReleased,
				"error_code":      "cancelled",
				"version":         lockedOp.Version + 1,
				"updated_at":      now,
			})
		if opRes.Error != nil {
			return fmt.Errorf("%w: mark operation %d cancelled: %v", ErrMaaSUnavailable, lockedOp.ID, opRes.Error)
		}
		if opRes.RowsAffected == 0 {
			return ErrVersionConflict
		}

		if attemptFound {
			attUpdates := map[string]any{
				"next_run_at":   int64(0),
				"lease_version": lockedAttempt.LeaseVersion + 1,
				"updated_at":    now,
			}
			if lockedAttempt.SubmitState != AttemptSubmitSucceeded && lockedAttempt.SubmitState != AttemptSubmitFailed {
				attUpdates["submit_state"] = AttemptSubmitFailed
				attUpdates["error_message"] = releaseReason
			}
			if err := tx.Model(&OperationAttempt{}).
				Where("id = ? AND lease_version = ?", lockedAttempt.ID, lockedAttempt.LeaseVersion).
				Updates(attUpdates).Error; err != nil {
				return fmt.Errorf("%w: update attempt %d for cancel release: %v", ErrMaaSUnavailable, lockedAttempt.ID, err)
			}
		}
		return nil
	})
}

type claimedVideoPollItem struct {
	op      Operation
	attempt OperationAttempt
}

// RunVideoPollTick claims due queued/running/cancel_requested video attempts whose
// next_run_at <= now with a lease, polls the upstream provider via the registered
// VideoJobPoller, advances state cleanly, and invalidates JobStatusCache on every state change.
func RunVideoPollTick(ctx context.Context, db *gorm.DB, limit int) (int, error) {
	if db == nil {
		return 0, ErrMaaSUnavailable
	}
	poller := getDefaultVideoJobPoller()
	if poller == nil {
		return 0, nil
	}
	concurrency := workerRPCConcurrency(db)
	maxBatch := 2 * concurrency
	if limit <= 0 || limit > maxBatch {
		limit = maxBatch
	}

	now := time.Now().UTC().Unix()
	var claimed []claimedVideoPollItem

	if err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var candidates []OperationAttempt
		if err := tx.Where("submit_state = ? AND provider_task_id <> '' AND next_run_at > 0 AND next_run_at <= ?", AttemptSubmitSubmitted, now).
			Order("next_run_at ASC, id ASC").
			Limit(limit).
			Find(&candidates).Error; err != nil {
			return fmt.Errorf("%w: query due video attempts: %v", ErrMaaSUnavailable, err)
		}
		for _, cand := range candidates {
			var op Operation
			if err := tx.Where("id = ?", cand.OperationID).First(&op).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					continue
				}
				return fmt.Errorf("%w: load operation %d for video poll: %v", ErrMaaSUnavailable, cand.OperationID, err)
			}
			if op.OperationType != OperationVideoGenerate {
				continue
			}
			if op.ExecutionState != ExecStateQueued &&
				op.ExecutionState != ExecStateRunning &&
				op.ExecutionState != ExecStateCancelRequested {
				// Operation already reached terminal state; stop scheduling this attempt.
				if err := tx.Model(&OperationAttempt{}).
					Where("id = ? AND lease_version = ?", cand.ID, cand.LeaseVersion).
					Updates(map[string]any{
						"next_run_at":   int64(0),
						"lease_version": cand.LeaseVersion + 1,
						"updated_at":    now,
					}).Error; err != nil {
					return fmt.Errorf("%w: clear due video attempt %d: %v", ErrMaaSUnavailable, cand.ID, err)
				}
				continue
			}

			nextLeaseVersion := cand.LeaseVersion + 1
			leaseUntil := now + int64(videoPollLease.Seconds())
			res := tx.Model(&OperationAttempt{}).
				Where("id = ? AND lease_version = ? AND next_run_at <= ?", cand.ID, cand.LeaseVersion, now).
				Updates(map[string]any{
					"lease_version": nextLeaseVersion,
					"next_run_at":   leaseUntil,
					"updated_at":    now,
				})
			if res.Error != nil {
				return fmt.Errorf("%w: claim video attempt %d: %v", ErrMaaSUnavailable, cand.ID, res.Error)
			}
			if res.RowsAffected == 1 {
				cand.LeaseVersion = nextLeaseVersion
				cand.NextRunAt = leaseUntil
				claimed = append(claimed, claimedVideoPollItem{op: op, attempt: cand})
			}
		}
		return nil
	}); err != nil {
		return 0, err
	}

	admissionSvc := NewAdmissionService(db, nil)
	jobSvc := NewJobService(db, nil)

	processed, errs := runWorkerBatch(claimed, concurrency, "video_poll", func(item claimedVideoPollItem) (bool, error) {
		return processClaimedVideoPollItem(ctx, db, admissionSvc, jobSvc, poller, item)
	})

	return processed, errors.Join(errs...)
}

func processClaimedVideoPollItem(
	ctx context.Context,
	db *gorm.DB,
	admissionSvc *AdmissionService,
	jobSvc *JobService,
	poller VideoJobPoller,
	item claimedVideoPollItem,
) (bool, error) {
	pollNow := time.Now().UTC().Unix()
	if item.op.CreatedAt > 0 && pollNow-item.op.CreatedAt > int64(maxVideoPollAge.Seconds()) {
		if markErr := jobSvc.MarkJobOutcomeUnknown(ctx, item.op.OrganizationID, item.op.ID, item.attempt.ID, fmt.Sprintf("video job exceeded max poll age (%s)", maxVideoPollAge)); markErr != nil && !errors.Is(markErr, ErrConflict) && !errors.Is(markErr, ErrNotFound) {
			_ = rescheduleVideoAttemptPoll(ctx, db, item.attempt.ID, item.attempt.LeaseVersion, pollNow+videoPollBackoffSeconds, pollNow)
			return false, fmt.Errorf("escalate aged video operation %d to outcome_unknown: %w", item.op.ID, markErr)
		}
		_ = rescheduleVideoAttemptPoll(ctx, db, item.attempt.ID, item.attempt.LeaseVersion, 0, pollNow)
		InvalidateJobStatusCache(ctx, item.op.OrganizationID, item.op.ProjectID, item.op.PublicID)
		return true, nil
	}

	rpcCtx, rpcCancel := context.WithTimeout(ctx, workerExecutorRPCTimeout)
	res, pollErr := poller(rpcCtx, VideoJobPollRequest{
		OperationID:    item.op.ID,
		AttemptID:      item.attempt.ID,
		OrganizationID: item.op.OrganizationID,
		ProjectID:      item.op.ProjectID,
		BindingID:      item.attempt.BindingID,
		ChannelID:      item.attempt.ChannelID,
		ProviderTaskID: item.attempt.ProviderTaskID,
	})
	rpcCancel()

	settleCtx, settleCancel := newPostRPCSettleContext(ctx)
	defer func() { settleCancel() }()
	refreshSettleCtx := func() {
		if settleCtx.Err() != nil {
			settleCancel()
			settleCtx, settleCancel = newPostRPCSettleContext(ctx)
		}
	}

	pollNow = time.Now().UTC().Unix()
	if pollErr != nil || res == nil {
		if pollErr != nil && (errors.Is(pollErr, ErrInvalidInput) || errors.Is(pollErr, ErrNotFound)) {
			if markErr := jobSvc.MarkJobOutcomeUnknown(settleCtx, item.op.OrganizationID, item.op.ID, item.attempt.ID, truncateText(fmt.Sprintf("permanent video poll error: %v", pollErr), workerErrorMessageMaxBytes)); markErr != nil && !errors.Is(markErr, ErrConflict) && !errors.Is(markErr, ErrNotFound) {
				_ = rescheduleVideoAttemptPoll(settleCtx, db, item.attempt.ID, item.attempt.LeaseVersion, pollNow+videoPollBackoffSeconds, pollNow)
				return false, fmt.Errorf("escalate permanent poll error for video operation %d: %w", item.op.ID, markErr)
			}
			_ = rescheduleVideoAttemptPoll(settleCtx, db, item.attempt.ID, item.attempt.LeaseVersion, 0, pollNow)
			InvalidateJobStatusCache(settleCtx, item.op.OrganizationID, item.op.ProjectID, item.op.PublicID)
			return true, nil
		}
		if pollErr == nil {
			pollErr = fmt.Errorf("%w: video job poller returned nil result", ErrMaaSUnavailable)
		}
		_ = rescheduleVideoAttemptPoll(settleCtx, db, item.attempt.ID, item.attempt.LeaseVersion, pollNow+videoPollBackoffSeconds, pollNow)
		return false, fmt.Errorf("poll video operation %d attempt %d: %w", item.op.ID, item.attempt.ID, pollErr)
	}

	status := normalizeVideoProviderStatus(res.Status)
	switch status {
	case ExecStateSucceeded:
		settleIn := SettleVideoInput{
			OrganizationID:        item.op.OrganizationID,
			OperationID:           item.op.ID,
			AttemptID:             item.attempt.ID,
			HTTPStatus:            res.HTTPStatus,
			LatencyMs:             res.LatencyMs,
			ActualDurationSeconds: res.ActualDurationSeconds,
			OutputURLs:            res.OutputURLs,
			Body:                  jobSvc.loadOriginalJobRequestBody(settleCtx, db, item.op.ID),
		}
		_, settleErr := jobSvc.SettleVideoOperation(settleCtx, settleIn)
		shouldEscalate, alreadyOutcomeUnknown := classifyPostRPCSettleError(settleCtx, db, item.op.ID, settleErr)
		if shouldEscalate && !alreadyOutcomeUnknown {
			if workerPostRPCSettleRetryDelay > 0 {
				time.Sleep(workerPostRPCSettleRetryDelay)
			}
			retryCtx, retryCancel := newPostRPCSettleContext(ctx)
			_, retryErr := jobSvc.SettleVideoOperation(retryCtx, settleIn)
			shouldEscalate, _ = classifyPostRPCSettleError(retryCtx, db, item.op.ID, retryErr)
			retryCancel()
			if shouldEscalate {
				settleErr = retryErr
			} else {
				settleErr = nil
			}
		}
		refreshSettleCtx()
		if shouldEscalate {
			capturedUsage := map[string]any{
				"actual_duration_seconds": res.ActualDurationSeconds,
				"output_urls":             res.OutputURLs,
				"output_asset_ids":        loadExistingOutputAssetPublicIDs(settleCtx, db, item.op.ID),
			}
			if finErr := finalizePostRPCSettlementFailure(
				settleCtx,
				db,
				item.op,
				item.attempt.ID,
				"",
				res.HTTPStatus,
				max(res.LatencyMs, int64(0)),
				"video_poll",
				capturedUsage,
				settleErr,
			); finErr != nil && !errors.Is(finErr, ErrConflict) && !errors.Is(finErr, ErrNotFound) {
				refreshSettleCtx()
				_ = rescheduleVideoAttemptPoll(settleCtx, db, item.attempt.ID, item.attempt.LeaseVersion, pollNow+videoPollBackoffSeconds, pollNow)
				return false, fmt.Errorf("finalize failed video poll settlement %d: %w", item.op.ID, finErr)
			}
		}
		refreshSettleCtx()
		_ = rescheduleVideoAttemptPoll(settleCtx, db, item.attempt.ID, item.attempt.LeaseVersion, 0, pollNow)
		InvalidateJobStatusCache(settleCtx, item.op.OrganizationID, item.op.ProjectID, item.op.PublicID)
		return true, nil

	case ExecStateFailed:
		errCode := strings.TrimSpace(res.ErrorCode)
		if errCode == "" {
			errCode = "upstream_failed"
		}
		errMsg := strings.TrimSpace(res.ErrorMessage)
		if errMsg == "" {
			errMsg = "upstream video generation failed"
		}
		if failErr := admissionSvc.FailAndReleaseLanguageOperation(settleCtx, FailLanguageInput{
			OrganizationID: item.op.OrganizationID,
			OperationID:    item.op.ID,
			AttemptID:      item.attempt.ID,
			SubmitState:    AttemptSubmitFailed,
			ProviderTaskID: item.attempt.ProviderTaskID,
			HTTPStatus:     res.HTTPStatus,
			LatencyMs:      res.LatencyMs,
			ErrorCode:      errCode,
			ErrorMessage:   truncateText(errMsg, workerErrorMessageMaxBytes),
			ReleaseReason:  "video_job_provider_failed",
		}); failErr != nil && !errors.Is(failErr, ErrConflict) && !errors.Is(failErr, ErrNotFound) {
			_ = rescheduleVideoAttemptPoll(settleCtx, db, item.attempt.ID, item.attempt.LeaseVersion, pollNow+videoPollBackoffSeconds, pollNow)
			return false, fmt.Errorf("fail polled video operation %d: %w", item.op.ID, failErr)
		}
		_ = rescheduleVideoAttemptPoll(settleCtx, db, item.attempt.ID, item.attempt.LeaseVersion, 0, pollNow)
		InvalidateJobStatusCache(settleCtx, item.op.OrganizationID, item.op.ProjectID, item.op.PublicID)
		return true, nil

	case ExecStateCancelled:
		if cancelErr := cancelAndReleaseVideoOperation(settleCtx, db, item.op, item.attempt.ID, res.ErrorMessage, false); cancelErr != nil && !errors.Is(cancelErr, ErrConflict) && !errors.Is(cancelErr, ErrNotFound) {
			_ = rescheduleVideoAttemptPoll(settleCtx, db, item.attempt.ID, item.attempt.LeaseVersion, pollNow+videoPollBackoffSeconds, pollNow)
			return false, fmt.Errorf("cancel polled video operation %d: %w", item.op.ID, cancelErr)
		}
		InvalidateJobStatusCache(settleCtx, item.op.OrganizationID, item.op.ProjectID, item.op.PublicID)
		return true, nil

	case ExecStateQueued, ExecStateRunning:
		stateChanged, advErr := advanceInFlightVideoOperation(settleCtx, db, item.op.ID, item.op.OrganizationID, item.attempt.ID, item.attempt.LeaseVersion, status, pollNow+videoPollRescheduleSeconds, pollNow)
		if advErr != nil && !errors.Is(advErr, ErrConflict) {
			return false, fmt.Errorf("advance polled video operation %d: %w", item.op.ID, advErr)
		}
		if stateChanged {
			InvalidateJobStatusCache(settleCtx, item.op.OrganizationID, item.op.ProjectID, item.op.PublicID)
		}
		return true, nil

	default:
		_ = rescheduleVideoAttemptPoll(settleCtx, db, item.attempt.ID, item.attempt.LeaseVersion, pollNow+videoPollBackoffSeconds, pollNow)
		return true, nil
	}
}

func rescheduleVideoAttemptPoll(ctx context.Context, db *gorm.DB, attemptID, expectedLeaseVersion, nextRunAt, now int64) error {
	return db.WithContext(ctx).Model(&OperationAttempt{}).
		Where("id = ? AND lease_version = ?", attemptID, expectedLeaseVersion).
		Updates(map[string]any{
			"next_run_at":   nextRunAt,
			"lease_version": expectedLeaseVersion + 1,
			"updated_at":    now,
		}).Error
}

func advanceInFlightVideoOperation(ctx context.Context, db *gorm.DB, opID, orgID, attemptID, expectedLeaseVersion int64, nextExecState string, nextRunAt, now int64) (bool, error) {
	stateChanged := false
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var lockedOp Operation
		if err := lockForUpdate(tx).Where("id = ? AND organization_id = ?", opID, orgID).First(&lockedOp).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return fmt.Errorf("%w: lock video operation %d: %v", ErrMaaSUnavailable, opID, err)
		}
		if slices.Contains(validTerminalExecStates, lockedOp.ExecutionState) {
			nextRunAt = 0
		} else if lockedOp.ExecutionState != ExecStateCancelRequested && lockedOp.ExecutionState != nextExecState {
			opRes := tx.Model(&Operation{}).
				Where("id = ? AND version = ?", lockedOp.ID, lockedOp.Version).
				Updates(map[string]any{
					"execution_state": nextExecState,
					"version":         lockedOp.Version + 1,
					"updated_at":      now,
				})
			if opRes.Error != nil {
				return fmt.Errorf("%w: update video operation state: %v", ErrMaaSUnavailable, opRes.Error)
			}
			if opRes.RowsAffected == 0 {
				return ErrVersionConflict
			}
			stateChanged = true
		}

		attRes := tx.Model(&OperationAttempt{}).
			Where("id = ? AND lease_version = ?", attemptID, expectedLeaseVersion).
			Updates(map[string]any{
				"next_run_at":   nextRunAt,
				"lease_version": expectedLeaseVersion + 1,
				"updated_at":    now,
			})
		if attRes.Error != nil {
			return fmt.Errorf("%w: reschedule video attempt %d: %v", ErrMaaSUnavailable, attemptID, attRes.Error)
		}
		return nil
	})
	return stateChanged, err
}

func handleAssetTransferOutboxEvent(ctx context.Context, db *gorm.DB, outboxSvc *OutboxService, evt OutboxEvent) (bool, error) {
	var payload assetTransferOutboxPayload
	if err := common.UnmarshalJsonStr(evt.Payload, &payload); err != nil || payload.AssetID <= 0 {
		reason := "invalid asset transfer payload: missing asset_id"
		if err != nil {
			reason = fmt.Sprintf("invalid asset transfer payload: %v", err)
		}
		if failErr := outboxSvc.MarkOutboxFailed(ctx, evt.ID, evt.LeaseVersion, reason, 0); failErr != nil {
			return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
		}
		return false, nil
	}

	var asset Asset
	if err := db.WithContext(ctx).Where("id = ?", payload.AssetID).First(&asset).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			if completeErr := outboxSvc.MarkOutboxCompleted(ctx, evt.ID, evt.LeaseVersion); completeErr != nil {
				return false, fmt.Errorf("complete outbox event %d: %w", evt.ID, completeErr)
			}
			return true, nil
		}
		if failErr := outboxSvc.MarkOutboxFailed(ctx, evt.ID, evt.LeaseVersion, fmt.Sprintf("load asset %d: %v", payload.AssetID, err), 0); failErr != nil {
			return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
		}
		return false, nil
	}

	now := time.Now().UTC().Unix()
	if asset.DeliveryState == DeliveryStateReady ||
		asset.DeliveryState == DeliveryStateDeleted ||
		asset.DeliveryState == DeliveryStateExpired ||
		asset.DeliveryState == assetDeliveryStateDeleting ||
		asset.DeliveryState == assetDeliveryStateExpiring {
		if asset.DeliveryState != DeliveryStateReady {
			// Best-effort cleanup of any storage object left by a prior aborted transfer attempt.
			key := strings.TrimSpace(asset.StorageKey)
			if key == "" {
				key = fmt.Sprintf("org_%d/prj_%d/%s", asset.OrganizationID, asset.ProjectID, asset.PublicID)
			}
			delCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			delErr := DefaultAssetStorage().Delete(delCtx, key)
			cancel()
			if delErr != nil && !errors.Is(delErr, os.ErrNotExist) {
				if failErr := outboxSvc.MarkOutboxFailed(ctx, evt.ID, evt.LeaseVersion, fmt.Sprintf("cleanup orphaned transfer object %s: %v", key, delErr), 0); failErr != nil {
					return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
				}
				return false, nil
			}
		}
		if payload.OperationID > 0 {
			var updatedOp *Operation
			if err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
				var recomputeErr error
				updatedOp, recomputeErr = recomputeOperationDeliveryStateTx(tx, payload.OperationID, now)
				return recomputeErr
			}); err != nil {
				if failErr := outboxSvc.MarkOutboxFailed(ctx, evt.ID, evt.LeaseVersion, err.Error(), 0); failErr != nil {
					return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
				}
				return false, fmt.Errorf("recompute operation %d delivery state: %w", payload.OperationID, err)
			}
			if updatedOp != nil {
				InvalidateJobStatusCache(ctx, updatedOp.OrganizationID, updatedOp.ProjectID, updatedOp.PublicID)
			}
		}
		if completeErr := outboxSvc.MarkOutboxCompleted(ctx, evt.ID, evt.LeaseVersion); completeErr != nil {
			return false, fmt.Errorf("complete outbox event %d: %w", evt.ID, completeErr)
		}
		return true, nil
	}

	originalURL := strings.TrimSpace(payload.OriginalURL)
	if originalURL == "" {
		originalURL = strings.TrimSpace(asset.OriginalURL)
	}
	if originalURL == "" || !isExternalAssetFetchEnabled() {
		if err := markAssetTransferFailed(ctx, db, asset.ID, payload.OperationID, now); err != nil {
			if failErr := outboxSvc.MarkOutboxFailed(ctx, evt.ID, evt.LeaseVersion, err.Error(), 0); failErr != nil {
				return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
			}
			return false, fmt.Errorf("mark asset %d transfer_failed: %w", asset.ID, err)
		}
		if completeErr := outboxSvc.MarkOutboxCompleted(ctx, evt.ID, evt.LeaseVersion); completeErr != nil {
			return false, fmt.Errorf("complete outbox event %d: %w", evt.ID, completeErr)
		}
		return true, nil
	}

	storage := DefaultAssetStorage()
	storageKey := strings.TrimSpace(asset.StorageKey)
	if storageKey == "" {
		storageKey = fmt.Sprintf("org_%d/prj_%d/%s", asset.OrganizationID, asset.ProjectID, asset.PublicID)
	}

	res, transferErr := TransferExternalURL(ctx, storage, storageKey, originalURL, DefaultMaxAssetBytes)
	settleCtx, settleCancel := newPostRPCSettleContext(ctx)
	defer settleCancel()

	if transferErr != nil {
		retryable := errors.Is(transferErr, ErrMaaSUnavailable)
		nonRetryable := !retryable && (errors.Is(transferErr, ErrForbidden) || errors.Is(transferErr, ErrInvalidInput))
		exhausted := evt.MaxAttempts > 0 && evt.Attempts >= evt.MaxAttempts
		if nonRetryable || exhausted {
			if markErr := markAssetTransferFailed(settleCtx, db, asset.ID, payload.OperationID, now); markErr != nil {
				if failErr := outboxSvc.MarkOutboxFailed(settleCtx, evt.ID, evt.LeaseVersion, markErr.Error(), 0); failErr != nil {
					return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
				}
				return false, fmt.Errorf("mark asset %d transfer_failed: %w", asset.ID, markErr)
			}
		}
		if nonRetryable {
			if completeErr := outboxSvc.MarkOutboxCompleted(settleCtx, evt.ID, evt.LeaseVersion); completeErr != nil {
				return false, fmt.Errorf("complete outbox event %d: %w", evt.ID, completeErr)
			}
			return true, nil
		}
		if failErr := outboxSvc.MarkOutboxFailed(settleCtx, evt.ID, evt.LeaseVersion, transferErr.Error(), 0); failErr != nil {
			return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
		}
		return false, nil
	}

	var (
		updatedOp            *Operation
		cleanupOrphanStorage bool
	)
	if err := db.WithContext(settleCtx).Transaction(func(tx *gorm.DB) error {
		var lockedAsset Asset
		if err := lockForUpdate(tx).Where("id = ?", asset.ID).First(&lockedAsset).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				cleanupOrphanStorage = true
				return nil
			}
			return fmt.Errorf("%w: lock asset %d: %v", ErrMaaSUnavailable, asset.ID, err)
		}
		if lockedAsset.DeliveryState == DeliveryStateDeleted ||
			lockedAsset.DeliveryState == DeliveryStateExpired ||
			lockedAsset.DeliveryState == assetDeliveryStateDeleting ||
			lockedAsset.DeliveryState == assetDeliveryStateExpiring ||
			lockedAsset.DeletedAt > 0 {
			cleanupOrphanStorage = true
			return nil
		}
		updateRes := tx.Model(&Asset{}).
			Where("id = ? AND version = ?", lockedAsset.ID, lockedAsset.Version).
			Updates(map[string]any{
				"storage_backend":  storage.BackendName(),
				"storage_key":      storageKey,
				"size_bytes":       res.SizeBytes,
				"sha256":           res.SHA256,
				"mime_type":        res.MimeType,
				"validation_state": AssetValidationValidated,
				"delivery_state":   DeliveryStateReady,
				"version":          lockedAsset.Version + 1,
				"updated_at":       now,
			})
		if updateRes.Error != nil {
			return fmt.Errorf("%w: mark asset ready: %v", ErrMaaSUnavailable, updateRes.Error)
		}
		if updateRes.RowsAffected == 0 {
			return ErrVersionConflict
		}
		if payload.OperationID > 0 {
			var recomputeErr error
			updatedOp, recomputeErr = recomputeOperationDeliveryStateTx(tx, payload.OperationID, now)
			return recomputeErr
		}
		return nil
	}); err != nil {
		if failErr := outboxSvc.MarkOutboxFailed(settleCtx, evt.ID, evt.LeaseVersion, err.Error(), 0); failErr != nil {
			return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
		}
		return false, nil
	}
	if cleanupOrphanStorage && storage != nil && storageKey != "" {
		delCtx, cancel := context.WithTimeout(context.WithoutCancel(settleCtx), 5*time.Second)
		delErr := storage.Delete(delCtx, storageKey)
		cancel()
		if delErr != nil && !errors.Is(delErr, os.ErrNotExist) {
			if failErr := outboxSvc.MarkOutboxFailed(settleCtx, evt.ID, evt.LeaseVersion, fmt.Sprintf("cleanup orphaned transfer object %s: %v", storageKey, delErr), 0); failErr != nil {
				return false, fmt.Errorf("fail outbox event %d: %w", evt.ID, failErr)
			}
			return false, nil
		}
	}
	if updatedOp != nil {
		InvalidateJobStatusCache(settleCtx, updatedOp.OrganizationID, updatedOp.ProjectID, updatedOp.PublicID)
	}

	if completeErr := outboxSvc.MarkOutboxCompleted(settleCtx, evt.ID, evt.LeaseVersion); completeErr != nil {
		return false, fmt.Errorf("complete outbox event %d: %w", evt.ID, completeErr)
	}
	return true, nil
}

func markAssetTransferFailed(ctx context.Context, db *gorm.DB, assetID, opID, now int64) error {
	var updatedOp *Operation
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var lockedAsset Asset
		if err := lockForUpdate(tx).Where("id = ?", assetID).First(&lockedAsset).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return fmt.Errorf("%w: lock asset %d for transfer_failed: %v", ErrMaaSUnavailable, assetID, err)
		}
		if lockedAsset.DeliveryState == DeliveryStatePending || lockedAsset.DeliveryState == DeliveryStateTransferring {
			updateRes := tx.Model(&Asset{}).
				Where("id = ? AND version = ?", lockedAsset.ID, lockedAsset.Version).
				Updates(map[string]any{
					"delivery_state": DeliveryStateTransferFailed,
					"version":        lockedAsset.Version + 1,
					"updated_at":     now,
				})
			if updateRes.Error != nil {
				return fmt.Errorf("%w: mark asset transfer_failed: %v", ErrMaaSUnavailable, updateRes.Error)
			}
			if updateRes.RowsAffected == 0 {
				return ErrVersionConflict
			}
		}
		if opID > 0 {
			var recomputeErr error
			updatedOp, recomputeErr = recomputeOperationDeliveryStateTx(tx, opID, now)
			return recomputeErr
		}
		return nil
	})
	if err == nil && updatedOp != nil {
		InvalidateJobStatusCache(ctx, updatedOp.OrganizationID, updatedOp.ProjectID, updatedOp.PublicID)
	}
	return err
}

func recomputeOperationDeliveryStateTx(tx *gorm.DB, opID, now int64) (*Operation, error) {
	var op Operation
	if err := lockForUpdate(tx).Where("id = ?", opID).First(&op).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("%w: lock operation %d for delivery update: %v", ErrMaaSUnavailable, opID, err)
	}
	if op.DeliveryState != DeliveryStateTransferring && op.DeliveryState != DeliveryStatePending {
		return nil, nil
	}

	var links []OperationAsset
	if err := tx.Where("operation_id = ? AND role = ?", op.ID, OperationAssetRoleOutput).Find(&links).Error; err != nil {
		return nil, fmt.Errorf("%w: load operation output assets: %v", ErrMaaSUnavailable, err)
	}
	if len(links) == 0 {
		return nil, nil
	}

	seen := make(map[int64]struct{}, len(links))
	assetIDs := make([]int64, 0, len(links))
	for _, link := range links {
		if _, ok := seen[link.AssetID]; ok {
			continue
		}
		seen[link.AssetID] = struct{}{}
		assetIDs = append(assetIDs, link.AssetID)
	}

	hasInFlight := false
	hasFailed := false
	for start := 0; start < len(assetIDs); start += maxSQLInChunkSize {
		end := min(start+maxSQLInChunkSize, len(assetIDs))
		var assets []Asset
		if err := tx.Where("id IN ?", assetIDs[start:end]).Find(&assets).Error; err != nil {
			return nil, fmt.Errorf("%w: load output assets for operation %d: %v", ErrMaaSUnavailable, op.ID, err)
		}
		for _, a := range assets {
			switch a.DeliveryState {
			case DeliveryStatePending, DeliveryStateTransferring:
				hasInFlight = true
			case DeliveryStateTransferFailed:
				hasFailed = true
			}
		}
	}
	if hasInFlight {
		return nil, nil
	}

	nextState := DeliveryStateReady
	if hasFailed {
		nextState = DeliveryStateTransferFailed
	}
	updateRes := tx.Model(&Operation{}).
		Where("id = ? AND version = ?", op.ID, op.Version).
		Updates(map[string]any{
			"delivery_state": nextState,
			"version":        op.Version + 1,
			"updated_at":     now,
		})
	if updateRes.Error != nil {
		return nil, fmt.Errorf("%w: update operation delivery_state: %v", ErrMaaSUnavailable, updateRes.Error)
	}
	if updateRes.RowsAffected == 0 {
		return nil, ErrVersionConflict
	}
	return &op, nil
}

// RunExpiredAssetGCTick reclaims expired private media assets whose retention window has elapsed
// and retries any crash/failure-interrupted expiring/deleting assets, skipping any asset still
// referenced by a non-terminal or outcome_unknown Operation.
// Storage deletion runs strictly outside DB transactions using a detached timeout context;
// delivery_state only transitions to final expired/deleted AFTER storage.Delete succeeds (or os.ErrNotExist),
// so transient storage errors are automatically retried on the next tick with zero permanent leaks.
func RunExpiredAssetGCTick(ctx context.Context, db *gorm.DB, limit int) (int, error) {
	return runExpiredAssetGCTickWithStorage(ctx, db, DefaultAssetStorage(), limit)
}

func runExpiredAssetGCTickWithStorage(ctx context.Context, db *gorm.DB, storage AssetStorage, limit int) (int, error) {
	if db == nil {
		return 0, ErrMaaSUnavailable
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if limit <= 0 {
		limit = 100
	}

	now := time.Now().UTC().Unix()
	opAssetTable := OperationAsset{}.TableName()
	opTable := Operation{}.TableName()
	deletableTerminalExecStates := []string{
		ExecStateSucceeded,
		ExecStateFailed,
		ExecStateCancelled,
	}
	maxScanned := max(limit*5, 100)

	var (
		reclaimed int
		scanned   int
		errs      []error
		lastID    int64
	)
	for reclaimed < limit && scanned < maxScanned {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		assetTable := Asset{}.TableName()
		var expiredAssets []Asset
		if err := db.WithContext(ctx).
			Where(
				"id > ? AND (delivery_state IN ? OR (expires_at > 0 AND expires_at <= ? AND delivery_state NOT IN ? AND deleted_at = 0)) AND NOT EXISTS (SELECT 1 FROM "+opAssetTable+" oa JOIN "+opTable+" o ON o.id = oa.operation_id WHERE oa.asset_id = "+assetTable+".id AND o.execution_state NOT IN ?)",
				lastID,
				[]string{assetDeliveryStateExpiring, assetDeliveryStateDeleting},
				now,
				[]string{DeliveryStateExpired, DeliveryStateDeleted},
				deletableTerminalExecStates,
			).
			Order("id ASC").
			Limit(limit).
			Find(&expiredAssets).Error; err != nil {
			return reclaimed, fmt.Errorf("%w: list expired assets: %v", ErrMaaSUnavailable, err)
		}
		if len(expiredAssets) == 0 {
			break
		}

		for _, asset := range expiredAssets {
			lastID = asset.ID
			if reclaimed >= limit || scanned >= maxScanned {
				break
			}
			if err := ctx.Err(); err != nil {
				errs = append(errs, err)
				break
			}
			scanned++

			var (
				shouldDelete      bool
				storageKey        string
				intermediateState string
				targetFinalState  string
				claimedVersion    int64
			)
			txErr := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
				var locked Asset
				if err := lockForUpdate(tx).Where("id = ?", asset.ID).First(&locked).Error; err != nil {
					if errors.Is(err, gorm.ErrRecordNotFound) {
						return nil
					}
					return err
				}
				switch locked.DeliveryState {
				case DeliveryStateExpired, DeliveryStateDeleted:
					return nil
				case assetDeliveryStateDeleting:
					shouldDelete = true
					storageKey = strings.TrimSpace(locked.StorageKey)
					intermediateState = assetDeliveryStateDeleting
					targetFinalState = DeliveryStateDeleted
					claimedVersion = locked.Version
					return nil
				case assetDeliveryStateExpiring:
					shouldDelete = true
					storageKey = strings.TrimSpace(locked.StorageKey)
					intermediateState = assetDeliveryStateExpiring
					targetFinalState = DeliveryStateExpired
					claimedVersion = locked.Version
					return nil
				}

				if locked.DeletedAt > 0 || locked.ExpiresAt <= 0 || locked.ExpiresAt > now {
					return nil
				}
				var txActiveRefCount int64
				if err := tx.Table(opAssetTable).
					Joins("JOIN "+opTable+" ON "+opTable+".id = "+opAssetTable+".operation_id").
					Where(opAssetTable+".asset_id = ? AND "+opTable+".execution_state NOT IN ?", locked.ID, deletableTerminalExecStates).
					Count(&txActiveRefCount).Error; err != nil {
					return err
				}
				if txActiveRefCount > 0 {
					return nil
				}
				res := tx.Model(&Asset{}).
					Where("id = ? AND version = ?", locked.ID, locked.Version).
					Updates(map[string]any{
						"delivery_state": assetDeliveryStateExpiring,
						"version":        locked.Version + 1,
						"updated_at":     now,
					})
				if res.Error != nil {
					return res.Error
				}
				if res.RowsAffected > 0 {
					shouldDelete = true
					storageKey = strings.TrimSpace(locked.StorageKey)
					intermediateState = assetDeliveryStateExpiring
					targetFinalState = DeliveryStateExpired
					claimedVersion = locked.Version + 1
				}
				return nil
			})
			if txErr != nil {
				errs = append(errs, fmt.Errorf("claim expired asset %d: %w", asset.ID, txErr))
				continue
			}
			if !shouldDelete {
				continue
			}
			if storage != nil && storageKey != "" {
				delCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				delErr := storage.Delete(delCtx, storageKey)
				stagingDelErr := storage.Delete(delCtx, storageKey+".staging")
				cancel()
				if (delErr != nil && !errors.Is(delErr, os.ErrNotExist)) || (stagingDelErr != nil && !errors.Is(stagingDelErr, os.ErrNotExist)) {
					errs = append(errs, fmt.Errorf("delete expired asset %d object: %v / %v", asset.ID, delErr, stagingDelErr))
					continue
				}
			}

			finCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			finRes := db.WithContext(finCtx).Model(&Asset{}).
				Where("id = ? AND delivery_state = ? AND version = ?", asset.ID, intermediateState, claimedVersion).
				Updates(map[string]any{
					"delivery_state": targetFinalState,
					"version":        claimedVersion + 1,
					"updated_at":     now,
				})
			cancel()
			if finRes.Error != nil {
				errs = append(errs, fmt.Errorf("finalize %s asset %d: %w", targetFinalState, asset.ID, finRes.Error))
				continue
			}
			if finRes.RowsAffected > 0 {
				reclaimed++
			}
		}
		if len(expiredAssets) < limit {
			break
		}
	}

	return reclaimed, errors.Join(errs...)
}

// RunWatchdogTick reconciles all billing accounts (logging any drift) and queries stuck
// payment events older than stuckThreshold (logging each stuck event).
// Stale reservation expiry runs on its own dedicated reservation_expiry worker goroutine.
func RunWatchdogTick(ctx context.Context, db *gorm.DB, stuckThreshold time.Duration, limit int) (*WatchdogTickReport, error) {
	if db == nil {
		return nil, ErrMaaSUnavailable
	}

	ledgerSvc := NewLedgerService(db, nil)
	outboxSvc := NewOutboxService(db)

	report := &WatchdogTickReport{
		DriftedAccounts:    []ReconciliationResult{},
		StuckPaymentEvents: []PaymentEvent{},
	}

	recResults, recErr := ledgerSvc.RunReconciliationWatchdog(ctx)
	report.ReconciledAccounts = len(recResults)
	for _, res := range recResults {
		if res.Drifted {
			report.DriftedAccounts = append(report.DriftedAccounts, res)
			common.SysError(common.LogText(
				"maas reconciliation drift detected: account_id=%d org_id=%d avail_drift=%d reserved_drift=%d active_reserved_drift=%d frozen=%t",
				res.AccountID, res.OrganizationID, res.AvailableDrift, res.ReservedDrift, res.ActiveReservedDrift, res.AccountFrozen,
			))
		}
	}

	stuckEvents, stuckErr := outboxSvc.FindStuckPaymentEvents(ctx, stuckThreshold, limit)
	report.StuckPaymentEvents = stuckEvents
	for _, pe := range stuckEvents {
		common.SysError(common.LogText(
			"maas stuck payment event detected: id=%d provider=%s provider_event_id=%s org_id=%d created_at=%d",
			pe.ID, pe.Provider, pe.ProviderEventID, pe.OrganizationID, pe.CreatedAt,
		))
	}

	return report, errors.Join(recErr, stuckErr)
}

// StartBackgroundWorkers spawns 5 independent master-node goroutines running the MaaS outbox,
// video poll, reservation expiry, reconciliation/stuck-payment watchdog, and expired asset GC
// tickers until ctx is cancelled.
func StartBackgroundWorkers(ctx context.Context, db *gorm.DB, cfg BackgroundWorkerConfig) {
	_ = StartBackgroundWorkersWithWait(ctx, db, cfg)
}

// StartBackgroundWorkersWithWait spawns 5 independent panic-recovered goroutines (outbox, video_poll,
// reservation_expiry, watchdog, asset_gc) tracked by a sync.WaitGroup and returns a wait function that blocks
// until all worker goroutines have exited after ctx cancellation.
func StartBackgroundWorkersWithWait(ctx context.Context, db *gorm.DB, cfg BackgroundWorkerConfig) func() {
	if db == nil {
		common.SysError(common.LogText("maas background workers not started: database is nil"))
		return func() {}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cfg = normalizeBackgroundWorkerConfig(cfg)

	var wg sync.WaitGroup
	spawnLoop := func(name string, interval time.Duration, tick func()) {
		wg.Go(func() {
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					runWorkerTickSafely(name, tick)
				}
			}
		})
	}

	spawnLoop("outbox", cfg.OutboxInterval, func() {
		if _, err := RunOutboxTick(ctx, db, cfg.BatchLimit); err != nil && !errors.Is(err, context.Canceled) {
			common.SysError(common.LogText("maas outbox worker tick failed: %v", err))
		}
	})
	spawnLoop("video_poll", cfg.VideoPollInterval, func() {
		if _, err := RunVideoPollTick(ctx, db, cfg.BatchLimit); err != nil && !errors.Is(err, context.Canceled) {
			common.SysError(common.LogText("maas video poll worker tick failed: %v", err))
		}
	})
	spawnLoop("reservation_expiry", cfg.ReservationExpiryInterval, func() {
		if _, err := NewLedgerService(db, nil).ExpireStaleReservations(ctx, cfg.BatchLimit); err != nil && !errors.Is(err, context.Canceled) {
			common.SysError(common.LogText("maas reservation expiry worker tick failed: %v", err))
		}
	})
	spawnLoop("watchdog", cfg.WatchdogInterval, func() {
		if _, err := RunWatchdogTick(ctx, db, cfg.StuckPaymentThreshold, cfg.BatchLimit); err != nil && !errors.Is(err, context.Canceled) {
			common.SysError(common.LogText("maas watchdog worker tick failed: %v", err))
		}
	})
	spawnLoop("asset_gc", cfg.AssetGCInterval, func() {
		if _, err := RunExpiredAssetGCTick(ctx, db, cfg.BatchLimit); err != nil && !errors.Is(err, context.Canceled) {
			common.SysError(common.LogText("maas asset gc worker tick failed: %v", err))
		}
	})

	return wg.Wait
}

func runWorkerTickSafely(name string, fn func()) {
	defer func() {
		if r := recover(); r != nil {
			common.SysError(common.LogText("maas background worker %s panic: %v", name, r))
		}
	}()
	fn()
}
