package controller

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func setupChannelRoutingTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	gin.SetMode(gin.TestMode)
	require.NoError(t, i18n.Init())

	originalDB := model.DB
	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.Channel{}, &model.Ability{}))

	model.DB = db
	t.Cleanup(func() {
		model.DB = originalDB
		if sqlDB, closeErr := db.DB(); closeErr == nil {
			_ = sqlDB.Close()
		}
	})
	return db
}

func seedRoutingTestChannel(t *testing.T, db *gorm.DB, ch model.Channel) {
	t.Helper()
	require.NoError(t, db.Create(&ch).Error)
}

func TestChannelTagModeUntaggedAndSearchPagination(t *testing.T) {
	db := setupChannelRoutingTestDB(t)

	tagA := "360商中"
	tagB := "鲸彩"
	p700 := int64(700)
	p650 := int64(650)
	p200 := int64(200)
	w100 := uint(100)

	seedRoutingTestChannel(t, db, model.Channel{
		Id:       1,
		Name:     "360商中-文本低价档",
		Tag:      &tagA,
		Type:     constant.ChannelTypeNewAPI,
		Status:   common.ChannelStatusEnabled,
		Key:      "sk-secret-1",
		Models:   "deepseek-v4-flash",
		Group:    "default",
		Priority: &p700,
		Weight:   &w100,
	})
	seedRoutingTestChannel(t, db, model.Channel{
		Id:       2,
		Name:     "360商中-文本高价档",
		Tag:      &tagA,
		Type:     constant.ChannelTypeNewAPI,
		Status:   common.ChannelStatusEnabled,
		Key:      "sk-secret-2",
		Models:   "claude-opus-4.8",
		Group:    "default",
		Priority: &p200,
		Weight:   &w100,
	})
	seedRoutingTestChannel(t, db, model.Channel{
		Id:       3,
		Name:     "鲸彩-Claude专线",
		Tag:      &tagB,
		Type:     constant.ChannelTypeNewAPI,
		Status:   common.ChannelStatusEnabled,
		Key:      "sk-secret-3",
		Models:   "claude-opus-4.8",
		Group:    "default",
		Priority: &p650,
		Weight:   &w100,
	})
	seedRoutingTestChannel(t, db, model.Channel{
		Id:       4,
		Name:     "手工测试渠道-无标签",
		Type:     constant.ChannelTypeOpenAI,
		Status:   common.ChannelStatusEnabled,
		Key:      "sk-secret-4",
		Models:   "gpt-5.2",
		Group:    "default",
		Priority: &p200,
		Weight:   &w100,
	})

	router := gin.New()
	router.GET("/api/channel/", GetAllChannels)
	router.GET("/api/channel/search", SearchChannels)

	// 1. include_untagged=true returns both tagged groups and the untagged group at the end.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/channel/?tag_mode=true&include_untagged=true&p=1&page_size=20", nil)
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.NotContains(t, rec.Body.String(), "sk-secret-")

	var listResp struct {
		Success bool `json:"success"`
		Data    struct {
			Total int             `json:"total"`
			Items []model.Channel `json:"items"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &listResp))
	assert.True(t, listResp.Success)
	assert.Equal(t, 3, listResp.Data.Total)
	require.Len(t, listResp.Data.Items, 4)
	assert.Equal(t, 4, listResp.Data.Items[3].Id)

	// 2. include_untagged=false preserves legacy behavior (only tagged groups).
	recLegacy := httptest.NewRecorder()
	reqLegacy := httptest.NewRequest(http.MethodGet, "/api/channel/?tag_mode=true&p=1&page_size=20", nil)
	router.ServeHTTP(recLegacy, reqLegacy)
	require.Equal(t, http.StatusOK, recLegacy.Code)
	var legacyResp struct {
		Data struct {
			Total int             `json:"total"`
			Items []model.Channel `json:"items"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recLegacy.Body.Bytes(), &legacyResp))
	assert.Equal(t, 2, legacyResp.Data.Total)
	assert.Len(t, legacyResp.Data.Items, 3)

	// 3. Search by Chinese tag + model returns ONLY matching sub-channels and paginates by tag group.
	recSearch := httptest.NewRecorder()
	reqSearch := httptest.NewRequest(http.MethodGet, "/api/channel/search?tag_mode=true&include_untagged=true&model=claude-opus-4.8&p=1&page_size=1", nil)
	router.ServeHTTP(recSearch, reqSearch)
	require.Equal(t, http.StatusOK, recSearch.Code)
	var searchResp struct {
		Data struct {
			Total int             `json:"total"`
			Items []model.Channel `json:"items"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recSearch.Body.Bytes(), &searchResp))
	assert.Equal(t, 2, searchResp.Data.Total)
	require.Len(t, searchResp.Data.Items, 1)
	assert.Equal(t, 2, searchResp.Data.Items[0].Id)

	// 4. Search keyword matches Chinese tag directly.
	recTagKW := httptest.NewRecorder()
	reqTagKW := httptest.NewRequest(http.MethodGet, "/api/channel/search?tag_mode=true&include_untagged=true&keyword=%E9%B2%B8%E5%BD%A9&p=1&page_size=20", nil)
	router.ServeHTTP(recTagKW, reqTagKW)
	require.Equal(t, http.StatusOK, recTagKW.Code)
	var kwResp struct {
		Data struct {
			Total int             `json:"total"`
			Items []model.Channel `json:"items"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recTagKW.Body.Bytes(), &kwResp))
	assert.Equal(t, 1, kwResp.Data.Total)
	require.Len(t, kwResp.Data.Items, 1)
	assert.Equal(t, "鲸彩-Claude专线", kwResp.Data.Items[0].Name)

	// 5. Extreme page values must never cause int-overflow slice panics, and huge page_size is capped.
	for _, target := range []string{
		"/api/channel/search?p=9223372036854775807&page_size=20",
		"/api/channel/search?tag_mode=true&include_untagged=true&p=9223372036854775807&page_size=20",
		"/api/channel/search?p=1&page_size=999999",
	} {
		recOverflow := httptest.NewRecorder()
		reqOverflow := httptest.NewRequest(http.MethodGet, target, nil)
		router.ServeHTTP(recOverflow, reqOverflow)
		require.Equal(t, http.StatusOK, recOverflow.Code, target)
	}
}

func TestChannelModelRoutingTiersMappingAndFiltering(t *testing.T) {
	db := setupChannelRoutingTestDB(t)
	routingSetting := operation_setting.GetSmartRoutingSetting()
	origStrategy := routingSetting.Strategy
	routingSetting.Strategy = operation_setting.SmartRoutingStrategyCostFirst
	t.Cleanup(func() {
		routingSetting.Strategy = origStrategy
	})

	tagJC := "鲸彩"
	tag360 := "360商中"
	tagCC := "芯化和云海外"
	p650 := int64(650)
	p250 := int64(250)
	p200 := int64(200)
	w100 := uint(100)
	w200 := uint(200)
	s039 := `{"cost_multiplier":0.39}`
	s078 := `{"cost_multiplier":0.78}`
	s084 := `{"cost_multiplier":0.84}`
	s050 := `{"cost_multiplier":0.50,"task_plugin_key":"qihu360-media"}`
	mapping := `{"claude-opus-4.8":"claude-opus-4-6-20260205"}`

	seedRoutingTestChannel(t, db, model.Channel{
		Id:           10,
		Name:         "鲸彩-Claude专线",
		Tag:          &tagJC,
		Type:         constant.ChannelTypeNewAPI,
		Status:       common.ChannelStatusEnabled,
		Key:          "sk-top-secret-jc",
		Models:       "claude-opus-4.8,claude-sonnet-4.6",
		ModelMapping: &mapping,
		Group:        "default,authorized",
		Priority:     &p650,
		Weight:       &w100,
		Setting:      &s039,
	})
	// Co-primary at same priority 650 for claude-sonnet-4.6 with higher cost -> lower estimated share.
	seedRoutingTestChannel(t, db, model.Channel{
		Id:       11,
		Name:     "360商中-文本高价档",
		Tag:      &tag360,
		Type:     constant.ChannelTypeNewAPI,
		Status:   common.ChannelStatusEnabled,
		Key:      "sk-top-secret-360",
		Models:   "claude-opus-4.8",
		Group:    "default",
		Priority: &p250,
		Weight:   &w100,
		Setting:  &s078,
	})
	seedRoutingTestChannel(t, db, model.Channel{
		Id:       12,
		Name:     "芯化和云海外-Claude档",
		Tag:      &tagCC,
		Type:     constant.ChannelTypeNewAPI,
		Status:   common.ChannelStatusEnabled,
		Key:      "sk-top-secret-cc",
		Models:   "claude-opus-4.8,claude-sonnet-4.6",
		Group:    "default",
		Priority: &p650,
		Weight:   &w200,
		Setting:  &s084,
	})
	seedRoutingTestChannel(t, db, model.Channel{
		Id:        13,
		Name:      "鲸彩-Gemini专线",
		Tag:       &tagJC,
		Type:      constant.ChannelTypeOpenAI,
		Status:    common.ChannelStatusAutoDisabled,
		Key:       "sk-top-secret-gem",
		Models:    "gemini-2.5-pro",
		Group:     "default",
		Priority:  &p650,
		Weight:    &w100,
		Setting:   &s039,
		OtherInfo: `{"status_reason":"upstream 503 no stock"}`,
	})
	seedRoutingTestChannel(t, db, model.Channel{
		Id:       14,
		Name:     "360商中-媒体低价档",
		Tag:      &tag360,
		Type:     constant.ChannelTypeTaskPlugin,
		Status:   common.ChannelStatusEnabled,
		Key:      "sk-top-secret-media",
		Models:   "gpt-image-2",
		Group:    "internal",
		Priority: &p200,
		Weight:   &w100,
		Setting:  &s050,
	})

	router := gin.New()
	router.GET("/api/channel/model-routing", GetChannelModelRouting)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/channel/model-routing", nil)
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.NotContains(t, rec.Body.String(), "sk-top-secret-")

	var resp struct {
		Success bool `json:"success"`
		Data    struct {
			Summary ModelRoutingSummary `json:"summary"`
			Items   []ModelRoutingItem  `json:"items"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &resp))
	assert.True(t, resp.Success)
	assert.Equal(t, 4, resp.Data.Summary.TotalModels)
	assert.Equal(t, 3, resp.Data.Summary.ActiveModels)
	assert.Equal(t, 1, resp.Data.Summary.SinglePointModels)
	assert.Equal(t, 1, resp.Data.Summary.DisabledOnlyModels)

	byModel := make(map[string]ModelRoutingItem, len(resp.Data.Items))
	for _, item := range resp.Data.Items {
		byModel[item.Model] = item
	}

	opus := byModel["claude-opus-4.8"]
	require.Len(t, opus.Channels, 3)
	// Channels 10 (p650, k=0.39) and 12 (p650, k=0.84) share priority 650 -> co_primary!
	assert.Equal(t, 10, opus.Channels[0].ID)
	assert.Equal(t, "co_primary", opus.Channels[0].TierRole)
	assert.Equal(t, "claude-opus-4-6-20260205", opus.Channels[0].UpstreamModel)
	assert.Equal(t, 12, opus.Channels[1].ID)
	assert.Equal(t, "co_primary", opus.Channels[1].TierRole)
	assert.Greater(t, opus.Channels[0].EstimatedShare, 0.5)
	assert.InDelta(t, 1.0, opus.Channels[0].EstimatedShare+opus.Channels[1].EstimatedShare, 0.001)
	// Channel 11 (p250) is tier_rank 2 -> backup!
	assert.Equal(t, 11, opus.Channels[2].ID)
	assert.Equal(t, "backup", opus.Channels[2].TierRole)
	assert.Equal(t, 2, opus.Channels[2].TierRank)

	gem := byModel["gemini-2.5-pro"]
	require.Len(t, gem.Channels, 1)
	assert.Equal(t, "disabled", gem.Channels[0].TierRole)
	assert.Equal(t, "upstream 503 no stock", gem.Channels[0].StatusReason)

	img := byModel["gpt-image-2"]
	require.Len(t, img.Channels, 1)
	assert.Equal(t, "primary", img.Channels[0].TierRole)
	assert.Equal(t, "qihu360-media", img.Channels[0].TaskPluginKey)

	// single_point_only=true returns only gpt-image-2 while keeping summary accurate.
	recSingle := httptest.NewRecorder()
	reqSingle := httptest.NewRequest(http.MethodGet, "/api/channel/model-routing?single_point_only=true", nil)
	router.ServeHTTP(recSingle, reqSingle)
	require.Equal(t, http.StatusOK, recSingle.Code)
	var singleResp struct {
		Data struct {
			Summary ModelRoutingSummary `json:"summary"`
			Items   []ModelRoutingItem  `json:"items"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recSingle.Body.Bytes(), &singleResp))
	assert.Equal(t, 1, singleResp.Data.Summary.SinglePointModels)
	require.Len(t, singleResp.Data.Items, 1)
	assert.Equal(t, "gpt-image-2", singleResp.Data.Items[0].Model)

	// status=enabled filters items to active models/channels while keeping summary pre-statusFilter accurate.
	recEnabled := httptest.NewRecorder()
	reqEnabled := httptest.NewRequest(http.MethodGet, "/api/channel/model-routing?status=enabled", nil)
	router.ServeHTTP(recEnabled, reqEnabled)
	require.Equal(t, http.StatusOK, recEnabled.Code)
	var enabledResp struct {
		Data struct {
			Summary ModelRoutingSummary `json:"summary"`
			Items   []ModelRoutingItem  `json:"items"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recEnabled.Body.Bytes(), &enabledResp))
	assert.Equal(t, 4, enabledResp.Data.Summary.TotalModels)
	assert.Equal(t, 3, enabledResp.Data.Summary.ActiveModels)
	assert.Equal(t, 1, enabledResp.Data.Summary.SinglePointModels)
	assert.Equal(t, 1, enabledResp.Data.Summary.DisabledOnlyModels)
	assert.Len(t, enabledResp.Data.Items, 3)

	// Under weighted_random, estimated_share is weight-proportional rather than divided by cost_multiplier.
	routingSetting.Strategy = operation_setting.SmartRoutingStrategyWeightedRandom
	recWeighted := httptest.NewRecorder()
	reqWeighted := httptest.NewRequest(http.MethodGet, "/api/channel/model-routing", nil)
	router.ServeHTTP(recWeighted, reqWeighted)
	require.Equal(t, http.StatusOK, recWeighted.Code)
	var weightedResp struct {
		Data struct {
			Items []ModelRoutingItem `json:"items"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recWeighted.Body.Bytes(), &weightedResp))
	var opusWeighted ModelRoutingItem
	for _, item := range weightedResp.Data.Items {
		if item.Model == "claude-opus-4.8" {
			opusWeighted = item
			break
		}
	}
	require.Len(t, opusWeighted.Channels, 3)
	// Channel 12 (w=200) sorts ahead of channel 10 (w=100) with ~66.67% vs ~33.33% share.
	assert.Equal(t, 12, opusWeighted.Channels[0].ID)
	assert.InDelta(t, 0.6667, opusWeighted.Channels[0].EstimatedShare, 0.001)
	assert.Equal(t, 10, opusWeighted.Channels[1].ID)
	assert.InDelta(t, 0.3333, opusWeighted.Channels[1].EstimatedShare, 0.001)

	// Disjoint groups under empty group filter do not collapse into misleading cross-group tiers.
	p900 := int64(900)
	seedRoutingTestChannel(t, db, model.Channel{
		Id:       15,
		Name:     "VIP-Only-Claude",
		Type:     constant.ChannelTypeOpenAI,
		Status:   common.ChannelStatusEnabled,
		Key:      "sk-top-secret-vip",
		Models:   "claude-opus-4.8",
		Group:    "vip",
		Priority: &p900,
		Weight:   &w100,
	})
	recDisjoint := httptest.NewRecorder()
	reqDisjoint := httptest.NewRequest(http.MethodGet, "/api/channel/model-routing", nil)
	router.ServeHTTP(recDisjoint, reqDisjoint)
	require.Equal(t, http.StatusOK, recDisjoint.Code)
	var disjointResp struct {
		Data struct {
			Items []ModelRoutingItem `json:"items"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recDisjoint.Body.Bytes(), &disjointResp))
	var opusDisjoint ModelRoutingItem
	for _, item := range disjointResp.Data.Items {
		if item.Model == "claude-opus-4.8" {
			opusDisjoint = item
			break
		}
	}
	require.Len(t, opusDisjoint.Channels, 4)
	byID := make(map[int]ModelRoutingChannel, len(opusDisjoint.Channels))
	for _, ch := range opusDisjoint.Channels {
		byID[ch.ID] = ch
	}
	assert.Equal(t, 1, byID[15].TierRank)
	assert.Equal(t, "primary", byID[15].TierRole)
	assert.InDelta(t, 1.0, byID[15].EstimatedShare, 0.001)
	// Default group channels remain tier 1 co_primary (ch10, ch12) and tier 2 backup (ch11).
	assert.Equal(t, 1, byID[10].TierRank)
	assert.Equal(t, "co_primary", byID[10].TierRole)
	assert.Equal(t, 1, byID[12].TierRank)
	assert.Equal(t, "co_primary", byID[12].TierRole)
	assert.Equal(t, 2, byID[11].TierRank)
	assert.Equal(t, "backup", byID[11].TierRole)
}
