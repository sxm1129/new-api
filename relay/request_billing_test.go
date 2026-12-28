package relay

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	hosttypes "github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A stream the upstream ends without a single event is refunded only on a
// channel that does not charge such failures, and it is logged even with
// error logs off.
func TestWaiveEmptyStreamFailure(t *testing.T) {
	require.NoError(t, i18n.Init())
	database := setupRelayChannelDB(t)
	require.NoError(t, database.AutoMigrate(&model.Log{}, &model.User{}))
	previousLogDB, previousRedis := model.LOG_DB, common.RedisEnabled
	previousErrorLog, previousTimeout := constant.ErrorLogEnabled, constant.StreamingTimeout
	model.LOG_DB, common.RedisEnabled = database, false
	constant.ErrorLogEnabled, constant.StreamingTimeout = false, 30
	t.Cleanup(func() {
		model.LOG_DB, common.RedisEnabled = previousLogDB, previousRedis
		constant.ErrorLogEnabled, constant.StreamingTimeout = previousErrorLog, previousTimeout
	})

	stream := func(body string, noCharge bool) (*gin.Context, *relaycommon.RelayInfo) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		info := &relaycommon.RelayInfo{IsStream: true, DisablePing: true, ChannelMeta: &relaycommon.ChannelMeta{}}
		info.ChannelSetting.NoChargeEmptyFailure = noCharge
		helper.StreamScannerHandler(c, &http.Response{Body: io.NopCloser(strings.NewReader(body))}, info, func(string, *helper.StreamResult) {})
		return c, info
	}

	t.Run("no-charge channel fails with the upstream message and logs it", func(t *testing.T) {
		c, info := stream(`{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`+"\n", true)

		apiErr := WaiveEmptyStreamFailure(c, info)

		require.NotNil(t, apiErr)
		assert.Equal(t, http.StatusBadGateway, apiErr.StatusCode)
		assert.Equal(t, types.ErrorCodeEmptyResponse, apiErr.GetErrorCode())
		assert.Contains(t, apiErr.Error(), "Overloaded")
		assert.False(t, types.IsSkipRetryError(apiErr), "nothing reached the client, so another channel may answer")
		service.RecordRelayErrorLog(c, 1, apiErr, info)
		var log model.Log
		require.NoError(t, database.Where("type = ?", model.LogTypeError).Last(&log).Error)
		var other map[string]any
		require.NoError(t, common.UnmarshalJsonStr(log.Other, &other))
		assert.Equal(t, true, other["empty_failure"])
	})

	t.Run("charging channel settles as before with the log marked", func(t *testing.T) {
		c, info := stream("", false)

		assert.Nil(t, WaiveEmptyStreamFailure(c, info))
		other := service.GenerateTextOtherInfo(c, info, 1, 1, 1, 0, 0, 0, 1).Snapshot()
		assert.Equal(t, true, other["empty_failure"])
		assert.Equal(t, "error", other["stream_status"].(map[string]any)["status"])
	})

	t.Run("stream with an event is charged", func(t *testing.T) {
		c, info := stream("data: {\"type\":\"message_start\"}\n", true)

		assert.Nil(t, WaiveEmptyStreamFailure(c, info))
	})

	t.Run("final chunk already sent to the client stops retries", func(t *testing.T) {
		c, info := stream("", true)
		helper.Done(c)

		apiErr := WaiveEmptyStreamFailure(c, info)

		require.NotNil(t, apiErr)
		assert.True(t, types.IsSkipRetryError(apiErr))
	})
}

func TestPrepareRequestBillingCappedMultiSubAndOverflow(t *testing.T) {
	require.NoError(t, i18n.Init())
	database := setupRelayChannelDB(t)
	require.NoError(t, database.AutoMigrate(&model.User{}, &model.Token{}, &model.SubscriptionPlan{}, &model.UserSubscription{}, &model.SubscriptionPreConsumeRecord{}))
	prevRedis, prevCount := common.RedisEnabled, constant.CountToken
	prevRatios := ratio_setting.ModelRatio2JSONString()
	prevPrices := ratio_setting.ModelPrice2JSONString()
	prevGroupRatios := ratio_setting.GroupRatio2JSONString()
	common.RedisEnabled, constant.CountToken = false, false
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
		"group_ratio_setting.group_ratio": `{"default":1}`,
	}))
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{"gpt-4o":1,"tts-1":1}`))
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{}`))
	t.Cleanup(func() {
		common.RedisEnabled, constant.CountToken = prevRedis, prevCount
		_ = config.GlobalConfig.LoadFromDB(map[string]string{
			"group_ratio_setting.group_ratio": prevGroupRatios,
		})
		_ = ratio_setting.UpdateModelRatioByJSONString(prevRatios)
		_ = ratio_setting.UpdateModelPriceByJSONString(prevPrices)
	})

	now := model.GetDBTimestamp()
	seedUserAndToken := func(id, quota int) string {
		user := &model.User{Id: id, Username: "cap_" + common.GetRandomString(4), Password: "pw", Group: "default", AffCode: "aff_" + common.GetRandomString(8), Quota: quota, Status: common.UserStatusEnabled}
		require.NoError(t, database.Create(user).Error)
		key := "sk-cap-" + common.GetRandomString(8)
		tok := &model.Token{Id: id, UserId: id, Key: key, Name: "tok", Status: common.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: 1_000_000_000}
		require.NoError(t, database.Create(tok).Error)
		return key
	}
	seedSub := func(userID int, total, used int64, allowOverflow bool, endOffset time.Duration) *model.UserSubscription {
		plan := &model.SubscriptionPlan{Title: "P", DurationUnit: model.SubscriptionDurationDay, DurationValue: 1, TotalAmount: total, AllowWalletOverflow: common.GetPointer(allowOverflow), Enabled: true}
		require.NoError(t, database.Create(plan).Error)
		sub := &model.UserSubscription{UserId: userID, PlanId: plan.Id, AmountTotal: total, AmountUsed: used, StartTime: now - 10, EndTime: now + int64(endOffset.Seconds()), Status: "active", AllowWalletOverflow: allowOverflow}
		require.NoError(t, database.Create(sub).Error)
		return sub
	}

	t.Run("switches_to_sub_b_without_double_reserving", func(t *testing.T) {
		key := seedUserAndToken(801, 0)
		subA := seedSub(801, 100, 99, true, time.Hour)
		subB := seedSub(801, 10_000_000, 0, true, 2*time.Hour)

		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		maxTok := uint(100)
		req := &dto.GeneralOpenAIRequest{Model: "gpt-4o", MaxCompletionTokens: &maxTok}
		info := &relaycommon.RelayInfo{
			RequestId:       "req-prep-cap-switch",
			UserId:          801,
			TokenId:         801,
			TokenKey:        key,
			UserGroup:       "default",
			UsingGroup:      "default",
			OriginModelName: "gpt-4o",
			RelayFormat:     types.RelayFormatOpenAI,
			Request:         req,
			UserSetting:     dto.UserSetting{BillingPreference: "subscription_first", QuotaWarningEnabled: common.GetPointer(false)},
		}

		apiErr := PrepareRequestBilling(c, info)
		require.Nil(t, apiErr)
		assert.Equal(t, service.BillingSourceSubscription, info.BillingSource)
		assert.Equal(t, subB.Id, info.SubscriptionId)

		var gotA, gotB model.UserSubscription
		require.NoError(t, database.First(&gotA, subA.Id).Error)
		require.NoError(t, database.First(&gotB, subB.Id).Error)
		assert.Equal(t, int64(99), gotA.AmountUsed)
		assert.Equal(t, int64(info.Billing.GetPreConsumedQuota()), gotB.AmountUsed, "no double-reserve across PrepareRequestBilling + ReserveSelectedGroupCompletion")
		assert.Greater(t, gotB.AmountUsed, int64(1))
	})

	t.Run("unbounded_audio_falls_back_to_wallet_when_overflow_allowed", func(t *testing.T) {
		key := seedUserAndToken(802, 500_000)
		subA := seedSub(802, 100_000, 0, true, time.Hour)

		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/audio/speech", nil)
		info := &relaycommon.RelayInfo{
			RequestId:       "req-prep-cap-audio",
			UserId:          802,
			TokenId:         802,
			TokenKey:        key,
			UserGroup:       "default",
			UsingGroup:      "default",
			OriginModelName: "tts-1",
			RelayFormat:     types.RelayFormatOpenAIAudio,
			Request:         &dto.AudioRequest{Model: "tts-1", Input: "hello"},
			UserSetting:     dto.UserSetting{BillingPreference: "subscription_first", QuotaWarningEnabled: common.GetPointer(false)},
		}

		apiErr := PrepareRequestBilling(c, info)
		require.Nil(t, apiErr)
		assert.Equal(t, service.BillingSourceWallet, info.BillingSource)
		var gotA model.UserSubscription
		require.NoError(t, database.First(&gotA, subA.Id).Error)
		assert.Zero(t, gotA.AmountUsed)
	})

	t.Run("route_level_passthrough_before_init_channel_meta_falls_back_to_wallet", func(t *testing.T) {
		key := seedUserAndToken(803, 500_000)
		subA := seedSub(803, 100_000, 0, true, time.Hour)

		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		common.SetContextKey(c, constant.ContextKeyChannelType, constant.ChannelTypeAdvancedCustom)
		common.SetContextKey(c, constant.ContextKeyChannelOtherSetting, dto.ChannelOtherSettings{
			AdvancedCustom: &dto.AdvancedCustomConfig{
				Routes: []dto.AdvancedCustomRoute{
					{IncomingPath: "/v1/chat/completions", Models: []string{"gpt-4o"}, PassThroughBodyEnabled: true},
				},
			},
		})
		info := &relaycommon.RelayInfo{
			RequestId:       "req-prep-cap-route-pt",
			UserId:          803,
			TokenId:         803,
			TokenKey:        key,
			UserGroup:       "default",
			UsingGroup:      "default",
			OriginModelName: "gpt-4o",
			RelayFormat:     types.RelayFormatOpenAI,
			Request:         &dto.GeneralOpenAIRequest{Model: "gpt-4o"},
			UserSetting:     dto.UserSetting{BillingPreference: "subscription_first", QuotaWarningEnabled: common.GetPointer(false)},
		}

		apiErr := PrepareRequestBilling(c, info)
		require.Nil(t, apiErr)
		assert.Equal(t, service.BillingSourceWallet, info.BillingSource)
		var gotA model.UserSubscription
		require.NoError(t, database.First(&gotA, subA.Id).Error)
		assert.Zero(t, gotA.AmountUsed)
	})

	t.Run("free_to_paid_selected_group_applies_capped_policy", func(t *testing.T) {
		key := seedUserAndToken(804, 0)
		subA := seedSub(804, 100, 99, true, time.Hour)
		subB := seedSub(804, 10_000_000, 0, true, 2*time.Hour)

		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		maxTok := uint(100)
		info := &relaycommon.RelayInfo{
			RequestId:       "req-prep-cap-free-to-paid",
			UserId:          804,
			TokenId:         804,
			TokenKey:        key,
			UserGroup:       "default",
			UsingGroup:      "default",
			OriginModelName: "gpt-4o",
			RelayFormat:     types.RelayFormatOpenAI,
			Request:         &dto.GeneralOpenAIRequest{Model: "gpt-4o", MaxCompletionTokens: &maxTok},
			UserSetting:     dto.UserSetting{BillingPreference: "subscription_first", QuotaWarningEnabled: common.GetPointer(false)},
		}
		info.SetEstimatePromptTokens(10)
		info.PriceData = hosttypes.PriceData{
			ModelRatio:     1,
			FreeModel:      true,
			GroupRatioInfo: hosttypes.GroupRatioInfo{GroupRatio: 1},
		}

		apiErr := PrepareSelectedGroupBilling(c, info)
		require.Nil(t, apiErr)
		assert.Equal(t, service.BillingSourceSubscription, info.BillingSource)
		assert.Equal(t, subB.Id, info.SubscriptionId)
		var gotA, gotB model.UserSubscription
		require.NoError(t, database.First(&gotA, subA.Id).Error)
		require.NoError(t, database.First(&gotB, subB.Id).Error)
		assert.Equal(t, int64(99), gotA.AmountUsed)
		assert.Equal(t, int64(info.Billing.GetPreConsumedQuota()), gotB.AmountUsed)
	})
}
