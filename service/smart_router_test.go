package service

import (
	"errors"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	taskdto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupSmartRouterTest(t *testing.T, cfg operation_setting.SmartRoutingSetting) *time.Time {
	t.Helper()
	ResetSmartRouterForTest()

	origSetting := *operation_setting.GetSmartRoutingSetting()
	*operation_setting.GetSmartRoutingSetting() = cfg

	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	origNow := smartRouterNow
	origIntN := smartRouterRandIntN
	origFloat64 := smartRouterRandFloat64

	rng := rand.New(rand.NewPCG(42, 1024))
	smartRouterNow = func() time.Time { return now }
	smartRouterRandIntN = rng.IntN
	smartRouterRandFloat64 = rng.Float64

	t.Cleanup(func() {
		*operation_setting.GetSmartRoutingSetting() = origSetting
		smartRouterNow = origNow
		smartRouterRandIntN = origIntN
		smartRouterRandFloat64 = origFloat64
		ResetSmartRouterForTest()
	})
	return &now
}

func makeTestChannel(id int, weight uint) *model.Channel {
	w := weight
	return &model.Channel{
		Id:     id,
		Weight: &w,
	}
}

func TestSmartRouterClientErrorsDoNotPenalize(t *testing.T) {
	setupSmartRouterTest(t, operation_setting.SmartRoutingSetting{
		Strategy:              operation_setting.SmartRoutingStrategyAdaptiveEWMA,
		CircuitBreakerEnabled: true,
		FailureThreshold:      2,
		BaseCooldownSeconds:   15,
		MaxCooldownSeconds:    300,
		EwmaAlpha:             0.2,
		MinExploreFloor:       0.05,
		DegradedSuccessRate:   0.5,
	})

	cases := []struct {
		name      string
		err       *types.NewAPIError
		penalized bool
	}{
		{name: "nil error", err: nil, penalized: false},
		{name: "400 bad request", err: &types.NewAPIError{StatusCode: 400}, penalized: false},
		{name: "404 not found", err: &types.NewAPIError{StatusCode: 404}, penalized: false},
		{name: "413 payload too large", err: &types.NewAPIError{StatusCode: 413}, penalized: false},
		{name: "422 unprocessable entity", err: &types.NewAPIError{StatusCode: 422}, penalized: false},
		{name: "429 rate limit", err: &types.NewAPIError{StatusCode: 429}, penalized: true},
		{name: "500 internal error", err: &types.NewAPIError{StatusCode: 500}, penalized: true},
		{name: "502 bad gateway", err: &types.NewAPIError{StatusCode: 502}, penalized: true},
		{name: "503 service unavailable", err: &types.NewAPIError{StatusCode: 503}, penalized: true},
		{name: "504 gateway timeout", err: &types.NewAPIError{StatusCode: 504}, penalized: true},
		{name: "status 0 network error", err: &types.NewAPIError{StatusCode: 0}, penalized: true},
		{
			name:      "channel error with 400 status",
			err:       types.NewErrorWithStatusCode(errors.New("channel broken"), types.ErrorCode("channel:bad_response"), 400),
			penalized: true,
		},
	}

	for idx, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			chID := 100 + idx
			for range 5 {
				RecordRouteFailure(chID, "gpt-4o", tc.err)
			}
			healthy := IsChannelHealthyForAffinity(chID, "gpt-4o")
			if tc.penalized {
				assert.False(t, healthy, "expected error %s to open circuit / degrade health", tc.name)
			} else {
				assert.True(t, healthy, "expected client error %s not to penalize channel", tc.name)
			}
		})
	}
}

func TestSmartRouterCircuitBreakerLifecycle(t *testing.T) {
	now := setupSmartRouterTest(t, operation_setting.SmartRoutingSetting{
		Strategy:              operation_setting.SmartRoutingStrategyWeightedRandom,
		CircuitBreakerEnabled: true,
		FailureThreshold:      3,
		BaseCooldownSeconds:   10,
		MaxCooldownSeconds:    35,
		EwmaAlpha:             0.2,
		MinExploreFloor:       0.05,
		DegradedSuccessRate:   0.5,
	})

	ch1 := makeTestChannel(1, 100)
	ch2 := makeTestChannel(2, 100)
	candidates := []*model.Channel{ch1, ch2}
	err429 := &types.NewAPIError{StatusCode: 429}
	err503 := &types.NewAPIError{StatusCode: 503}

	// 2 failures < threshold 3: circuit stays closed.
	RecordRouteFailure(1, "gpt-4o", err429)
	RecordRouteFailure(1, "gpt-4o", err503)
	require.True(t, IsChannelHealthyForAffinity(1, "gpt-4o"))

	// 3rd consecutive failure opens circuit with base cooldown 10s (backoffLevel 0 -> 1).
	RecordRouteFailure(1, "gpt-4o", err503)
	require.False(t, IsChannelHealthyForAffinity(1, "gpt-4o"))

	// While ch1 is open, all selections must route to ch2.
	for range 10 {
		selected, tag := SelectSmartChannel(candidates, "gpt-4o")
		require.NotNil(t, selected)
		assert.Equal(t, 2, selected.Id)
		assert.Equal(t, operation_setting.SmartRoutingStrategyWeightedRandom, tag)
	}

	// Advance 9s: still open.
	*now = now.Add(9 * time.Second)
	selected, _ := SelectSmartChannel(candidates, "gpt-4o")
	require.NotNil(t, selected)
	assert.Equal(t, 2, selected.Id)

	// Advance past 10s cooldown: admit exactly 1 half-open probe for ch1.
	*now = now.Add(1 * time.Second)
	selected, tag := SelectSmartChannel(candidates, "gpt-4o")
	require.NotNil(t, selected)
	assert.Equal(t, 1, selected.Id)
	assert.Equal(t, smartRouteTagHalfOpenProbe, tag)

	// While probe is in flight, subsequent calls must NOT send another probe to ch1.
	for range 5 {
		selected, tag = SelectSmartChannel(candidates, "gpt-4o")
		require.NotNil(t, selected)
		assert.Equal(t, 2, selected.Id)
		assert.Equal(t, operation_setting.SmartRoutingStrategyWeightedRandom, tag)
	}

	// Probe fails: immediately re-opens with exponential backoff 10 * 2^1 = 20s (backoffLevel 1 -> 2).
	RecordRouteFailure(1, "gpt-4o", err503)
	*now = now.Add(19 * time.Second)
	selected, _ = SelectSmartChannel(candidates, "gpt-4o")
	require.NotNil(t, selected)
	assert.Equal(t, 2, selected.Id)

	// At 20s: admit next half-open probe.
	*now = now.Add(1 * time.Second)
	selected, tag = SelectSmartChannel(candidates, "gpt-4o")
	require.NotNil(t, selected)
	assert.Equal(t, 1, selected.Id)
	assert.Equal(t, smartRouteTagHalfOpenProbe, tag)

	// Second probe fails: backoff 10 * 2^2 = 40s, capped to MaxCooldownSeconds = 35s.
	RecordRouteFailure(1, "gpt-4o", err429)
	*now = now.Add(34 * time.Second)
	selected, _ = SelectSmartChannel(candidates, "gpt-4o")
	require.NotNil(t, selected)
	assert.Equal(t, 2, selected.Id)

	*now = now.Add(1 * time.Second)
	selected, tag = SelectSmartChannel(candidates, "gpt-4o")
	require.NotNil(t, selected)
	assert.Equal(t, 1, selected.Id)
	assert.Equal(t, smartRouteTagHalfOpenProbe, tag)

	// Probe succeeds: closes circuit and resets consecutiveFailures & backoffLevel.
	RecordRouteSuccess(1, "gpt-4o", 120, 40)
	assert.True(t, IsChannelHealthyForAffinity(1, "gpt-4o"))

	// Single failure after recovery does NOT re-open circuit (threshold is 3 again).
	RecordRouteFailure(1, "gpt-4o", err503)
	assert.True(t, IsChannelHealthyForAffinity(1, "gpt-4o"))
}

func TestSmartRouterAllOpenFailOpenFallback(t *testing.T) {
	now := setupSmartRouterTest(t, operation_setting.SmartRoutingSetting{
		Strategy:              operation_setting.SmartRoutingStrategyAdaptiveEWMA,
		CircuitBreakerEnabled: true,
		FailureThreshold:      1,
		BaseCooldownSeconds:   20,
		MaxCooldownSeconds:    300,
		EwmaAlpha:             0.2,
		MinExploreFloor:       0.05,
		DegradedSuccessRate:   0.5,
	})

	ch1 := makeTestChannel(1, 100)
	ch2 := makeTestChannel(2, 100)
	ch3 := makeTestChannel(3, 100)
	err503 := &types.NewAPIError{StatusCode: 503}

	// Open ch2 first (openUntil = t+20s), then ch3 at t+5s (openUntil = t+25s), then ch1 at t+10s (openUntil = t+30s).
	RecordRouteFailure(2, "claude-3-7", err503)
	*now = now.Add(5 * time.Second)
	RecordRouteFailure(3, "claude-3-7", err503)
	*now = now.Add(5 * time.Second)
	RecordRouteFailure(1, "claude-3-7", err503)

	selected, tag := SelectSmartChannel([]*model.Channel{ch1, ch2, ch3}, "claude-3-7")
	require.NotNil(t, selected)
	assert.Equal(t, 2, selected.Id, "fail-open should pick the earliest-expiring channel")
	assert.Equal(t, smartRouteTagFailOpen, tag)

	// Single candidate: open returns fail_open; expired open admits half_open_probe.
	selected, tag = SelectSmartChannel([]*model.Channel{ch2}, "claude-3-7")
	require.NotNil(t, selected)
	assert.Equal(t, 2, selected.Id)
	assert.Equal(t, smartRouteTagFailOpen, tag)

	*now = now.Add(15 * time.Second) // t+25s >= ch2's openUntil (t+20s)
	selected, tag = SelectSmartChannel([]*model.Channel{ch2}, "claude-3-7")
	require.NotNil(t, selected)
	assert.Equal(t, 2, selected.Id)
	assert.Equal(t, smartRouteTagHalfOpenProbe, tag)
}

func TestSmartRouterAdaptiveEWMAWeightingAndExploreFloor(t *testing.T) {
	now := setupSmartRouterTest(t, operation_setting.SmartRoutingSetting{
		Strategy:              operation_setting.SmartRoutingStrategyAdaptiveEWMA,
		CircuitBreakerEnabled: false,
		EwmaAlpha:             0.2,
		MinExploreFloor:       0.1,
		DegradedSuccessRate:   0.5,
	})

	fast := makeTestChannel(1, 0)
	slowDegraded := makeTestChannel(2, 0)
	cold := makeTestChannel(3, 0)

	// Warm up fast channel: 10 successes at 100ms TTFT.
	for range 10 {
		RecordRouteSuccess(1, "gpt-4o", 100, 80)
	}
	// Warm up slowDegraded channel: 1000ms TTFT with heavy failures.
	RecordRouteSuccess(2, "gpt-4o", 1000, 10)
	for range 9 {
		RecordRouteFailure(2, "gpt-4o", &types.NewAPIError{StatusCode: 503})
	}
	// Cold channel has only 2 samples (< 5), so it stays neutral (F_health=1, F_latency=1).
	RecordRouteSuccess(3, "gpt-4o", 2000, 5)
	RecordRouteFailure(3, "gpt-4o", &types.NewAPIError{StatusCode: 503})

	counts := map[int]int{}
	const trials = 2000
	for range trials {
		ch, tag := SelectSmartChannel([]*model.Channel{fast, slowDegraded, cold}, "gpt-4o")
		require.NotNil(t, ch)
		assert.Equal(t, operation_setting.SmartRoutingStrategyAdaptiveEWMA, tag)
		counts[ch.Id]++
	}

	assert.Greater(t, counts[1], counts[3], "fast healthy channel should beat cold-start neutral channel")
	assert.Greater(t, counts[3], counts[2], "cold-start neutral channel should beat degraded slow channel")
	assert.Greater(t, counts[2], 60, "MinExploreFloor should preserve non-zero exploration traffic for degraded channel")

	// After 10 minutes, stats become stale and all equal-weight channels revert to neutral (~1/3 each).
	*now = now.Add(11 * time.Minute)
	staleCounts := map[int]int{}
	for range 1500 {
		ch, _ := SelectSmartChannel([]*model.Channel{fast, slowDegraded, cold}, "gpt-4o")
		require.NotNil(t, ch)
		staleCounts[ch.Id]++
	}
	assert.InDelta(t, 500, staleCounts[1], 100)
	assert.InDelta(t, 500, staleCounts[2], 100)
	assert.InDelta(t, 500, staleCounts[3], 100)
}

func TestSmartRouterLatencyP2C(t *testing.T) {
	setupSmartRouterTest(t, operation_setting.SmartRoutingSetting{
		Strategy:              operation_setting.SmartRoutingStrategyLatencyP2C,
		CircuitBreakerEnabled: false,
		EwmaAlpha:             0.2,
		MinExploreFloor:       0.05,
		DegradedSuccessRate:   0.5,
	})

	fast := makeTestChannel(1, 100)
	slow := makeTestChannel(2, 100)

	for range 6 {
		RecordRouteSuccess(1, "gpt-4o", 120, 60)
		RecordRouteSuccess(2, "gpt-4o", 900, 15)
	}

	// With 2 candidates, P2C always inspects both and must pick the lower-TTFT healthy channel.
	for range 20 {
		ch, tag := SelectSmartChannel([]*model.Channel{fast, slow}, "gpt-4o")
		require.NotNil(t, ch)
		assert.Equal(t, 1, ch.Id)
		assert.Equal(t, operation_setting.SmartRoutingStrategyLatencyP2C, tag)
	}
}

func TestSmartRouterIsChannelHealthyForAffinity(t *testing.T) {
	now := setupSmartRouterTest(t, operation_setting.SmartRoutingSetting{
		Strategy:              operation_setting.SmartRoutingStrategyWeightedRandom,
		CircuitBreakerEnabled: false,
		FailureThreshold:      3,
		BaseCooldownSeconds:   15,
		MaxCooldownSeconds:    300,
		EwmaAlpha:             0.2,
		DegradedSuccessRate:   0.6,
	})

	// When CircuitBreakerEnabled is false and strategy is weighted_random, affinity always stays healthy.
	for range 8 {
		RecordRouteFailure(1, "gpt-4o", &types.NewAPIError{StatusCode: 503})
	}
	assert.True(t, IsChannelHealthyForAffinity(1, "gpt-4o"))

	// Enabling adaptive_ewma checks DegradedSuccessRate when sampleCount >= 5 and fresh.
	operation_setting.GetSmartRoutingSetting().Strategy = operation_setting.SmartRoutingStrategyAdaptiveEWMA
	assert.False(t, IsChannelHealthyForAffinity(1, "gpt-4o"))

	// Stale metrics (>= 10m) no longer break affinity.
	*now = now.Add(10 * time.Minute)
	assert.True(t, IsChannelHealthyForAffinity(1, "gpt-4o"))

	// Model name normalization shares telemetry across normalized aliases.
	operation_setting.GetSmartRoutingSetting().CircuitBreakerEnabled = true
	for range 3 {
		RecordRouteFailure(2, "gpt-4o-gizmo-abc", &types.NewAPIError{StatusCode: 503})
	}
	assert.False(t, IsChannelHealthyForAffinity(2, "gpt-4o-gizmo-xyz"))
}

func TestSmartRouterEdgeCases(t *testing.T) {
	setupSmartRouterTest(t, operation_setting.SmartRoutingSetting{
		Strategy:              operation_setting.SmartRoutingStrategyWeightedRandom,
		CircuitBreakerEnabled: true,
	})

	ch, tag := SelectSmartChannel(nil, "gpt-4o")
	assert.Nil(t, ch)
	assert.Empty(t, tag)

	// Invalid channelID / nil error calls are safe no-ops.
	RecordRouteSuccess(0, "", -1, -1)
	RecordRouteFailure(0, "", &types.NewAPIError{StatusCode: 503})
	assert.True(t, IsChannelHealthyForAffinity(0, ""))
}

func makeTestChannelWithCost(id int, weight uint, costMultiplier float64) *model.Channel {
	ch := makeTestChannel(id, weight)
	if costMultiplier != 0 {
		ch.SetSetting(dto.ChannelSettings{CostMultiplier: costMultiplier})
	}
	return ch
}

func TestSmartRouterCostFirstSelectionBoundaries(t *testing.T) {
	setupSmartRouterTest(t, operation_setting.SmartRoutingSetting{Strategy: operation_setting.SmartRoutingStrategyCostFirst})
	for _, weight := range []uint{0, 100} {
		candidates := []*model.Channel{makeTestChannelWithCost(24, weight, 0.47), makeTestChannelWithCost(2, 100, 0.48)}
		for _, tc := range []struct {
			point float64
			want  int
		}{{0.5052, 24}, {0.5053, 2}} {
			smartRouterRandFloat64 = func() float64 { return tc.point }
			selected, tag := SelectSmartChannel(candidates, "fixed")
			require.NotNil(t, selected)
			assert.Equal(t, operation_setting.SmartRoutingStrategyCostFirst, tag)
			assert.Equal(t, tc.want, selected.Id)
		}
	}
	operation_setting.GetSmartRoutingSetting().Strategy = ""
	for _, tc := range []struct {
		weight      uint
		point, want int
	}{{1, 0, 2}, {0, 99, 24}, {0, 100, 2}} {
		smartRouterRandIntN = func(int) int { return tc.point }
		selected, tag := SelectSmartChannel([]*model.Channel{makeTestChannel(24, 0), makeTestChannel(2, tc.weight)}, "fixed")
		require.NotNil(t, selected)
		assert.Equal(t, operation_setting.SmartRoutingStrategyWeightedRandom, tag)
		assert.Equal(t, tc.want, selected.Id)
	}
}

func TestSmartRouterCostFirst(t *testing.T) {
	setupSmartRouterTest(t, operation_setting.SmartRoutingSetting{
		Strategy:              operation_setting.SmartRoutingStrategyCostFirst,
		CircuitBreakerEnabled: false,
		EwmaAlpha:             0.2,
		MinExploreFloor:       0.05,
		DegradedSuccessRate:   0.5,
	})

	cheap := makeTestChannelWithCost(1, 100, 0.25)
	normal := makeTestChannelWithCost(2, 100, 1.0)
	expensive := makeTestChannelWithCost(3, 100, 2.0)

	// Equal healthy latency: cheaper channel should receive the largest share.
	for range 6 {
		RecordRouteSuccess(1, "gpt-4o", 200, 50)
		RecordRouteSuccess(2, "gpt-4o", 200, 50)
		RecordRouteSuccess(3, "gpt-4o", 200, 50)
	}

	counts := map[int]int{}
	for range 2000 {
		ch, tag := SelectSmartChannel([]*model.Channel{cheap, normal, expensive}, "gpt-4o")
		require.NotNil(t, ch)
		assert.Equal(t, operation_setting.SmartRoutingStrategyCostFirst, tag)
		counts[ch.Id]++
	}
	assert.Greater(t, counts[1], counts[2], "cheaper healthy channel should beat normal-cost channel")
	assert.Greater(t, counts[2], counts[3], "normal-cost healthy channel should beat expensive channel")

	// Stalled cheap channel (> 2.5x median TTFT) must be penalized by F_latency_guard.
	ResetSmartRouterForTest()
	stalledCheap := makeTestChannelWithCost(10, 100, 0.5)
	fastNormal1 := makeTestChannelWithCost(11, 100, 1.0)
	fastNormal2 := makeTestChannelWithCost(12, 100, 1.0)

	for range 6 {
		RecordRouteSuccess(10, "gpt-4o", 1500, 10) // 7.5x median (200ms) -> clamped to 0.2 -> W_eff = 100 * 1 * 0.2 / 0.5 = 40
		RecordRouteSuccess(11, "gpt-4o", 200, 60)  // W_eff = 100 * 1 * 1 / 1.0 = 100
		RecordRouteSuccess(12, "gpt-4o", 200, 60)  // W_eff = 100 * 1 * 1 / 1.0 = 100
	}

	guardedCounts := map[int]int{}
	for range 2000 {
		ch, tag := SelectSmartChannel([]*model.Channel{stalledCheap, fastNormal1, fastNormal2}, "gpt-4o")
		require.NotNil(t, ch)
		assert.Equal(t, operation_setting.SmartRoutingStrategyCostFirst, tag)
		guardedCounts[ch.Id]++
	}
	assert.Greater(t, guardedCounts[11], guardedCounts[10], "stalled cheap channel should be penalized below healthy normal channel")
	assert.Greater(t, guardedCounts[12], guardedCounts[10], "stalled cheap channel should be penalized below healthy normal channel")
	assert.Greater(t, guardedCounts[10], 50, "MinExploreFloor should keep non-zero exploration traffic")
}

func TestSmartRouterHealthSnapshotAndReset(t *testing.T) {
	now := setupSmartRouterTest(t, operation_setting.SmartRoutingSetting{
		Strategy:              operation_setting.SmartRoutingStrategyAdaptiveEWMA,
		CircuitBreakerEnabled: true,
		FailureThreshold:      2,
		BaseCooldownSeconds:   10,
		MaxCooldownSeconds:    60,
		EwmaAlpha:             0.2,
		MinExploreFloor:       0.05,
		DegradedSuccessRate:   0.5,
	})

	err503 := &types.NewAPIError{StatusCode: 503}

	// Closed channel (ch 1, gpt-4o)
	RecordRouteSuccess(1, "gpt-4o", 150, 45)

	// Open channel (ch 3, gpt-4o)
	RecordRouteFailure(3, "gpt-4o", err503)
	RecordRouteFailure(3, "gpt-4o", err503)

	// Half-open channel (ch 2, claude-3-7): open then advance past cooldown and claim probe
	RecordRouteFailure(2, "claude-3-7", err503)
	RecordRouteFailure(2, "claude-3-7", err503)
	*now = now.Add(11 * time.Second)
	ch2 := makeTestChannel(2, 100)
	ch1 := makeTestChannel(1, 100)
	selected, tag := SelectSmartChannel([]*model.Channel{ch2, ch1}, "claude-3-7")
	require.NotNil(t, selected)
	assert.Equal(t, 2, selected.Id)
	assert.Equal(t, smartRouteTagHalfOpenProbe, tag)

	// Additional model on ch 3 (closed)
	RecordRouteSuccess(3, "claude-3-7", 200, 30)

	snapshot := GetSmartRouteHealthSnapshot()
	require.Len(t, snapshot, 4)

	// Order: open (ch 3, gpt-4o) -> half_open (ch 2, claude-3-7) -> closed (ch 1, gpt-4o) -> closed (ch 3, claude-3-7)
	assert.Equal(t, 3, snapshot[0].ChannelID)
	assert.Equal(t, "gpt-4o", snapshot[0].Model)
	assert.Equal(t, "open", snapshot[0].State)
	assert.Greater(t, snapshot[0].OpenUntil, int64(0))
	assert.Equal(t, 2, snapshot[0].ConsecutiveFailures)

	assert.Equal(t, 2, snapshot[1].ChannelID)
	assert.Equal(t, "claude-3-7", snapshot[1].Model)
	assert.Equal(t, "half_open", snapshot[1].State)

	assert.Equal(t, 1, snapshot[2].ChannelID)
	assert.Equal(t, "gpt-4o", snapshot[2].Model)
	assert.Equal(t, "closed", snapshot[2].State)
	assert.Equal(t, int64(0), snapshot[2].OpenUntil)
	assert.InDelta(t, 150.0, snapshot[2].EwmaTTFTMs, 0.01)
	assert.InDelta(t, 45.0, snapshot[2].EwmaTPS, 0.01)

	assert.Equal(t, 3, snapshot[3].ChannelID)
	assert.Equal(t, "claude-3-7", snapshot[3].Model)
	assert.Equal(t, "closed", snapshot[3].State)

	// Reset single (channel, model)
	assert.Equal(t, 1, ResetSmartRouteChannelHealth(3, "gpt-4o"))
	assert.Equal(t, 0, ResetSmartRouteChannelHealth(3, "gpt-4o"))
	assert.Len(t, GetSmartRouteHealthSnapshot(), 3)

	// Reset all models for a channel
	RecordRouteSuccess(3, "gpt-4o-mini", 100, 50)
	assert.Equal(t, 2, ResetSmartRouteChannelHealth(3, ""))
	assert.Len(t, GetSmartRouteHealthSnapshot(), 2)

	// Reset all
	assert.Equal(t, 2, ResetSmartRouteChannelHealth(0, ""))
	assert.Empty(t, GetSmartRouteHealthSnapshot())
}

func TestSmartRouterHalfOpenProbeLeaseAndNonPenalizableRelease(t *testing.T) {
	now := setupSmartRouterTest(t, operation_setting.SmartRoutingSetting{
		Strategy:              operation_setting.SmartRoutingStrategyWeightedRandom,
		CircuitBreakerEnabled: true,
		FailureThreshold:      2,
		BaseCooldownSeconds:   10,
		MaxCooldownSeconds:    60,
		EwmaAlpha:             0.2,
		MinExploreFloor:       0.05,
		DegradedSuccessRate:   0.5,
	})

	ch1 := makeTestChannel(1, 100)
	ch2 := makeTestChannel(2, 100)
	candidates := []*model.Channel{ch1, ch2}
	err503 := &types.NewAPIError{StatusCode: 503}

	// Open ch1 and advance past cooldown.
	RecordRouteFailure(1, "gpt-4o", err503)
	RecordRouteFailure(1, "gpt-4o", err503)
	*now = now.Add(10 * time.Second)

	// Claim first half-open probe.
	selected, tag := SelectSmartChannel(candidates, "gpt-4o")
	require.NotNil(t, selected)
	assert.Equal(t, 1, selected.Id)
	assert.Equal(t, smartRouteTagHalfOpenProbe, tag)

	// At 59s elapsed, probe lease has not expired; traffic stays on ch2.
	*now = now.Add(59 * time.Second)
	selected, _ = SelectSmartChannel(candidates, "gpt-4o")
	require.NotNil(t, selected)
	assert.Equal(t, 2, selected.Id)

	// At 60s elapsed (= smartRouterProbeTimeout), stale probe expires and ch1 is re-probed.
	*now = now.Add(1 * time.Second)
	selected, tag = SelectSmartChannel(candidates, "gpt-4o")
	require.NotNil(t, selected)
	assert.Equal(t, 1, selected.Id)
	assert.Equal(t, smartRouteTagHalfOpenProbe, tag)

	// Non-penalizable client 400 error releases half-open probe immediately without backoff penalty.
	RecordRouteFailure(1, "gpt-4o", &types.NewAPIError{StatusCode: 400})
	selected, tag = SelectSmartChannel(candidates, "gpt-4o")
	require.NotNil(t, selected)
	assert.Equal(t, 1, selected.Id)
	assert.Equal(t, smartRouteTagHalfOpenProbe, tag)

	// Explicit ReleaseHalfOpenProbe (used on early exit / StreamStatus.ResponseFailed) also releases cleanly.
	ReleaseHalfOpenProbe(1, "gpt-4o")
	selected, tag = SelectSmartChannel(candidates, "gpt-4o")
	require.NotNil(t, selected)
	assert.Equal(t, 1, selected.Id)
	assert.Equal(t, smartRouteTagHalfOpenProbe, tag)

	// Success closes circuit cleanly.
	RecordRouteSuccess(1, "gpt-4o", 100, 50)
	assert.True(t, IsChannelHealthyForAffinity(1, "gpt-4o"))
}

func TestSmartRouterCostFirstExtremeMultiplierClamped(t *testing.T) {
	setupSmartRouterTest(t, operation_setting.SmartRoutingSetting{
		Strategy:              operation_setting.SmartRoutingStrategyCostFirst,
		CircuitBreakerEnabled: false,
		EwmaAlpha:             0.2,
		MinExploreFloor:       0.0,
		DegradedSuccessRate:   0.5,
	})

	ultraCheap := makeTestChannelWithCost(1, 100, 1e-308)
	normal := makeTestChannelWithCost(2, 100, 1.0)
	ultraExpensive := makeTestChannelWithCost(3, 100, 1e20)

	counts := map[int]int{}
	for range 500 {
		ch, tag := SelectSmartChannel([]*model.Channel{ultraCheap, normal, ultraExpensive}, "gpt-4o")
		require.NotNil(t, ch)
		assert.Equal(t, operation_setting.SmartRoutingStrategyCostFirst, tag)
		counts[ch.Id]++
	}
	// Clamped to 0.001 (not +Inf/NaN), so ultraCheap wins overwhelmingly instead of NaN-falling back to the last element.
	assert.Greater(t, counts[1], 450)
	assert.Less(t, counts[3], 5)
}

func TestSmartRouterSingleTierCircuitBreakerDescent(t *testing.T) {
	db := setupVolcAssetTestDB(t)
	setupSmartRouterTest(t, operation_setting.SmartRoutingSetting{
		Strategy:              operation_setting.SmartRoutingStrategyWeightedRandom,
		CircuitBreakerEnabled: true,
		ExcludeFailedChannels: true,
		FailureThreshold:      1,
		BaseCooldownSeconds:   30,
		MaxCooldownSeconds:    300,
		EwmaAlpha:             0.2,
		MinExploreFloor:       0.05,
		DegradedSuccessRate:   0.5,
	})

	const modelName = "cb-descent-model"
	seedVolcAssetChannel(t, db, 501, "default", modelName, 100, nil)
	seedVolcAssetChannel(t, db, 502, "default", modelName, 90, nil)
	seedVolcAssetChannel(t, db, 503, "default", modelName, 80, nil)

	for _, cached := range []bool{true, false} {
		t.Run("cache="+map[bool]string{true: "true", false: "false"}[cached], func(t *testing.T) {
			ResetSmartRouterForTest()
			common.MemoryCacheEnabled = cached
			model.InitChannelCache()

			newCtx := func() *gin.Context {
				gin.SetMode(gin.TestMode)
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
				return c
			}

			// All healthy -> top tier 501.
			c0 := newCtx()
			ch, _, err := CacheGetRandomSatisfiedChannel(&RetryParam{Ctx: c0, TokenGroup: "default", ModelName: modelName})
			require.NoError(t, err)
			require.NotNil(t, ch)
			assert.Equal(t, 501, ch.Id)

			// Open tier 1 (501) -> Attempt 0 descends directly to healthy tier 2 (502).
			RecordRouteFailure(501, modelName, &types.NewAPIError{StatusCode: 503})
			c1 := newCtx()
			ch, _, err = CacheGetRandomSatisfiedChannel(&RetryParam{Ctx: c1, TokenGroup: "default", ModelName: modelName})
			require.NoError(t, err)
			require.NotNil(t, ch)
			assert.Equal(t, 502, ch.Id)
			assert.NotEqual(t, smartRouteTagFailOpen, c1.GetString(ginKeySmartRouteDecision))

			// Open tier 2 (502) as well -> Attempt 0 descends directly to healthy tier 3 (503).
			RecordRouteFailure(502, modelName, &types.NewAPIError{StatusCode: 503})
			c2 := newCtx()
			ch, _, err = CacheGetRandomSatisfiedChannel(&RetryParam{Ctx: c2, TokenGroup: "default", ModelName: modelName})
			require.NoError(t, err)
			require.NotNil(t, ch)
			assert.Equal(t, 503, ch.Id)

			// Open tier 3 (503) as well (all tiers open) -> falls back to original fail_open top tier (501).
			RecordRouteFailure(503, modelName, &types.NewAPIError{StatusCode: 503})
			c3 := newCtx()
			ch, _, err = CacheGetRandomSatisfiedChannel(&RetryParam{Ctx: c3, TokenGroup: "default", ModelName: modelName})
			require.NoError(t, err)
			require.NotNil(t, ch)
			assert.Equal(t, 501, ch.Id)
			assert.Equal(t, smartRouteTagFailOpen, c3.GetString(ginKeySmartRouteDecision))
		})
	}
}

func TestSmartRouterScopedHalfOpenProbeIDPreventsConcurrentClobber(t *testing.T) {
	now := setupSmartRouterTest(t, operation_setting.SmartRoutingSetting{
		Strategy:              operation_setting.SmartRoutingStrategyWeightedRandom,
		CircuitBreakerEnabled: true,
		FailureThreshold:      1,
		BaseCooldownSeconds:   10,
		MaxCooldownSeconds:    60,
		EwmaAlpha:             0.2,
		MinExploreFloor:       0.05,
		DegradedSuccessRate:   0.5,
	})

	ch1 := makeTestChannel(1, 100)
	ch2 := makeTestChannel(2, 100)
	candidates := []*model.Channel{ch1, ch2}

	// Open ch1 and advance past cooldown so next selection claims a half-open probe.
	RecordRouteFailure(1, "gpt-4o", &types.NewAPIError{StatusCode: 503})
	*now = now.Add(10 * time.Second)

	selected, tag, probeID1 := SelectSmartChannelWithProbe(candidates, "gpt-4o")
	require.NotNil(t, selected)
	assert.Equal(t, 1, selected.Id)
	assert.Equal(t, smartRouteTagHalfOpenProbe, tag)
	require.NotZero(t, probeID1)

	gin.SetMode(gin.TestMode)
	// Concurrent non-probe request (fail_open) must NOT release the active probe.
	cNonProbe, _ := gin.CreateTestContext(httptest.NewRecorder())
	cNonProbe.Set(ginKeySmartRouteDecision, smartRouteTagFailOpen)
	assert.False(t, ReleaseHalfOpenProbeForContext(cNonProbe, 1, "gpt-4o"))
	RecordRouteFailureForContext(cNonProbe, 1, "gpt-4o", &types.NewAPIError{StatusCode: 400})

	// Mismatched probeID must NOT release the active probe.
	assert.False(t, ReleaseHalfOpenProbeWithID(1, "gpt-4o", probeID1+999))
	cWrongID, _ := gin.CreateTestContext(httptest.NewRecorder())
	cWrongID.Set(ginKeySmartRouteDecision, smartRouteTagHalfOpenProbe)
	cWrongID.Set(ginKeySmartRouteProbeID, probeID1+999)
	assert.False(t, ReleaseHalfOpenProbeForContext(cWrongID, 1, "gpt-4o"))

	// Probe is still active, so another selection routes to ch2 rather than re-probing ch1.
	nextCh, _, nextProbe := SelectSmartChannelWithProbe(candidates, "gpt-4o")
	require.NotNil(t, nextCh)
	assert.Equal(t, 2, nextCh.Id)
	assert.Zero(t, nextProbe)

	// Matching owner context releases probeID1 cleanly.
	cOwner, _ := gin.CreateTestContext(httptest.NewRecorder())
	cOwner.Set(ginKeySmartRouteDecision, smartRouteTagHalfOpenProbe)
	cOwner.Set(ginKeySmartRouteProbeID, probeID1)
	assert.True(t, ReleaseHalfOpenProbeForContext(cOwner, 1, "gpt-4o"))

	// Next selection claims a new monotonic probeID2 > probeID1.
	reprobed, tag2, probeID2 := SelectSmartChannelWithProbe(candidates, "gpt-4o")
	require.NotNil(t, reprobed)
	assert.Equal(t, 1, reprobed.Id)
	assert.Equal(t, smartRouteTagHalfOpenProbe, tag2)
	assert.Greater(t, probeID2, probeID1)

	// Stale owner context cannot release probeID2.
	assert.False(t, ReleaseHalfOpenProbeForContext(cOwner, 1, "gpt-4o"))
	assert.False(t, ReleaseHalfOpenProbeWithID(1, "gpt-4o", probeID1))
}

func TestSmartRouterProbeReleaseOnSuccessReselectionAndFilterRejection(t *testing.T) {
	db := setupVolcAssetTestDB(t)
	now := setupSmartRouterTest(t, operation_setting.SmartRoutingSetting{
		Strategy:              operation_setting.SmartRoutingStrategyWeightedRandom,
		CircuitBreakerEnabled: true,
		FailureThreshold:      1,
		BaseCooldownSeconds:   10,
		MaxCooldownSeconds:    60,
		EwmaAlpha:             0.2,
		MinExploreFloor:       0.05,
		DegradedSuccessRate:   0.5,
	})

	const modelName = "probe-lifecycle-model"
	seedVolcAssetChannel(t, db, 601, "default", modelName, 100, nil)
	seedVolcAssetChannel(t, db, 602, "default", modelName, 100, nil)

	newCtx := func() *gin.Context {
		gin.SetMode(gin.TestMode)
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		common.SetContextKey(c, constant.ContextKeyUsingGroup, "default")
		common.SetContextKey(c, constant.ContextKeyUserGroup, "default")
		return c
	}

	// 1. RecordRouteSuccessForContext clears context probe lease and closes circuit.
	RecordRouteFailure(601, modelName, &types.NewAPIError{StatusCode: http.StatusServiceUnavailable})
	*now = now.Add(10 * time.Second)

	c1 := newCtx()
	ch, _, err := CacheGetRandomSatisfiedChannel(&RetryParam{Ctx: c1, TokenGroup: "default", ModelName: modelName})
	require.NoError(t, err)
	require.NotNil(t, ch)
	assert.Equal(t, 601, ch.Id)
	assert.Equal(t, smartRouteTagHalfOpenProbe, c1.GetString(ginKeySmartRouteDecision))

	// Wrong channelID must not clobber c1's active probe lease.
	assert.False(t, ReleaseHalfOpenProbeForContext(c1, 602, modelName))

	RecordRouteSuccessForContext(c1, 601, modelName, 100, 40)
	assert.Zero(t, c1.GetUint64(ginKeySmartRouteProbeID))
	assert.False(t, ReleasePendingHalfOpenProbeForContext(c1))

	// 2. Re-selection on the same context releases any prior unsettled probe before overwriting probeID.
	RecordRouteFailure(601, modelName, &types.NewAPIError{StatusCode: http.StatusServiceUnavailable})
	*now = now.Add(10 * time.Second)

	c2 := newCtx()
	ch1, _, selErr := SelectChannelForRequest(c2, modelName, &RetryParam{Ctx: c2, TokenGroup: "default", ModelName: modelName})
	require.Nil(t, selErr)
	require.NotNil(t, ch1)
	assert.Equal(t, 601, ch1.Id)

	// Re-selecting with a pin to 602 must release the unsettled probe on 601 immediately.
	GetChannelConstraints(c2).AddPin(taskdto.ChannelPin{
		ChannelId: 602,
		Source:    taskdto.PinSourceToken,
		Rank:      taskdto.PinRankToken,
		RetryMode: taskdto.PinRetrySingleAttempt,
	})
	ch2, _, selErr2 := SelectChannelForRequest(c2, modelName, &RetryParam{Ctx: c2, TokenGroup: "default", ModelName: modelName})
	require.Nil(t, selErr2)
	require.NotNil(t, ch2)
	assert.Equal(t, 602, ch2.Id)

	// Another request can immediately probe 601 because c2 released 601's probe on re-selection.
	c3 := newCtx()
	ch3, _, selErr3 := SelectChannelForRequest(c3, modelName, &RetryParam{Ctx: c3, TokenGroup: "default", ModelName: modelName})
	require.Nil(t, selErr3)
	require.NotNil(t, ch3)
	assert.Equal(t, 601, ch3.Id)
	assert.Equal(t, smartRouteTagHalfOpenProbe, c3.GetString(ginKeySmartRouteDecision))
	assert.True(t, ReleasePendingHalfOpenProbeForContext(c3))

	// 3. ChannelSatisfiesFilters rejection in SelectChannelForRequest releases any claimed probe.
	cFilter := newCtx()
	// FilterTaskPluginIdentity with non-matching key rejects normal channels after selection.
	GetChannelConstraints(cFilter).AddFilter(taskdto.ChannelFilter{
		Kind:          taskdto.FilterTaskPluginIdentity,
		TaskPluginKey: "non-existent-plugin",
	})
	_, _, filterErr := SelectChannelForRequest(cFilter, modelName, &RetryParam{Ctx: cFilter, TokenGroup: "default", ModelName: modelName})
	require.NotNil(t, filterErr)

	// Channel 601 remains immediately probeable.
	c4 := newCtx()
	ch4, _, selErr4 := SelectChannelForRequest(c4, modelName, &RetryParam{Ctx: c4, TokenGroup: "default", ModelName: modelName})
	require.Nil(t, selErr4)
	require.NotNil(t, ch4)
	assert.Equal(t, 601, ch4.Id)
	assert.Equal(t, smartRouteTagHalfOpenProbe, c4.GetString(ginKeySmartRouteDecision))
	assert.True(t, ReleasePendingHalfOpenProbeForContext(c4))

	// 4. RecordRouteSuccessForContext and RecordRouteFailureForContext release any pending half-open probe
	// lease on c whose metric key differs from the recorded (channelID, modelName).
	for _, mode := range []string{"success", "penalizable_failure", "client_failure"} {
		t.Run("mismatched_lease_"+mode, func(t *testing.T) {
			cLease := newCtx()
			chClaimed, _, claimErr := SelectChannelForRequest(cLease, modelName, &RetryParam{Ctx: cLease, TokenGroup: "default", ModelName: modelName})
			require.Nil(t, claimErr)
			require.NotNil(t, chClaimed)
			assert.Equal(t, 601, chClaimed.Id)
			assert.Equal(t, smartRouteTagHalfOpenProbe, cLease.GetString(ginKeySmartRouteDecision))

			switch mode {
			case "success":
				RecordRouteSuccessForContext(cLease, 602, "other-model", 50, 20)
			case "penalizable_failure":
				RecordRouteFailureForContext(cLease, 602, "other-model", &types.NewAPIError{StatusCode: http.StatusBadGateway})
			case "client_failure":
				RecordRouteFailureForContext(cLease, 602, "other-model", &types.NewAPIError{StatusCode: http.StatusBadRequest})
			}

			// The mismatched pending probe on (601, modelName) was released, so a new request immediately claims half_open_probe on 601.
			cVerify := newCtx()
			chVerify, _, verifyErr := SelectChannelForRequest(cVerify, modelName, &RetryParam{Ctx: cVerify, TokenGroup: "default", ModelName: modelName})
			require.Nil(t, verifyErr)
			require.NotNil(t, chVerify)
			assert.Equal(t, 601, chVerify.Id)
			assert.Equal(t, smartRouteTagHalfOpenProbe, cVerify.GetString(ginKeySmartRouteDecision))
			assert.True(t, ReleasePendingHalfOpenProbeForContext(cVerify))
		})
	}
}

func TestCircuitBreakerTierDescentFromLowerTierDoesNotJumpUpToTier0(t *testing.T) {
	db := setupVolcAssetTestDB(t)
	_ = setupSmartRouterTest(t, operation_setting.SmartRoutingSetting{
		Strategy:              operation_setting.SmartRoutingStrategyWeightedRandom,
		CircuitBreakerEnabled: true,
		ExcludeFailedChannels: false,
		FailureThreshold:      1,
		BaseCooldownSeconds:   60,
		MaxCooldownSeconds:    300,
		EwmaAlpha:             0.2,
		MinExploreFloor:       0.05,
		DegradedSuccessRate:   0.5,
	})

	const modelName = "cb-tier-descent-model"
	// Tier 0 (priority=100, healthy), Tier 1 (priority=50, circuit open), Tier 2 (priority=10, healthy)
	seedVolcAssetChannel(t, db, 701, "default", modelName, 100, nil)
	seedVolcAssetChannel(t, db, 702, "default", modelName, 50, nil)
	seedVolcAssetChannel(t, db, 703, "default", modelName, 10, nil)

	// Open Tier 1 channel 702.
	RecordRouteFailure(702, modelName, &types.NewAPIError{StatusCode: http.StatusServiceUnavailable})

	// Retry attempt 1 (priorityRetry=1, baseExcludeIDs=nil because ExcludeFailedChannels=false):
	// Tier 1 is open (fail_open) -> must descend strictly DOWN to Tier 2 (703), NOT jump UP to Tier 0 (701).
	ch, decision, _, err := selectChannelWithCircuitBreakerDescent("default", modelName, 1, nil, nil)
	require.NoError(t, err)
	require.NotNil(t, ch)
	assert.Equal(t, 703, ch.Id)
	assert.NotEqual(t, smartRouteTagFailOpen, decision)

	// If Tier 2 is also open, descent exhausts lower tiers and falls back to Tier 1 fail_open (702),
	// still never jumping UP to Tier 0 (701).
	RecordRouteFailure(703, modelName, &types.NewAPIError{StatusCode: http.StatusServiceUnavailable})
	chFallback, decisionFallback, _, err := selectChannelWithCircuitBreakerDescent("default", modelName, 1, nil, nil)
	require.NoError(t, err)
	require.NotNil(t, chFallback)
	assert.Equal(t, 702, chFallback.Id)
	assert.Equal(t, smartRouteTagFailOpen, decisionFallback)
}
