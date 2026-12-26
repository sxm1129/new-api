package service

import (
	"cmp"
	"math"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
)

const (
	smartRouterShards           = 64
	smartRouterMinSamples       = 5
	smartRouterStaleWindow      = 10 * time.Minute
	smartRouterProbeTimeout     = 60 * time.Second
	smartRouterDefaultAlpha     = 0.2
	smartRouterMinLatencyFactor = 0.2
	smartRouterMaxLatencyFactor = 2.0
	smartRouterMaxBackoffShift  = 10

	smartRouteTagHalfOpenProbe = "half_open_probe"
	smartRouteTagFailOpen      = "fail_open"
	ginKeySmartRouteProbeID    = "smart_route_probe_id"
	ginKeySmartRouteProbeLease = "smart_route_probe_lease"
)

type smartRouteProbeLease struct {
	channelID int
	modelName string
	probeID   uint64
}

// RouteHealthState represents the circuit-breaker state for a (channel, model) pair.
type RouteHealthState int

const (
	RouteStateClosed RouteHealthState = iota
	RouteStateOpen
	RouteStateHalfOpen
)

type routeMetricKey struct {
	ChannelID int
	Model     string
}

type channelModelHealth struct {
	ewmaTTFTMs          float64
	ewmaTPS             float64
	ewmaSuccess         float64
	sampleCount         int64
	consecutiveFailures int
	backoffLevel        int
	state               RouteHealthState
	openUntil           time.Time
	probeInFlight       bool
	probeID             uint64
	probeStartedAt      time.Time
	lastUpdated         time.Time
}

func (h *channelModelHealth) isProbeExpired(now time.Time) bool {
	return h.probeInFlight && !h.probeStartedAt.IsZero() && now.Sub(h.probeStartedAt) >= smartRouterProbeTimeout
}

type smartRouterShard struct {
	mu      sync.RWMutex
	metrics map[routeMetricKey]*channelModelHealth
}

var (
	smartRouterStore    [smartRouterShards]smartRouterShard
	smartRouterProbeSeq atomic.Uint64

	// Overridable hooks for deterministic testing.
	smartRouterNow         = time.Now
	smartRouterRandIntN    = rand.IntN
	smartRouterRandFloat64 = rand.Float64
)

func init() {
	for i := range smartRouterShards {
		smartRouterStore[i].metrics = make(map[routeMetricKey]*channelModelHealth)
	}
}

func makeRouteMetricKey(channelID int, modelName string) routeMetricKey {
	if normalized := ratio_setting.RoutingMatchModelName(modelName); normalized != "" {
		modelName = normalized
	}
	return routeMetricKey{
		ChannelID: channelID,
		Model:     modelName,
	}
}

func getSmartRouterShard(key routeMetricKey) *smartRouterShard {
	const (
		offset64 uint64 = 14695981039346656037
		prime64  uint64 = 1099511628211
	)
	h := offset64
	h ^= uint64(key.ChannelID)
	h *= prime64
	for i := range len(key.Model) {
		h ^= uint64(key.Model[i])
		h *= prime64
	}
	return &smartRouterStore[h&(smartRouterShards-1)]
}

func normalizeEwmaAlpha(alpha float64) float64 {
	if alpha <= 0 || math.IsNaN(alpha) || math.IsInf(alpha, 0) {
		return smartRouterDefaultAlpha
	}
	if alpha > 1 {
		return 1
	}
	return alpha
}

func isPenalizableRouteError(err *types.NewAPIError) bool {
	if err == nil {
		return false
	}
	if types.IsChannelError(err) {
		return true
	}
	code := err.StatusCode
	if code < 100 || code > 599 {
		return true
	}
	switch code {
	case 429, 500, 502, 503, 504:
		return true
	default:
		return false
	}
}

func getSmartRoutingSettingSafe() *operation_setting.SmartRoutingSetting {
	if s := operation_setting.GetSmartRoutingSetting(); s != nil {
		return s
	}
	return &operation_setting.SmartRoutingSetting{
		Strategy:            operation_setting.SmartRoutingStrategyWeightedRandom,
		EwmaAlpha:           smartRouterDefaultAlpha,
		FailureThreshold:    3,
		BaseCooldownSeconds: 15,
		MaxCooldownSeconds:  300,
	}
}

// RecordRouteSuccess records a successful upstream attempt for (channelID, modelName),
// updating EWMA latency/throughput/success metrics and closing any open/half-open circuit.
func RecordRouteSuccess(channelID int, modelName string, ttftMs float64, tps float64) {
	if channelID <= 0 {
		return
	}
	setting := getSmartRoutingSettingSafe()
	alpha := normalizeEwmaAlpha(setting.EwmaAlpha)
	now := smartRouterNow()
	key := makeRouteMetricKey(channelID, modelName)
	shard := getSmartRouterShard(key)

	shard.mu.Lock()
	defer shard.mu.Unlock()

	h, ok := shard.metrics[key]
	if !ok {
		h = &channelModelHealth{}
		shard.metrics[key] = h
	} else if !h.lastUpdated.IsZero() && now.Sub(h.lastUpdated) >= smartRouterStaleWindow {
		h.sampleCount = 0
		h.ewmaTTFTMs = 0
		h.ewmaTPS = 0
		h.ewmaSuccess = 0
	}

	if h.state == RouteStateHalfOpen || h.state == RouteStateOpen {
		// Recovery from an outage starts a fresh EWMA baseline so prior outage failures
		// do not double-penalize the newly recovered channel.
		h.sampleCount = 0
		h.ewmaSuccess = 1.0
	} else if h.sampleCount == 0 {
		h.ewmaSuccess = 1.0
	} else {
		h.ewmaSuccess = alpha*1.0 + (1-alpha)*h.ewmaSuccess
	}
	if ttftMs > 0 && !math.IsNaN(ttftMs) && !math.IsInf(ttftMs, 0) {
		if h.ewmaTTFTMs <= 0 {
			h.ewmaTTFTMs = ttftMs
		} else {
			h.ewmaTTFTMs = alpha*ttftMs + (1-alpha)*h.ewmaTTFTMs
		}
	}
	if tps > 0 && !math.IsNaN(tps) && !math.IsInf(tps, 0) {
		if h.ewmaTPS <= 0 {
			h.ewmaTPS = tps
		} else {
			h.ewmaTPS = alpha*tps + (1-alpha)*h.ewmaTPS
		}
	}

	h.sampleCount++
	h.consecutiveFailures = 0
	h.backoffLevel = 0
	h.probeInFlight = false
	h.probeID = 0
	h.probeStartedAt = time.Time{}
	h.state = RouteStateClosed
	h.openUntil = time.Time{}
	h.lastUpdated = now
}

func releaseMismatchedPendingProbeForContext(c *gin.Context, channelID int, modelName string) {
	if c == nil {
		return
	}
	rawLease, exists := c.Get(ginKeySmartRouteProbeLease)
	if !exists {
		return
	}
	lease, ok := rawLease.(smartRouteProbeLease)
	if !ok || lease.probeID == 0 || lease.channelID <= 0 || lease.modelName == "" {
		return
	}
	if channelID <= 0 || makeRouteMetricKey(lease.channelID, lease.modelName) != makeRouteMetricKey(channelID, modelName) {
		ReleasePendingHalfOpenProbeForContext(c)
	}
}

// RecordRouteSuccessForContext records a successful upstream attempt for
// (channelID, modelName) and clears any half-open probe lease stored on c.
// If c held a pending probe lease for a different (channel, model) metric key,
// that pending probe lease is released first so it does not leak.
func RecordRouteSuccessForContext(c *gin.Context, channelID int, modelName string, ttftMs float64, tps float64) {
	if c != nil {
		releaseMismatchedPendingProbeForContext(c, channelID, modelName)
		clearContextHalfOpenProbe(c)
	}
	RecordRouteSuccess(channelID, modelName, ttftMs, tps)
}

func clearContextHalfOpenProbe(c *gin.Context) {
	if c == nil {
		return
	}
	c.Set(ginKeySmartRouteProbeID, uint64(0))
	c.Set(ginKeySmartRouteProbeLease, smartRouteProbeLease{})
}

func setContextSmartRouteDecision(c *gin.Context, channelID int, modelName, decision string, probeID uint64) {
	if c == nil {
		return
	}
	ReleasePendingHalfOpenProbeForContext(c)
	if decision != "" {
		c.Set(ginKeySmartRouteDecision, decision)
	}
	if decision == smartRouteTagHalfOpenProbe && probeID > 0 {
		c.Set(ginKeySmartRouteProbeID, probeID)
		c.Set(ginKeySmartRouteProbeLease, smartRouteProbeLease{
			channelID: channelID,
			modelName: modelName,
			probeID:   probeID,
		})
		return
	}
	clearContextHalfOpenProbe(c)
}

// ReleasePendingHalfOpenProbeForContext releases whatever unsettled half-open
// probe lease is currently recorded on c, preventing leaks across channel
// re-selection or middleware aborts.
func ReleasePendingHalfOpenProbeForContext(c *gin.Context) bool {
	if c == nil {
		return false
	}
	rawLease, exists := c.Get(ginKeySmartRouteProbeLease)
	if !exists {
		return false
	}
	lease, ok := rawLease.(smartRouteProbeLease)
	if !ok || lease.probeID == 0 || lease.channelID <= 0 || lease.modelName == "" {
		return false
	}
	return ReleaseHalfOpenProbeForContext(c, lease.channelID, lease.modelName)
}

// ReleaseHalfOpenProbe releases an in-flight half-open probe for (channelID, modelName)
// without penalizing EWMA metrics or extending backoff, so a subsequent request can
// immediately probe the channel again. Prefer ReleaseHalfOpenProbeForContext or
// ReleaseHalfOpenProbeWithID in request handlers so concurrent non-probe requests
// cannot clobber another request's active probe.
func ReleaseHalfOpenProbe(channelID int, modelName string) {
	releaseHalfOpenProbe(channelID, modelName, 0, false)
}

// ReleaseHalfOpenProbeWithID releases an in-flight half-open probe for (channelID, modelName)
// only when the active probe carries the matching probeID.
func ReleaseHalfOpenProbeWithID(channelID int, modelName string, probeID uint64) bool {
	if probeID == 0 {
		return false
	}
	return releaseHalfOpenProbe(channelID, modelName, probeID, true)
}

// ReleaseHalfOpenProbeForContext releases the active half-open probe for (channelID, modelName)
// only when c holds the half_open_probe route decision and matching probeID.
func ReleaseHalfOpenProbeForContext(c *gin.Context, channelID int, modelName string) bool {
	if c == nil || channelID <= 0 || modelName == "" {
		return false
	}
	if c.GetString(ginKeySmartRouteDecision) != smartRouteTagHalfOpenProbe {
		return false
	}
	rawID, exists := c.Get(ginKeySmartRouteProbeID)
	if !exists {
		return false
	}
	probeID, ok := rawID.(uint64)
	if !ok || probeID == 0 {
		return false
	}
	if rawLease, hasLease := c.Get(ginKeySmartRouteProbeLease); hasLease {
		if lease, ok := rawLease.(smartRouteProbeLease); ok && lease.probeID == probeID && lease.channelID > 0 && lease.modelName != "" {
			if makeRouteMetricKey(lease.channelID, lease.modelName) != makeRouteMetricKey(channelID, modelName) {
				return false
			}
		}
	}
	clearContextHalfOpenProbe(c)
	return ReleaseHalfOpenProbeWithID(channelID, modelName, probeID)
}

func releaseHalfOpenProbe(channelID int, modelName string, probeID uint64, requireMatch bool) bool {
	if channelID <= 0 {
		return false
	}
	now := smartRouterNow()
	key := makeRouteMetricKey(channelID, modelName)
	shard := getSmartRouterShard(key)

	shard.mu.Lock()
	defer shard.mu.Unlock()

	h, ok := shard.metrics[key]
	if !ok || h.state != RouteStateHalfOpen || !h.probeInFlight {
		return false
	}
	if requireMatch && h.probeID != probeID {
		return false
	}
	h.state = RouteStateOpen
	h.probeInFlight = false
	h.probeID = 0
	h.probeStartedAt = time.Time{}
	h.openUntil = now
	return true
}

// RecordRouteFailureForContext records a failed upstream attempt for (channelID, modelName)
// scoped to the request context c. Non-penalizable client errors only release the half-open
// probe if c itself owns the active probeID. If c held a pending probe lease for a different
// (channel, model) metric key, that pending probe lease is released before clearing context.
func RecordRouteFailureForContext(c *gin.Context, channelID int, modelName string, err *types.NewAPIError) {
	if channelID <= 0 {
		ReleasePendingHalfOpenProbeForContext(c)
		return
	}
	releaseMismatchedPendingProbeForContext(c, channelID, modelName)
	if !isPenalizableRouteError(err) {
		ReleaseHalfOpenProbeForContext(c, channelID, modelName)
		return
	}
	if c != nil {
		clearContextHalfOpenProbe(c)
	}
	RecordRouteFailure(channelID, modelName, err)
}

// RecordRouteFailure records a failed upstream attempt for (channelID, modelName).
// Client errors (e.g. 400, 404, 413, 422) do not penalize EWMA or failure counters,
// but still release any active half-open probe so the channel is never stuck half-open.
func RecordRouteFailure(channelID int, modelName string, err *types.NewAPIError) {
	if channelID <= 0 {
		return
	}
	if !isPenalizableRouteError(err) {
		ReleaseHalfOpenProbe(channelID, modelName)
		return
	}
	setting := getSmartRoutingSettingSafe()
	alpha := normalizeEwmaAlpha(setting.EwmaAlpha)
	now := smartRouterNow()
	key := makeRouteMetricKey(channelID, modelName)
	shard := getSmartRouterShard(key)

	shard.mu.Lock()
	defer shard.mu.Unlock()

	h, ok := shard.metrics[key]
	if !ok {
		h = &channelModelHealth{}
		shard.metrics[key] = h
	}

	if h.sampleCount == 0 {
		h.ewmaSuccess = 0
	} else {
		h.ewmaSuccess = (1 - alpha) * h.ewmaSuccess
	}
	h.sampleCount++
	h.consecutiveFailures++
	h.lastUpdated = now

	if !setting.CircuitBreakerEnabled {
		return
	}

	threshold := max(setting.FailureThreshold, 1)
	if h.state == RouteStateHalfOpen || h.consecutiveFailures >= threshold {
		h.state = RouteStateOpen
		h.probeInFlight = false
		h.probeID = 0
		h.probeStartedAt = time.Time{}

		baseSec := max(setting.BaseCooldownSeconds, 1)
		maxSec := max(setting.MaxCooldownSeconds, baseSec)
		shift := min(max(h.backoffLevel, 0), smartRouterMaxBackoffShift)

		cooldownSec := int64(baseSec) * (int64(1) << shift)
		if cooldownSec <= 0 || cooldownSec > int64(maxSec) {
			cooldownSec = int64(maxSec)
		}
		h.openUntil = now.Add(time.Duration(cooldownSec) * time.Second)
		h.backoffLevel++
	}
}

// IsChannelHealthyForAffinity reports whether a pinned affinity channel is healthy enough
// to remain pinned for modelName.
func IsChannelHealthyForAffinity(channelID int, modelName string) bool {
	if channelID <= 0 {
		return true
	}
	setting := getSmartRoutingSettingSafe()
	if !setting.CircuitBreakerEnabled &&
		(setting.Strategy == "" || setting.Strategy == operation_setting.SmartRoutingStrategyWeightedRandom) {
		return true
	}

	now := smartRouterNow()
	key := makeRouteMetricKey(channelID, modelName)
	shard := getSmartRouterShard(key)

	shard.mu.RLock()
	h, ok := shard.metrics[key]
	if !ok {
		shard.mu.RUnlock()
		return true
	}
	state := h.state
	openUntil := h.openUntil
	sampleCount := h.sampleCount
	lastUpdated := h.lastUpdated
	ewmaSuccess := h.ewmaSuccess
	shard.mu.RUnlock()

	if setting.CircuitBreakerEnabled && state == RouteStateOpen && now.Before(openUntil) {
		return false
	}
	if sampleCount >= smartRouterMinSamples &&
		now.Sub(lastUpdated) < smartRouterStaleWindow &&
		ewmaSuccess < setting.DegradedSuccessRate {
		return false
	}
	return true
}

type routeHealthSnapshot struct {
	ewmaTTFTMs  float64
	ewmaSuccess float64
	sampleCount int64
	lastUpdated time.Time
}

func snapshotRouteHealth(channelID int, modelName string) (routeHealthSnapshot, bool) {
	key := makeRouteMetricKey(channelID, modelName)
	shard := getSmartRouterShard(key)
	shard.mu.RLock()
	defer shard.mu.RUnlock()
	h, ok := shard.metrics[key]
	if !ok {
		return routeHealthSnapshot{}, false
	}
	return routeHealthSnapshot{
		ewmaTTFTMs:  h.ewmaTTFTMs,
		ewmaSuccess: h.ewmaSuccess,
		sampleCount: h.sampleCount,
		lastUpdated: h.lastUpdated,
	}, true
}

func tryClaimHalfOpenProbe(channelID int, modelName string, now time.Time) (uint64, bool) {
	key := makeRouteMetricKey(channelID, modelName)
	shard := getSmartRouterShard(key)
	shard.mu.Lock()
	defer shard.mu.Unlock()
	h, ok := shard.metrics[key]
	if !ok {
		return 0, false
	}
	if h.state == RouteStateOpen && !now.Before(h.openUntil) && !h.probeInFlight {
		probeID := smartRouterProbeSeq.Add(1)
		h.state = RouteStateHalfOpen
		h.probeInFlight = true
		h.probeID = probeID
		h.probeStartedAt = now
		return probeID, true
	}
	if h.state == RouteStateHalfOpen && (!h.probeInFlight || h.isProbeExpired(now)) {
		probeID := smartRouterProbeSeq.Add(1)
		h.probeInFlight = true
		h.probeID = probeID
		h.probeStartedAt = now
		return probeID, true
	}
	return 0, false
}

// SelectSmartChannel chooses one channel from candidates using the configured smart routing
// strategy and circuit-breaker state, returning the selected channel and a decision tag.
func SelectSmartChannel(candidates []*model.Channel, modelName string) (*model.Channel, string) {
	ch, decision, _ := SelectSmartChannelWithProbe(candidates, modelName)
	return ch, decision
}

// SelectSmartChannelWithProbe chooses one channel from candidates and also returns
// the monotonic probeID whenever the decision is smartRouteTagHalfOpenProbe (0 otherwise).
func SelectSmartChannelWithProbe(candidates []*model.Channel, modelName string) (*model.Channel, string, uint64) {
	if len(candidates) == 0 {
		return nil, "", 0
	}

	setting := getSmartRoutingSettingSafe()
	strategy := setting.Strategy
	if strategy == "" {
		strategy = operation_setting.SmartRoutingStrategyWeightedRandom
	}
	now := smartRouterNow()

	if len(candidates) == 1 {
		ch := candidates[0]
		if setting.CircuitBreakerEnabled && ch != nil {
			key := makeRouteMetricKey(ch.Id, modelName)
			shard := getSmartRouterShard(key)
			shard.mu.RLock()
			h, ok := shard.metrics[key]
			var state RouteHealthState
			var openUntil time.Time
			var probeInFlight bool
			var probeExpired bool
			if ok {
				state = h.state
				openUntil = h.openUntil
				probeInFlight = h.probeInFlight
				probeExpired = h.isProbeExpired(now)
			}
			shard.mu.RUnlock()

			if ok && state == RouteStateOpen {
				if !now.Before(openUntil) && !probeInFlight {
					if probeID, claimed := tryClaimHalfOpenProbe(ch.Id, modelName, now); claimed {
						return ch, smartRouteTagHalfOpenProbe, probeID
					}
				}
				return ch, smartRouteTagFailOpen, 0
			}
			if ok && state == RouteStateHalfOpen {
				if !probeInFlight || probeExpired {
					if probeID, claimed := tryClaimHalfOpenProbe(ch.Id, modelName, now); claimed {
						return ch, smartRouteTagHalfOpenProbe, probeID
					}
				}
				return ch, smartRouteTagFailOpen, 0
			}
		}
		return ch, strategy, 0
	}

	eligible := candidates
	if setting.CircuitBreakerEnabled {
		eligible = make([]*model.Channel, 0, len(candidates))
		var failOpenCandidate *model.Channel
		var earliestOpenUntil time.Time

		for _, ch := range candidates {
			if ch == nil {
				continue
			}
			key := makeRouteMetricKey(ch.Id, modelName)
			shard := getSmartRouterShard(key)
			shard.mu.RLock()
			h, ok := shard.metrics[key]
			var state RouteHealthState
			var openUntil time.Time
			var probeInFlight bool
			var probeExpired bool
			if ok {
				state = h.state
				openUntil = h.openUntil
				probeInFlight = h.probeInFlight
				probeExpired = h.isProbeExpired(now)
			}
			shard.mu.RUnlock()

			if !ok || state == RouteStateClosed {
				eligible = append(eligible, ch)
				continue
			}
			if (state == RouteStateOpen && !now.Before(openUntil) && !probeInFlight) ||
				(state == RouteStateHalfOpen && (!probeInFlight || probeExpired)) {
				if probeID, claimed := tryClaimHalfOpenProbe(ch.Id, modelName, now); claimed {
					return ch, smartRouteTagHalfOpenProbe, probeID
				}
			}
			if failOpenCandidate == nil || openUntil.Before(earliestOpenUntil) {
				failOpenCandidate = ch
				earliestOpenUntil = openUntil
			}
		}

		if len(eligible) == 0 {
			return failOpenCandidate, smartRouteTagFailOpen, 0
		}
		if len(eligible) == 1 {
			return eligible[0], strategy, 0
		}
	}

	switch strategy {
	case operation_setting.SmartRoutingStrategyAdaptiveEWMA:
		return selectAdaptiveEWMA(eligible, modelName, setting, now), operation_setting.SmartRoutingStrategyAdaptiveEWMA, 0
	case operation_setting.SmartRoutingStrategyLatencyP2C:
		return selectLatencyP2C(eligible, modelName, now), operation_setting.SmartRoutingStrategyLatencyP2C, 0
	case operation_setting.SmartRoutingStrategyCostFirst:
		return selectCostFirst(eligible, modelName, setting, now), operation_setting.SmartRoutingStrategyCostFirst, 0
	default:
		return selectWeightedRandom(eligible), operation_setting.SmartRoutingStrategyWeightedRandom, 0
	}
}

func selectWeightedRandom(eligible []*model.Channel) *model.Channel {
	sumWeight := 0
	for _, ch := range eligible {
		sumWeight += ch.GetWeight()
	}

	smoothingFactor := 1
	smoothingAdjustment := 0
	if sumWeight == 0 {
		sumWeight = len(eligible) * 100
		smoothingAdjustment = 100
	} else if sumWeight/len(eligible) < 10 {
		smoothingFactor = 100
	}

	totalWeight := sumWeight * smoothingFactor
	randomWeight := smartRouterRandIntN(totalWeight)
	for _, ch := range eligible {
		randomWeight -= ch.GetWeight()*smoothingFactor + smoothingAdjustment
		if randomWeight < 0 {
			return ch
		}
	}
	return eligible[len(eligible)-1]
}

func selectAdaptiveEWMA(
	eligible []*model.Channel,
	modelName string,
	setting *operation_setting.SmartRoutingSetting,
	now time.Time,
) *model.Channel {
	snaps := make([]routeHealthSnapshot, len(eligible))
	hasSnap := make([]bool, len(eligible))
	validTTFTs := make([]float64, 0, len(eligible))

	for i, ch := range eligible {
		snap, ok := snapshotRouteHealth(ch.Id, modelName)
		snaps[i] = snap
		hasSnap[i] = ok
		if ok && isFreshHealthSnapshot(snap, now) && snap.ewmaTTFTMs > 0 {
			validTTFTs = append(validTTFTs, snap.ewmaTTFTMs)
		}
	}

	medianTTFT := computeMedianFloat64(validTTFTs)
	effWeights := make([]float64, len(eligible))

	for i, ch := range eligible {
		wBase := float64(max(ch.GetWeight(), 100))
		fHealth, fLatency := scoreHealthAndLatency(snaps[i], hasSnap[i], medianTTFT, now)
		effWeights[i] = wBase * fHealth * fLatency
	}

	return selectByEffectiveWeights(eligible, effWeights, setting)
}

func selectCostFirst(
	eligible []*model.Channel,
	modelName string,
	setting *operation_setting.SmartRoutingSetting,
	now time.Time,
) *model.Channel {
	snaps := make([]routeHealthSnapshot, len(eligible))
	hasSnap := make([]bool, len(eligible))
	validTTFTs := make([]float64, 0, len(eligible))

	for i, ch := range eligible {
		snap, ok := snapshotRouteHealth(ch.Id, modelName)
		snaps[i] = snap
		hasSnap[i] = ok
		if ok && isFreshHealthSnapshot(snap, now) && snap.ewmaTTFTMs > 0 {
			validTTFTs = append(validTTFTs, snap.ewmaTTFTMs)
		}
	}

	medianTTFT := computeMedianFloat64(validTTFTs)
	effWeights := make([]float64, len(eligible))

	for i, ch := range eligible {
		wBase := float64(max(ch.GetWeight(), 100))
		fHealth := 1.0
		fLatencyGuard := 1.0
		if hasSnap[i] && isFreshHealthSnapshot(snaps[i], now) {
			s := clampFloat64(snaps[i].ewmaSuccess, 0, 1)
			fHealth = s * s
			if medianTTFT > 0 && snaps[i].ewmaTTFTMs > 2.5*medianTTFT {
				fLatencyGuard = clampFloat64(medianTTFT/snaps[i].ewmaTTFTMs, smartRouterMinLatencyFactor, 1.0)
			}
		}
		costMultiplier := ch.GetSetting().CostMultiplier
		if costMultiplier <= 0 || math.IsNaN(costMultiplier) || math.IsInf(costMultiplier, 0) {
			costMultiplier = 1.0
		} else {
			costMultiplier = clampFloat64(costMultiplier, model.ChannelCostMultiplierMin, model.ChannelCostMultiplierMax)
		}
		effWeights[i] = wBase * fHealth * fLatencyGuard / costMultiplier
	}

	return selectByEffectiveWeights(eligible, effWeights, setting)
}

func selectByEffectiveWeights(
	eligible []*model.Channel,
	effWeights []float64,
	setting *operation_setting.SmartRoutingSetting,
) *model.Channel {
	maxWeight := 0.0
	for _, w := range effWeights {
		if w > maxWeight {
			maxWeight = w
		}
	}

	floorRatio := clampFloat64(setting.MinExploreFloor, 0, 1)
	if maxWeight > 0 && floorRatio > 0 {
		floorWeight := maxWeight * floorRatio
		for i := range effWeights {
			if effWeights[i] < floorWeight {
				effWeights[i] = floorWeight
			}
		}
	}

	totalWeight := 0.0
	for _, w := range effWeights {
		totalWeight += w
	}
	if totalWeight <= 0 {
		return eligible[smartRouterRandIntN(len(eligible))]
	}

	r := smartRouterRandFloat64() * totalWeight
	for i, w := range effWeights {
		r -= w
		if r < 0 {
			return eligible[i]
		}
	}
	return eligible[len(eligible)-1]
}

func selectLatencyP2C(eligible []*model.Channel, modelName string, now time.Time) *model.Channel {
	idx1 := smartRouterRandIntN(len(eligible))
	idx2 := smartRouterRandIntN(len(eligible) - 1)
	if idx2 >= idx1 {
		idx2++
	}

	ch1, ch2 := eligible[idx1], eligible[idx2]
	snap1, ok1 := snapshotRouteHealth(ch1.Id, modelName)
	snap2, ok2 := snapshotRouteHealth(ch2.Id, modelName)

	var validTTFTs []float64
	if ok1 && isFreshHealthSnapshot(snap1, now) && snap1.ewmaTTFTMs > 0 {
		validTTFTs = append(validTTFTs, snap1.ewmaTTFTMs)
	}
	if ok2 && isFreshHealthSnapshot(snap2, now) && snap2.ewmaTTFTMs > 0 {
		validTTFTs = append(validTTFTs, snap2.ewmaTTFTMs)
	}
	medianTTFT := computeMedianFloat64(validTTFTs)

	fH1, fL1 := scoreHealthAndLatency(snap1, ok1, medianTTFT, now)
	fH2, fL2 := scoreHealthAndLatency(snap2, ok2, medianTTFT, now)
	if fH2*fL2 > fH1*fL1 {
		return ch2
	}
	return ch1
}

func isFreshHealthSnapshot(snap routeHealthSnapshot, now time.Time) bool {
	return snap.sampleCount >= smartRouterMinSamples && now.Sub(snap.lastUpdated) < smartRouterStaleWindow
}

func scoreHealthAndLatency(snap routeHealthSnapshot, ok bool, medianTTFT float64, now time.Time) (float64, float64) {
	if !ok || !isFreshHealthSnapshot(snap, now) {
		return 1.0, 1.0
	}
	s := clampFloat64(snap.ewmaSuccess, 0, 1)
	fHealth := s * s
	fLatency := 1.0
	if medianTTFT > 0 && snap.ewmaTTFTMs > 0 {
		fLatency = clampFloat64(medianTTFT/snap.ewmaTTFTMs, smartRouterMinLatencyFactor, smartRouterMaxLatencyFactor)
	}
	return fHealth, fLatency
}

func computeMedianFloat64(vals []float64) float64 {
	n := len(vals)
	if n == 0 {
		return 0
	}
	slices.Sort(vals)
	if n%2 == 1 {
		return vals[n/2]
	}
	return (vals[n/2-1] + vals[n/2]) / 2
}

func clampFloat64(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// SmartRouteHealthItem represents a point-in-time snapshot of a (channel, model) route's health.
type SmartRouteHealthItem struct {
	ChannelID           int     `json:"channel_id"`
	ChannelName         string  `json:"channel_name"`
	Model               string  `json:"model"`
	State               string  `json:"state"`
	EwmaTTFTMs          float64 `json:"ewma_ttft_ms"`
	EwmaTPS             float64 `json:"ewma_tps"`
	EwmaSuccessRate     float64 `json:"ewma_success_rate"`
	SampleCount         int64   `json:"sample_count"`
	ConsecutiveFailures int     `json:"consecutive_failures"`
	OpenUntil           int64   `json:"open_until"`
	LastUpdated         int64   `json:"last_updated"`
}

func routeHealthStateString(state RouteHealthState) string {
	switch state {
	case RouteStateOpen:
		return "open"
	case RouteStateHalfOpen:
		return "half_open"
	default:
		return "closed"
	}
}

func routeHealthStatePriority(state string) int {
	switch state {
	case "open":
		return 0
	case "half_open":
		return 1
	default:
		return 2
	}
}

// GetSmartRouteHealthSnapshot returns all active (channel, model) smart-router health entries,
// sorted by circuit state priority (open > half_open > closed), then ChannelID, then Model.
func GetSmartRouteHealthSnapshot() []SmartRouteHealthItem {
	items := make([]SmartRouteHealthItem, 0)
	for i := range smartRouterShards {
		shard := &smartRouterStore[i]
		shard.mu.RLock()
		for k, h := range shard.metrics {
			if h == nil || (h.sampleCount == 0 && h.consecutiveFailures == 0 && h.state == RouteStateClosed && h.lastUpdated.IsZero()) {
				continue
			}
			var openUntil int64
			if !h.openUntil.IsZero() {
				openUntil = h.openUntil.Unix()
			}
			var lastUpdated int64
			if !h.lastUpdated.IsZero() {
				lastUpdated = h.lastUpdated.Unix()
			}
			items = append(items, SmartRouteHealthItem{
				ChannelID:           k.ChannelID,
				Model:               k.Model,
				State:               routeHealthStateString(h.state),
				EwmaTTFTMs:          h.ewmaTTFTMs,
				EwmaTPS:             h.ewmaTPS,
				EwmaSuccessRate:     h.ewmaSuccess,
				SampleCount:         h.sampleCount,
				ConsecutiveFailures: h.consecutiveFailures,
				OpenUntil:           openUntil,
				LastUpdated:         lastUpdated,
			})
		}
		shard.mu.RUnlock()
	}

	slices.SortFunc(items, func(a, b SmartRouteHealthItem) int {
		if c := cmp.Compare(routeHealthStatePriority(a.State), routeHealthStatePriority(b.State)); c != 0 {
			return c
		}
		if c := cmp.Compare(a.ChannelID, b.ChannelID); c != 0 {
			return c
		}
		return cmp.Compare(a.Model, b.Model)
	})
	return items
}

// ResetSmartRouteChannelHealth clears smart-router health state.
// If channelID <= 0, all entries are cleared; if modelName == "", all models for channelID are cleared;
// otherwise only the normalized (channelID, modelName) entry is cleared. Returns the count removed.
func ResetSmartRouteChannelHealth(channelID int, modelName string) int {
	if channelID <= 0 {
		removed := 0
		for i := range smartRouterShards {
			shard := &smartRouterStore[i]
			shard.mu.Lock()
			removed += len(shard.metrics)
			shard.metrics = make(map[routeMetricKey]*channelModelHealth)
			shard.mu.Unlock()
		}
		return removed
	}

	if modelName == "" {
		removed := 0
		for i := range smartRouterShards {
			shard := &smartRouterStore[i]
			shard.mu.Lock()
			for k := range shard.metrics {
				if k.ChannelID == channelID {
					delete(shard.metrics, k)
					removed++
				}
			}
			shard.mu.Unlock()
		}
		return removed
	}

	key := makeRouteMetricKey(channelID, modelName)
	shard := getSmartRouterShard(key)
	shard.mu.Lock()
	defer shard.mu.Unlock()
	if _, ok := shard.metrics[key]; ok {
		delete(shard.metrics, key)
		return 1
	}
	return 0
}

// ResetSmartRouterForTest clears all smart-router telemetry and circuit-breaker state.
func ResetSmartRouterForTest() {
	ResetSmartRouteChannelHealth(0, "")
}

// SetSmartRouterClockForTest overrides the smart-router clock for deterministic
// tests and returns a callback that restores the previous clock.
func SetSmartRouterClockForTest(fn func() time.Time) func() {
	prev := smartRouterNow
	if fn != nil {
		smartRouterNow = fn
	}
	return func() {
		smartRouterNow = prev
	}
}
