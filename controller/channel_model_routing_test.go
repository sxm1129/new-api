package controller

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"gorm.io/gorm"
)

func setupChannelRoutingTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	gin.SetMode(gin.TestMode)
	require.NoError(t, i18n.Init())

	originalDB := model.DB
	db, _ := openTaskDialectDatabase(t, &model.Channel{}, &model.Ability{})
	model.DB = db
	t.Cleanup(func() { model.DB = originalDB })
	return db
}

func seedRoutingTestChannel(t *testing.T, db *gorm.DB, ch model.Channel) {
	t.Helper()
	require.NoError(t, db.Create(&ch).Error)
}

func TestChannelSearchBodyKeepsStructuredFiltersAndRejectsUnsafeRequests(t *testing.T) {
	db := setupChannelRoutingTestDB(t)
	seedRoutingTestChannel(t, db, model.Channel{Id: 1, Name: "Alpha", Key: "private-marker", Models: "model-a", Group: "vip"})
	seedRoutingTestChannel(t, db, model.Channel{Id: 2, Name: "Beta", Key: "hidden", Models: "model-b", Group: "vip"})
	router := gin.New()
	router.POST("/search", SearchChannels)
	router.GET("/search", SearchChannels)
	router.POST("/model-routing", GetChannelModelRouting)
	router.GET("/model-routing", GetChannelModelRouting)
	for _, endpoint := range []string{"/search", "/model-routing"} {
		for _, query := range []string{"keyword=private-marker", "filter=private-marker", "%6Beyword=private-marker&keyword=", "KEYWORD=private-marker", "filter=", "keyword=private-marker%ZZ"} {
			for _, method := range []string{http.MethodGet, http.MethodPost} {
				var req *http.Request
				target := endpoint + "?group=vip&" + query
				if method == http.MethodPost {
					req = httptest.NewRequest(method, target, strings.NewReader(`{"keyword":"Alpha"}`))
					req.Header.Set("Content-Type", gin.MIMEJSON)
				} else {
					req = httptest.NewRequest(method, target, nil)
				}
				res := httptest.NewRecorder()
				router.ServeHTTP(res, req)
				assert.Equal(t, http.StatusBadRequest, res.Code, "%s %s", method, target)
				assert.Contains(t, res.Header().Get("Cache-Control"), "no-store")
				assert.NotContains(t, res.Body.String(), "private-marker")
				assert.NotContains(t, res.Body.String(), "Alpha")
			}
		}
	}
	for _, tc := range []struct {
		path, body, contentType, want string
		status                        int
	}{
		{"/search?group=vip", `{"keyword":"Alpha"}`, "application/json", "Alpha", 200},
		{"/search?group=vip", `{"keyword":"private-marker"}`, "application/json", `"total":0`, 200},
		{"/search?group=vip&model=model-b", `{"keyword":"private-marker"}`, "application/json", `"total":0`, 200},
		{"/search?group=default", `{"keyword":"Alpha"}`, "application/json", `"total":0`, 200},
		{"/model-routing?group=vip", `{"keyword":"Alpha"}`, "application/json", "model-a", 200},
		{"/model-routing", `{"keyword":"private-marker"}`, "application/json", `"items":[]`, 200},
		{"/model-routing", `{"keyword":"private-marker"}`, "text/plain", "", 400},
		{"/search", `{"keyword":"private-marker"}{}`, "application/json", "", 400},
		{"/search", `{"keyword":"   "}`, "application/json", "", 400},
		{"/model-routing", `{"keyword":"` + strings.Repeat("a", 64<<10) + `"}`, "application/json", "", 400},
		{"/search", `{"keyword":"private-marker"}`, "application/json", "", 403},
	} {
		request := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
		request.Header.Set("Content-Type", tc.contentType)
		if tc.status == http.StatusForbidden {
			request.Header.Set("Sec-Fetch-Site", "cross-site")
		}
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		require.Equal(t, tc.status, response.Code)
		assert.Contains(t, response.Header().Get("Cache-Control"), "no-store")
		assert.NotContains(t, response.Body.String(), "private-marker")
		assert.NotContains(t, response.Body.String(), "Beta")
		if tc.want != "" {
			assert.Contains(t, response.Body.String(), tc.want)
		}
	}
}

func TestChannelSearchOpenAPIContracts(t *testing.T) {
	spec, err := os.ReadFile("../docs/openapi/api.json")
	require.NoError(t, err)
	require.True(t, gjson.ValidBytes(spec))
	for path, fields := range map[string][]string{
		"search":        {"p", "page_size", "group", "model", "status", "type", "tag_mode", "include_untagged", "id_sort", "sort_by", "sort_order"},
		"model-routing": {"group", "model", "status", "type", "single_point_only", "disabled_only"},
	} {
		endpoint := gjson.GetBytes(spec, "paths./api/channel/"+path)
		for _, method := range []string{"get", "post"} {
			op := endpoint.Get(method)
			require.True(t, op.Exists(), "%s %s", method, path)
			params := append(endpoint.Get("parameters").Array(), op.Get("parameters").Array()...)
			var names []string
			for _, param := range params {
				names = append(names, param.Get("name").String())
			}
			for _, field := range fields {
				assert.Contains(t, names, field)
			}
			assert.NotContains(t, names, "keyword")
			assert.NotContains(t, names, "filter")
			assert.True(t, op.Get("responses.400").Exists())
			if method == "post" {
				assert.Equal(t, "#/components/requestBodies/ChannelSearch", op.Get("requestBody.$ref").String())
			}
			ref := op.Get("responses.200.$ref").String()
			require.NotEmpty(t, ref)
			response := gjson.GetBytes(spec, strings.ReplaceAll(strings.TrimPrefix(ref, "#/"), "/", "."))
			assert.True(t, response.Get("content.application/json.schema.properties.data.properties.items").Exists())
		}
	}
	assert.Equal(t, "boolean", gjson.GetBytes(spec, "components.schemas.ModelRoutingChannel.properties.weight_defaulted.type").String())
}

func TestChannelManualRoutingOpenAPI(t *testing.T) {
	spec, err := os.ReadFile("../docs/openapi/api.json")
	require.NoError(t, err)
	for _, prefix := range []string{"components.schemas.ChannelManualRouting.properties.", "paths./api/channel/tag.put.requestBody.content.application/json.schema.properties."} {
		for field, minimum := range map[string]int64{"priority": model.ChannelPriorityMin, "weight": 0} {
			schema := gjson.GetBytes(spec, prefix+field)
			require.Equal(t, "integer", schema.Get("type").String())
			require.True(t, schema.Get("minimum").Exists())
			assert.Equal(t, minimum, schema.Get("minimum").Int())
			assert.EqualValues(t, model.ChannelRoutingMax, schema.Get("maximum").Int())
			assert.True(t, schema.Get("nullable").Bool())
		}
	}
	for _, path := range []string{"post.requestBody.content.application/json.schema.properties.channel", "put.requestBody.content.application/json.schema"} {
		assert.Contains(t, gjson.GetBytes(spec, "paths./api/channel/."+path+".allOf.#.$ref").String(), "#/components/schemas/ChannelManualRouting")
	}
	for _, schema := range []string{"ChannelPriorityMove", "ChannelPriorityOrder"} {
		assert.Equal(t, "string", gjson.GetBytes(spec, "components.schemas."+schema+".properties.undo_token.type").String())
	}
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
	router.POST("/api/channel/search", SearchChannels)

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
			Total    int             `json:"total"`
			Page     int             `json:"page"`
			PageSize int             `json:"page_size"`
			Items    []model.Channel `json:"items"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recSearch.Body.Bytes(), &searchResp))
	assert.Equal(t, 2, searchResp.Data.Total)
	assert.Equal(t, 1, searchResp.Data.Page)
	assert.Equal(t, 1, searchResp.Data.PageSize)
	require.Len(t, searchResp.Data.Items, 1)
	assert.Equal(t, 2, searchResp.Data.Items[0].Id)

	// 4. Search keyword matches Chinese tag directly.
	recTagKW := httptest.NewRecorder()
	reqTagKW := httptest.NewRequest(http.MethodPost, "/api/channel/search?tag_mode=true&include_untagged=true&p=1&page_size=20", strings.NewReader(`{"keyword":"鲸彩"}`))
	reqTagKW.Header.Set("Content-Type", gin.MIMEJSON)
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
		Group:        "default",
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

	// Disjoint group pool with 1 enabled channel (vip ch15) marks the model single_point=true,
	// and pools stay strictly contiguous (Pool 1 before Pool 2) without interleaving.
	assert.True(t, opusDisjoint.SinglePoint)
	assert.Equal(t, 1, opusDisjoint.Channels[0].PoolId)
	assert.Equal(t, 15, opusDisjoint.Channels[0].ID)
	assert.Equal(t, 2, opusDisjoint.Channels[1].PoolId)
	assert.Equal(t, 2, opusDisjoint.Channels[2].PoolId)
	assert.Equal(t, 2, opusDisjoint.Channels[3].PoolId)

	// Add a backup vip channel (p400) + a disabled default channel to claude-opus-4.8:
	// - vip pool now has 2 channels (p900 tier 1 + p400 tier 2), staying contiguous in Pool 1 before Pool 2!
	// - single_point becomes false because every serving pool has >= 2 enabled channels!
	// - status=disabled filters Channels to disabled only while preserving real enabled_count & min_cost_multiplier!
	// - disabled_only=true returns ONLY truly unavailable models (enabled_count == 0 -> gemini-2.5-pro)!
	p400 := int64(400)
	seedRoutingTestChannel(t, db, model.Channel{
		Id:       16,
		Name:     "VIP-Backup-Claude",
		Type:     constant.ChannelTypeOpenAI,
		Status:   common.ChannelStatusEnabled,
		Key:      "sk-top-secret-vip-2",
		Models:   "claude-opus-4.8",
		Group:    "vip",
		Priority: &p400,
		Weight:   &w100,
	})
	seedRoutingTestChannel(t, db, model.Channel{
		Id:       17,
		Name:     "Disabled-Opus-Route",
		Type:     constant.ChannelTypeOpenAI,
		Status:   common.ChannelStatusManuallyDisabled,
		Key:      "sk-top-secret-disabled-opus",
		Models:   "claude-opus-4.8",
		Group:    "default",
		Priority: &p200,
		Weight:   &w100,
	})

	recPools := httptest.NewRecorder()
	router.ServeHTTP(recPools, httptest.NewRequest(http.MethodGet, "/api/channel/model-routing", nil))
	require.Equal(t, http.StatusOK, recPools.Code)
	var poolsResp struct {
		Data struct {
			Summary ModelRoutingSummary `json:"summary"`
			Items   []ModelRoutingItem  `json:"items"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recPools.Body.Bytes(), &poolsResp))
	var opusPools ModelRoutingItem
	for _, item := range poolsResp.Data.Items {
		if item.Model == "claude-opus-4.8" {
			opusPools = item
			break
		}
	}
	require.Len(t, opusPools.Channels, 6)
	assert.False(t, opusPools.SinglePoint)
	assert.Equal(t, 5, opusPools.EnabledCount)
	// Pool 1 (vip): ch15 (tier 1) then ch16 (tier 2) — strictly contiguous!
	assert.Equal(t, []int{15, 16, 12, 10, 11, 17}, []int{
		opusPools.Channels[0].ID,
		opusPools.Channels[1].ID,
		opusPools.Channels[2].ID,
		opusPools.Channels[3].ID,
		opusPools.Channels[4].ID,
		opusPools.Channels[5].ID,
	})
	assert.Equal(t, []int{1, 1, 2, 2, 2, 0}, []int{
		opusPools.Channels[0].PoolId,
		opusPools.Channels[1].PoolId,
		opusPools.Channels[2].PoolId,
		opusPools.Channels[3].PoolId,
		opusPools.Channels[4].PoolId,
		opusPools.Channels[5].PoolId,
	})

	// status=disabled keeps real enabled_count (5) and min_cost_multiplier (0.39) on claude-opus-4.8.
	recStatusDisabled := httptest.NewRecorder()
	router.ServeHTTP(recStatusDisabled, httptest.NewRequest(http.MethodGet, "/api/channel/model-routing?status=disabled", nil))
	require.Equal(t, http.StatusOK, recStatusDisabled.Code)
	var statusDisabledResp struct {
		Data struct {
			Items []ModelRoutingItem `json:"items"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recStatusDisabled.Body.Bytes(), &statusDisabledResp))
	byModelDisabled := make(map[string]ModelRoutingItem, len(statusDisabledResp.Data.Items))
	for _, item := range statusDisabledResp.Data.Items {
		byModelDisabled[item.Model] = item
	}
	require.Contains(t, byModelDisabled, "claude-opus-4.8")
	assert.Equal(t, 5, byModelDisabled["claude-opus-4.8"].EnabledCount)
	assert.Equal(t, 6, byModelDisabled["claude-opus-4.8"].TotalCount)
	assert.InDelta(t, 0.39, byModelDisabled["claude-opus-4.8"].MinCostMultiplier, 0.001)
	require.Len(t, byModelDisabled["claude-opus-4.8"].Channels, 1)
	assert.Equal(t, 17, byModelDisabled["claude-opus-4.8"].Channels[0].ID)
	assert.Equal(t, 0, byModelDisabled["claude-opus-4.8"].Channels[0].PoolId)

	// disabled_only=true returns ONLY gemini-2.5-pro (real enabled_count == 0), excluding healthy claude-opus-4.8.
	recDisabledOnly := httptest.NewRecorder()
	router.ServeHTTP(recDisabledOnly, httptest.NewRequest(http.MethodGet, "/api/channel/model-routing?disabled_only=true", nil))
	require.Equal(t, http.StatusOK, recDisabledOnly.Code)
	var disabledOnlyResp struct {
		Data struct {
			Strategy string              `json:"strategy"`
			Summary  ModelRoutingSummary `json:"summary"`
			Items    []ModelRoutingItem  `json:"items"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recDisabledOnly.Body.Bytes(), &disabledOnlyResp))
	assert.Equal(t, operation_setting.SmartRoutingStrategyWeightedRandom, disabledOnlyResp.Data.Strategy)
	assert.Equal(t, 1, disabledOnlyResp.Data.Summary.DisabledOnlyModels)
	require.Len(t, disabledOnlyResp.Data.Items, 1)
	assert.Equal(t, "gemini-2.5-pro", disabledOnlyResp.Data.Items[0].Model)
	assert.Equal(t, 0, disabledOnlyResp.Data.Items[0].EnabledCount)
	assert.Equal(t, 1, disabledOnlyResp.Data.Items[0].TotalCount)
}

func TestChannelModelRoutingSelectivePoolExpansionStrategyAndCounts(t *testing.T) {
	db := setupChannelRoutingTestDB(t)
	routingSetting := operation_setting.GetSmartRoutingSetting()
	origStrategy := routingSetting.Strategy
	t.Cleanup(func() {
		routingSetting.Strategy = origStrategy
	})

	p600 := int64(600)
	p300 := int64(300)
	w0 := uint(0)
	w300 := uint(300)

	// Model 1 ("bridge-model"): Ch 21 {default} + Ch 22 {default, internal} + Ch 23 disabled {default}.
	// Overlapping distinct group sets -> selectively expands into Pool 1 (default: Ch 22 + Ch 21) and Pool 2 (internal: Ch 22 only -> single-point!).
	seedRoutingTestChannel(t, db, model.Channel{
		Id:       21,
		Name:     "Default-Only",
		Type:     constant.ChannelTypeOpenAI,
		Status:   common.ChannelStatusEnabled,
		Key:      "sk-21",
		Models:   "bridge-model",
		Group:    "default",
		Priority: &p600,
		Weight:   &w0,
	})
	seedRoutingTestChannel(t, db, model.Channel{
		Id:       22,
		Name:     "Bridge-Default-Internal",
		Type:     constant.ChannelTypeOpenAI,
		Status:   common.ChannelStatusEnabled,
		Key:      "sk-22",
		Models:   "bridge-model",
		Group:    "default,internal",
		Priority: &p600,
		Weight:   &w300,
	})
	seedRoutingTestChannel(t, db, model.Channel{
		Id:       23,
		Name:     "Bridge-Disabled",
		Type:     constant.ChannelTypeOpenAI,
		Status:   common.ChannelStatusManuallyDisabled,
		Key:      "sk-23",
		Models:   "bridge-model",
		Group:    "default",
		Priority: &p300,
		Weight:   &w0,
	})

	// Model 2 ("homogeneous-multi-group"): Ch 31 {default, internal} + Ch 32 {default, internal}.
	// Identical group sets -> 1 deduplicated pool (PoolGroup=""), SinglePoint=false.
	seedRoutingTestChannel(t, db, model.Channel{
		Id:       31,
		Name:     "Homo-1",
		Type:     constant.ChannelTypeOpenAI,
		Status:   common.ChannelStatusEnabled,
		Key:      "sk-31",
		Models:   "homogeneous-multi-group",
		Group:    "default,internal",
		Priority: &p600,
		Weight:   &w300,
	})
	seedRoutingTestChannel(t, db, model.Channel{
		Id:       32,
		Name:     "Homo-2",
		Type:     constant.ChannelTypeOpenAI,
		Status:   common.ChannelStatusEnabled,
		Key:      "sk-32",
		Models:   "homogeneous-multi-group",
		Group:    "internal,default",
		Priority: &p300,
		Weight:   &w0,
	})

	router := gin.New()
	router.POST("/api/channel/model-routing", GetChannelModelRouting)
	router.GET("/api/channel/model-routing", GetChannelModelRouting)

	// 1. adaptive_ewma strategy: wBase = max(ch.Weight, 100) -> w0=100 vs w300=300 => 25% vs 75%!
	routingSetting.Strategy = operation_setting.SmartRoutingStrategyAdaptiveEWMA
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/channel/model-routing", nil))
	require.Equal(t, http.StatusOK, rec.Code)

	var resp struct {
		Data struct {
			Strategy string              `json:"strategy"`
			Summary  ModelRoutingSummary `json:"summary"`
			Items    []ModelRoutingItem  `json:"items"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, operation_setting.SmartRoutingStrategyAdaptiveEWMA, resp.Data.Strategy)
	assert.Equal(t, 1, resp.Data.Summary.SinglePointModels)

	byModel := make(map[string]ModelRoutingItem, len(resp.Data.Items))
	for _, it := range resp.Data.Items {
		byModel[it.Model] = it
	}

	bridge := byModel["bridge-model"]
	assert.Equal(t, 2, bridge.EnabledCount)
	assert.Equal(t, 3, bridge.TotalCount, "TotalCount must be distinct bucket channels (never expanded len)")
	assert.True(t, bridge.SinglePoint)
	assert.Equal(t, []string{"internal"}, bridge.SinglePointGroups)
	// Pool 1 ("default"): Ch 22 (75%) + Ch 21 (25%); Pool 2 ("internal"): Ch 22 (100%); Disabled: Ch 23 (Pool 0).
	require.Len(t, bridge.Channels, 4)
	assert.Equal(t, 1, bridge.Channels[0].PoolId)
	assert.Equal(t, "default", bridge.Channels[0].PoolGroup)
	assert.Equal(t, 22, bridge.Channels[0].ID)
	assert.InDelta(t, 0.75, bridge.Channels[0].EstimatedShare, 0.0001)
	assert.Equal(t, 1, bridge.Channels[1].PoolId)
	assert.Equal(t, "default", bridge.Channels[1].PoolGroup)
	assert.Equal(t, 21, bridge.Channels[1].ID)
	assert.InDelta(t, 0.25, bridge.Channels[1].EstimatedShare, 0.0001)
	assert.Equal(t, 2, bridge.Channels[2].PoolId)
	assert.Equal(t, "internal", bridge.Channels[2].PoolGroup)
	assert.Equal(t, 22, bridge.Channels[2].ID)
	assert.Equal(t, "primary", bridge.Channels[2].TierRole)
	assert.InDelta(t, 1.0, bridge.Channels[2].EstimatedShare, 0.0001)
	assert.Equal(t, 0, bridge.Channels[3].PoolId)
	assert.Equal(t, 23, bridge.Channels[3].ID)

	homo := byModel["homogeneous-multi-group"]
	assert.Equal(t, 2, homo.EnabledCount)
	assert.Equal(t, 2, homo.TotalCount)
	assert.False(t, homo.SinglePoint)
	assert.Empty(t, homo.SinglePointGroups)
	require.Len(t, homo.Channels, 2)
	assert.Equal(t, "", homo.Channels[0].PoolGroup)
	assert.Equal(t, 1, homo.Channels[0].PoolId)
	assert.Equal(t, 1, homo.Channels[1].PoolId)

	// 2. latency_p2c strategy: static share is uniform 1.0 (50% vs 50% regardless of weight 300 vs 0).
	routingSetting.Strategy = operation_setting.SmartRoutingStrategyLatencyP2C
	recP2C := httptest.NewRecorder()
	reqP2C := httptest.NewRequest(http.MethodPost, "/api/channel/model-routing?status=enabled", strings.NewReader(`{"keyword":"bridge-model"}`))
	reqP2C.Header.Set("Content-Type", gin.MIMEJSON)
	router.ServeHTTP(recP2C, reqP2C)
	require.Equal(t, http.StatusOK, recP2C.Code)
	var p2cResp struct {
		Data struct {
			Strategy string             `json:"strategy"`
			Items    []ModelRoutingItem `json:"items"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recP2C.Body.Bytes(), &p2cResp))
	assert.Equal(t, operation_setting.SmartRoutingStrategyLatencyP2C, p2cResp.Data.Strategy)
	require.Len(t, p2cResp.Data.Items, 1)
	assert.Equal(t, 2, p2cResp.Data.Items[0].EnabledCount)
	assert.Equal(t, 3, p2cResp.Data.Items[0].TotalCount)
	require.Len(t, p2cResp.Data.Items[0].Channels, 3)
	assert.InDelta(t, 0.5, p2cResp.Data.Items[0].Channels[0].EstimatedShare, 0.0001)
	assert.InDelta(t, 0.5, p2cResp.Data.Items[0].Channels[1].EstimatedShare, 0.0001)

	// 3. Group filter "internal" reports single_point=true with single_point_groups=["internal"].
	recGrp := httptest.NewRecorder()
	reqGrp := httptest.NewRequest(http.MethodPost, "/api/channel/model-routing?group=internal", strings.NewReader(`{"keyword":"bridge-model"}`))
	reqGrp.Header.Set("Content-Type", gin.MIMEJSON)
	router.ServeHTTP(recGrp, reqGrp)
	require.Equal(t, http.StatusOK, recGrp.Code)
	var grpResp struct {
		Data struct {
			Items []ModelRoutingItem `json:"items"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recGrp.Body.Bytes(), &grpResp))
	require.Len(t, grpResp.Data.Items, 1)
	assert.True(t, grpResp.Data.Items[0].SinglePoint)
	assert.Equal(t, []string{"internal"}, grpResp.Data.Items[0].SinglePointGroups)
}

func TestChannelModelRoutingPartialOutageAndExactModelFilter(t *testing.T) {
	db := setupChannelRoutingTestDB(t)
	p100 := int64(100)
	w100 := uint(100)

	// Model with partial group outage: enabled in "vip", disabled in "default" and "beta".
	seedRoutingTestChannel(t, db, model.Channel{
		Id: 101, Name: "gpt-4o-channel-vip", Type: constant.ChannelTypeOpenAI,
		Status: common.ChannelStatusEnabled, Key: "k1", Models: "gpt-4o,unrelated-model", Group: "vip",
		Priority: &p100, Weight: &w100,
	})
	seedRoutingTestChannel(t, db, model.Channel{
		Id: 102, Name: "gpt-4o-channel-default", Type: constant.ChannelTypeOpenAI,
		Status: common.ChannelStatusAutoDisabled, Key: "k2", Models: "gpt-4o", Group: "beta,default",
		Priority: &p100, Weight: &w100,
	})

	router := gin.New()
	router.GET("/api/channel/model-routing", GetChannelModelRouting)

	// 1. All-groups query reports unavailable_groups=["default", "beta"] and partial_outage_models=1.
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/channel/model-routing", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	var resp struct {
		Data struct {
			Summary ModelRoutingSummary `json:"summary"`
			Items   []ModelRoutingItem  `json:"items"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, 1, resp.Data.Summary.PartialOutageModels)
	byModel := make(map[string]ModelRoutingItem, len(resp.Data.Items))
	for _, it := range resp.Data.Items {
		byModel[it.Model] = it
	}
	assert.Equal(t, []string{"default", "beta"}, byModel["gpt-4o"].UnavailableGroups)
	assert.Empty(t, byModel["unrelated-model"].UnavailableGroups)

	// 2. Exact (case-insensitive) model=GPT-4O returns ONLY gpt-4o (not unrelated-model whose channel name contains gpt-4o).
	recExact := httptest.NewRecorder()
	router.ServeHTTP(recExact, httptest.NewRequest(http.MethodGet, "/api/channel/model-routing?model=GPT-4O", nil))
	require.Equal(t, http.StatusOK, recExact.Code)
	var exactResp struct {
		Data struct {
			Summary ModelRoutingSummary `json:"summary"`
			Items   []ModelRoutingItem  `json:"items"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recExact.Body.Bytes(), &exactResp))
	require.Len(t, exactResp.Data.Items, 1)
	assert.Equal(t, "gpt-4o", exactResp.Data.Items[0].Model)
	assert.Equal(t, 1, exactResp.Data.Summary.TotalModels)
	// Model lookup may match either spelling, but their routing pools are distinct.
	zero := uint(0)
	seedRoutingTestChannel(t, db, model.Channel{Id: 103, Name: "ungrouped", Status: common.ChannelStatusEnabled, Models: "GPT-4O", Group: " ", Weight: &zero})
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/channel/model-routing?model=gpt-4o", nil))
	require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &exactResp))
	require.Len(t, exactResp.Data.Items, 2)
	for _, item := range exactResp.Data.Items {
		if item.Model == "GPT-4O" {
			require.Len(t, item.Channels, 1)
			assert.Empty(t, item.Groups)
			assert.Equal(t, 0, item.Channels[0].Weight)
			assert.False(t, item.Channels[0].WeightDefaulted)
		} else {
			assert.Equal(t, "gpt-4o", item.Model)
			assert.Equal(t, 2, item.TotalCount)
			assert.Equal(t, []string{"default", "beta"}, item.UnavailableGroups)
		}
	}
}

func TestSimulateChannelModelRoutingCoversAuthLimitsAutoPricingAndSecrets(t *testing.T) {
	origDB, origLogDB := model.DB, model.LOG_DB
	require.NoError(t, i18n.Init())
	db := setupModelListControllerTestDB(t)
	origSelfUse := operation_setting.SelfUseModeEnabled
	origMemCache := common.MemoryCacheEnabled
	origUsable := setting.UserUsableGroups2JSONString()
	origSpecial := ratio_setting.GetGroupRatioSetting().GroupSpecialUsableGroup.MarshalJSONString()
	origAuto := setting.AutoGroups2JsonString()
	origRatios := ratio_setting.GroupRatio2JSONString()
	t.Cleanup(func() {
		model.DB, model.LOG_DB = origDB, origLogDB
		operation_setting.SelfUseModeEnabled = origSelfUse
		common.MemoryCacheEnabled = origMemCache
		require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(origUsable))
		require.NoError(t, ratio_setting.GetGroupRatioSetting().GroupSpecialUsableGroup.UnmarshalJSON([]byte(origSpecial)))
		require.NoError(t, setting.UpdateAutoGroupsByJsonString(origAuto))
		require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(origRatios))
	})

	common.MemoryCacheEnabled = false
	operation_setting.SelfUseModeEnabled = true
	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"Default","vip":"VIP","auto":"Auto","legacy":"Legacy","free":"Free"}`))
	require.NoError(t, ratio_setting.GetGroupRatioSetting().GroupSpecialUsableGroup.UnmarshalJSON([]byte(`{"internal":{"internal":"Internal"}}`)))
	require.NoError(t, setting.UpdateAutoGroupsByJsonString(`["vip","default"]`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1,"vip":2,"internal":1,"free":0}`))

	p200 := int64(200)
	p100 := int64(100)
	w100 := uint(100)
	mappingJSON := `{"gpt-4o":"openai/gpt-4o"}`
	ch1 := model.Channel{
		Id: 401, Name: "default-primary", Type: constant.ChannelTypeOpenAI,
		Status: common.ChannelStatusEnabled, Key: "sk-super-secret-do-not-leak",
		Models: "gpt-4o,zz-unpriced-sim-model,clip-chat-v1,claude-sonnet-4-6", Group: "default,internal,free",
		Priority: &p200, Weight: &w100, ModelMapping: &mappingJSON,
	}
	ch2 := model.Channel{
		Id: 402, Name: "default-fallback", Type: constant.ChannelTypeOpenAI,
		Status: common.ChannelStatusEnabled, Key: "sk-super-secret-2",
		Models: "gpt-4o", Group: "default",
		Priority: &p100, Weight: &w100,
	}
	chDisabled := model.Channel{
		Id: 403, Name: "disabled-only", Type: constant.ChannelTypeOpenAI,
		Status: common.ChannelStatusManuallyDisabled, Key: "sk-disabled",
		Models: "disabled-model", Group: "default",
		Priority: &p100, Weight: &w100,
	}
	chPlugin := model.Channel{
		Id: 404, Name: "plugin-only-channel", Type: constant.ChannelTypeTaskPlugin,
		Status: common.ChannelStatusEnabled, Key: "sk-plugin",
		Models: "plugin-only-model", Group: "default",
		Priority: &p200, Weight: &w100,
	}
	chPlugin.SetSetting(dto.ChannelSettings{TaskPluginKey: "unregistered-video-plugin"})
	chResponsesOnly := model.Channel{
		Id: 405, Name: "responses-only-exact", Type: constant.ChannelTypeAdvancedCustom,
		Status: common.ChannelStatusEnabled, Key: "sk-adv",
		Models: "claude-sonnet-4-6@thinking:on", Group: "default",
		Priority: &p200, Weight: &w100,
	}
	chResponsesOnly.SetOtherSettings(dto.ChannelOtherSettings{
		AdvancedCustom: &dto.AdvancedCustomConfig{
			Routes: []dto.AdvancedCustomRoute{
				{IncomingPath: "/v1/responses", UpstreamPath: "/v1/responses"},
			},
		},
	})
	for _, ch := range []*model.Channel{&ch1, &ch2, &chDisabled, &chPlugin, &chResponsesOnly} {
		require.NoError(t, db.Create(ch).Error)
		require.NoError(t, ch.AddAbilities(db))
	}

	router := gin.New()
	router.GET("/api/channel/model-routing/simulate", SimulateChannelModelRouting)

	callSim := func(query string) (*httptest.ResponseRecorder, RoutingSimulationResult) {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/channel/model-routing/simulate?"+query, nil))
		var resp struct {
			Success bool                    `json:"success"`
			Data    RoutingSimulationResult `json:"data"`
		}
		if rec.Code == http.StatusOK {
			require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &resp))
			require.True(t, resp.Success)
		}
		return rec, resp.Data
	}

	// 1. Missing model returns 400.
	recBad, _ := callSim("user_group=default")
	assert.Equal(t, http.StatusBadRequest, recBad.Code)
	assert.Contains(t, recBad.Header().Get("Cache-Control"), "no-store")

	// 2. Unauthorized or deprecated token_group is blocked cleanly.
	recForbidden, resForbidden := callSim("user_group=default&token_group=internal&model=gpt-4o")
	require.Equal(t, http.StatusOK, recForbidden.Code)
	assert.False(t, resForbidden.Allowed)
	assert.Equal(t, "token_group_auth", resForbidden.BlockedStage)
	assert.Equal(t, "token_group_forbidden", resForbidden.BlockedReason)

	_, resDeprecated := callSim("user_group=default&token_group=legacy&model=gpt-4o")
	assert.False(t, resDeprecated.Allowed)
	assert.Equal(t, "token_group_auth", resDeprecated.BlockedStage)
	assert.Equal(t, "token_group_deprecated", resDeprecated.BlockedReason)

	// 3. Token model_limits blocks disallowed model.
	_, resLimit := callSim("user_group=default&token_group=default&model=gpt-4o&model_limits=claude-3-5-sonnet")
	assert.False(t, resLimit.Allowed)
	assert.Equal(t, "model_limits", resLimit.BlockedStage)
	assert.Equal(t, "model_not_in_token_limits", resLimit.BlockedReason)

	// 4. Auto group skips vip (no gpt-4o) and selects default with primary/fallback tiers and zero secret leakage.
	recAuto, resAuto := callSim("user_group=default&token_group=auto&model=gpt-4o")
	require.Equal(t, http.StatusOK, recAuto.Code)
	assert.NotContains(t, recAuto.Body.String(), "sk-super-secret")
	assert.True(t, resAuto.Allowed)
	assert.Equal(t, []string{"vip", "default"}, resAuto.ResolvedGroups)
	assert.Equal(t, "default", resAuto.SelectedGroup)
	require.NotNil(t, resAuto.SelectedGroupRatio)
	assert.Equal(t, 1.0, *resAuto.SelectedGroupRatio)
	require.Len(t, resAuto.Groups, 2)
	assert.False(t, resAuto.Groups[0].Selected)
	assert.Equal(t, 0, resAuto.Groups[0].EligibleCount)
	assert.True(t, resAuto.Groups[1].Selected)
	require.Len(t, resAuto.Groups[1].Channels, 2)
	assert.Equal(t, 401, resAuto.Groups[1].Channels[0].ID)
	assert.Equal(t, "openai/gpt-4o", resAuto.Groups[1].Channels[0].UpstreamModel)
	assert.Equal(t, "primary", resAuto.Groups[1].Channels[0].TierRole)
	assert.Equal(t, "backup", resAuto.Groups[1].Channels[1].TierRole)

	// 4b. Custom token_auto_groups filters out unauthorized groups and handles empty intersection cleanly.
	_, resCustomAuto := callSim("user_group=default&token_group=auto&token_auto_groups=internal,default&model=gpt-4o")
	assert.True(t, resCustomAuto.Allowed)
	assert.Equal(t, []string{"default"}, resCustomAuto.ResolvedGroups)
	assert.Equal(t, "default", resCustomAuto.SelectedGroup)

	_, resNoAuto := callSim("user_group=default&token_group=auto&token_auto_groups=internal&model=gpt-4o")
	assert.False(t, resNoAuto.Allowed)
	assert.Equal(t, "group_resolution", resNoAuto.BlockedStage)
	assert.Equal(t, "no_usable_auto_groups", resNoAuto.BlockedReason)

	// 5. Unpriced model reports PricingReady=false even under SelfUseModeEnabled=true,
	// and blocks at pricing stage when SelfUseModeEnabled=false.
	operation_setting.SelfUseModeEnabled = true
	_, resUnpricedSelfUse := callSim("user_group=default&model=zz-unpriced-sim-model")
	assert.True(t, resUnpricedSelfUse.Allowed)
	assert.False(t, resUnpricedSelfUse.PricingReady)
	assert.True(t, resUnpricedSelfUse.SelfUseMode)

	operation_setting.SelfUseModeEnabled = false
	_, resUnpriced := callSim("user_group=default&model=zz-unpriced-sim-model")
	assert.False(t, resUnpriced.Allowed)
	assert.False(t, resUnpriced.PricingReady)
	assert.Equal(t, "pricing", resUnpriced.BlockedStage)
	assert.Equal(t, "model_price_not_configured", resUnpriced.BlockedReason)
	assert.Equal(t, "default", resUnpriced.SelectedGroup)
	require.Len(t, resUnpriced.Groups, 1)
	assert.Equal(t, 1, resUnpriced.Groups[0].EligibleCount)

	// 6. Disabled-only vs unconfigured model distinguish no_available_channel vs model_not_found.
	operation_setting.SelfUseModeEnabled = true
	_, resDisabled := callSim("user_group=default&model=disabled-model")
	assert.False(t, resDisabled.Allowed)
	assert.Equal(t, "channel_selection", resDisabled.BlockedStage)
	assert.Equal(t, "no_available_channel", resDisabled.BlockedReason)

	_, resMissing := callSim("user_group=default&model=totally-missing-model")
	assert.False(t, resMissing.Allowed)
	assert.Equal(t, "channel_selection", resMissing.BlockedStage)
	assert.Equal(t, "model_not_found", resMissing.BlockedReason)

	// 7. Zero-ratio free group preserves explicit selected_group_ratio: 0 in JSON.
	recFree, resFree := callSim("user_group=default&token_group=free&model=gpt-4o")
	assert.True(t, resFree.Allowed)
	require.NotNil(t, resFree.SelectedGroupRatio)
	assert.Equal(t, 0.0, *resFree.SelectedGroupRatio)
	assert.Contains(t, recFree.Body.String(), `"selected_group_ratio":0`)

	// 8. Incompatible type-61 task-plugin channel is excluded by FilterTaskPluginIdentity on /v1/responses.
	_, resPluginRejected := callSim("user_group=default&model=plugin-only-model&endpoint=/v1/responses")
	assert.False(t, resPluginRejected.Allowed)
	assert.Equal(t, "channel_selection", resPluginRejected.BlockedStage)
	assert.Equal(t, "no_available_channel", resPluginRejected.BlockedReason)

	// 9. Non-video embedding-named model is not falsely dropped on chat paths when no video plugin claims it.
	_, resClipChat := callSim("user_group=default&model=clip-chat-v1&endpoint=/v1/chat/completions")
	assert.True(t, resClipChat.Allowed)
	require.Len(t, resClipChat.Groups, 1)
	require.Len(t, resClipChat.Groups[0].Channels, 1)
	assert.Equal(t, 401, resClipChat.Groups[0].Channels[0].ID)

	// 10. Exact modifier tier filtered out by RequestPath falls through to normalized OpenAI channel (DB + MemoryCache).
	for _, useCache := range []bool{false, true} {
		common.MemoryCacheEnabled = useCache
		if useCache {
			model.InitChannelCache()
		}
		_, resFallback := callSim("user_group=default&model=claude-sonnet-4-6@thinking:on&endpoint=/v1/chat/completions")
		assert.True(t, resFallback.Allowed, "useCache=%v", useCache)
		require.Len(t, resFallback.Groups, 1, "useCache=%v", useCache)
		require.Len(t, resFallback.Groups[0].Channels, 1, "useCache=%v", useCache)
		assert.Equal(t, 401, resFallback.Groups[0].Channels[0].ID, "useCache=%v", useCache)
	}
}

func TestSimulateChannelModelRoutingPricingParityAndCaseFoldConfigured(t *testing.T) {
	db := setupChannelRoutingTestDB(t)

	origSelfUse := operation_setting.SelfUseModeEnabled
	origMemCache := common.MemoryCacheEnabled
	origUsable := setting.UserUsableGroups2JSONString()
	origRatios := ratio_setting.GroupRatio2JSONString()
	savedConfig := map[string]string{}
	require.NoError(t, config.GlobalConfig.SaveToDB(func(key, value string) error {
		savedConfig[key] = value
		return nil
	}))
	t.Cleanup(func() {
		operation_setting.SelfUseModeEnabled = origSelfUse
		common.MemoryCacheEnabled = origMemCache
		require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(origUsable))
		require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(origRatios))
		require.NoError(t, config.GlobalConfig.LoadFromDB(savedConfig))
	})

	common.MemoryCacheEnabled = false
	operation_setting.SelfUseModeEnabled = false
	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"Default"}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1}`))
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
		"billing_setting.billing_mode":        `{"zz-task-u-only-chat":"tiered_expr"}`,
		"billing_setting.billing_expr":        `{"zz-task-u-only-chat":"u(\"seconds\") * 0.05"}`,
		"billing_setting.plugin_billing_expr": `{"shanhai-wan::wan3.0-video":"u(\"seconds\") * 0.08","shanhai-wan::zz-plugin-override-chat":"0.10"}`,
	}))

	p100 := int64(100)
	w100 := uint(100)

	// Disabled channel with uppercase model tests Tier-3 LOWER(model) IN ? fallback in IsModelConfiguredForGroups.
	chDisabledUpper := model.Channel{
		Id: 501, Name: "disabled-upper", Type: constant.ChannelTypeOpenAI,
		Status: common.ChannelStatusManuallyDisabled, Key: "sk-dis",
		Models: "Disabled-Upper-Model", Group: "default",
		Priority: &p100, Weight: &w100,
	}
	// Ordinary OpenAI channel serving models that ONLY have task u() or <otherPlugin>::<model> pricing.
	chOpenAI := model.Channel{
		Id: 502, Name: "openai-chat", Type: constant.ChannelTypeOpenAI,
		Status: common.ChannelStatusEnabled, Key: "sk-chat",
		Models: "zz-task-u-only-chat,zz-plugin-override-chat", Group: "default",
		Priority: &p100, Weight: &w100,
	}
	// Task plugin channel mapping custom alias -> wan3.0-video on shanhai-wan.
	taskMapping := `{"my-custom-wan-alias":"wan3.0-video"}`
	chShanhai := model.Channel{
		Id: 503, Name: "shanhai-task", Type: constant.ChannelTypeTaskPlugin,
		Status: common.ChannelStatusEnabled, Key: "sk-shanhai",
		Models: "my-custom-wan-alias", Group: "default",
		Priority: &p100, Weight: &w100, ModelMapping: &taskMapping,
	}
	chShanhai.SetSetting(dto.ChannelSettings{TaskPluginKey: "shanhai-wan"})

	for _, ch := range []*model.Channel{&chDisabledUpper, &chOpenAI, &chShanhai} {
		require.NoError(t, db.Create(ch).Error)
		require.NoError(t, ch.AddAbilities(db))
	}

	router := gin.New()
	router.GET("/api/channel/model-routing/simulate", SimulateChannelModelRouting)
	callSim := func(query string) RoutingSimulationResult {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/channel/model-routing/simulate?"+query, nil))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var resp struct {
			Success bool                    `json:"success"`
			Data    RoutingSimulationResult `json:"data"`
		}
		require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &resp))
		require.True(t, resp.Success)
		return resp.Data
	}

	// 1. Case-folded disabled model reports no_available_channel instead of model_not_found.
	resFolded := callSim("user_group=default&model=disabled-upper-model")
	assert.False(t, resFolded.Allowed)
	assert.Equal(t, "channel_selection", resFolded.BlockedStage)
	assert.Equal(t, "no_available_channel", resFolded.BlockedReason)

	// 2. Mapped task-plugin alias resolves pricing through ch.UpstreamModel ("wan3.0-video").
	resAlias := callSim("user_group=default&model=my-custom-wan-alias&endpoint=/v1/tasks/shanhai-wan")
	assert.True(t, resAlias.Allowed)
	assert.True(t, resAlias.PricingReady)
	require.Len(t, resAlias.Groups, 1)
	require.Len(t, resAlias.Groups[0].Channels, 1)
	assert.Equal(t, 503, resAlias.Groups[0].Channels[0].ID)

	// 3. Task-only u(...) expression does NOT mark an ordinary /v1/chat/completions channel as pricing_ready.
	resTaskExprOnChat := callSim("user_group=default&model=zz-task-u-only-chat&endpoint=/v1/chat/completions")
	assert.False(t, resTaskExprOnChat.Allowed)
	assert.False(t, resTaskExprOnChat.PricingReady)
	assert.Equal(t, "pricing", resTaskExprOnChat.BlockedStage)
	assert.Equal(t, "model_price_not_configured", resTaskExprOnChat.BlockedReason)

	// 4. Unrelated <otherPlugin>::<model> override does NOT mark an ordinary /v1/chat/completions channel as pricing_ready.
	resPluginOverrideOnChat := callSim("user_group=default&model=zz-plugin-override-chat&endpoint=/v1/chat/completions")
	assert.False(t, resPluginOverrideOnChat.Allowed)
	assert.False(t, resPluginOverrideOnChat.PricingReady)
	assert.Equal(t, "pricing", resPluginOverrideOnChat.BlockedStage)
	assert.Equal(t, "model_price_not_configured", resPluginOverrideOnChat.BlockedReason)
}
