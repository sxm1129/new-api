package controller

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func setupChannelCreateTest(t *testing.T) int {
	t.Helper()
	previousDB, previousLogDB := model.DB, model.LOG_DB
	previousType, previousLogType := common.MainDatabaseType(), common.LogDatabaseType()
	previousMaster, previousCache, previousRedis, previousSQLite := common.IsMasterNode, common.MemoryCacheEnabled, common.RedisEnabled, common.SQLitePath
	t.Cleanup(func() {
		model.DB, model.LOG_DB = previousDB, previousLogDB
		common.SetDatabaseTypes(previousType, previousLogType)
		common.IsMasterNode, common.MemoryCacheEnabled, common.RedisEnabled, common.SQLitePath = previousMaster, previousCache, previousRedis, previousSQLite
	})
	t.Setenv("SQL_DSN", os.Getenv("TEST_CHANNEL_SQL_DSN"))
	t.Setenv("LOG_SQL_DSN", "")
	common.IsMasterNode, common.MemoryCacheEnabled, common.RedisEnabled = false, false, false
	common.SQLitePath = filepath.Join(t.TempDir(), "channel.db")
	require.NoError(t, model.InitDB())
	database := model.DB
	sqlDB, err := database.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	model.LOG_DB = database
	common.SetLogDatabaseType(common.MainDatabaseType())
	require.NoError(t, database.AutoMigrate(&model.Channel{}, &model.Ability{}, &model.User{}, &model.Log{}, &model.AuditLog{}, &model.SystemTask{}))
	root := &model.User{Username: "channel-create-review-root", Role: common.RoleRootUser, Status: common.UserStatusEnabled}
	require.NoError(t, database.Create(root).Error)
	t.Cleanup(func() { require.NoError(t, database.Unscoped().Delete(root).Error) })
	versionQuery := "SELECT VERSION()"
	if common.UsingMainDatabase(common.DatabaseTypeSQLite) {
		versionQuery = "SELECT sqlite_version()"
	}
	var version string
	require.NoError(t, database.Raw(versionQuery).Scan(&version).Error)
	t.Logf("database=%s version=%s", common.MainDatabaseType(), version)
	return root.Id
}

func TestAddChannelReturnsCreatedIDs(t *testing.T) {
	rootID := setupChannelCreateTest(t)
	ratio_setting.InitRatioSettings()
	const firstKey, secondKey = "sk-create-id-first", "sk-create-id-second"
	const vertexArray = `["", {"project_id":"one"}, " \n ", " {\"project_id\":\"two\"} ", {"project_id":"one"}, null, 42]`
	vertexKeys := []string{`{"project_id":"one"}`, `{"project_id":"two"}`, `{"project_id":"one"}`, "null", "42"}
	const vertexSingle = `{
  "project_id": "single",
  "type": "service_account"
}`
	batchKeys := make([]string, 51)
	batchIndices := make([]int, len(batchKeys))
	for i := range batchKeys {
		batchKeys[i] = fmt.Sprintf("sk-create-id-%02d", i)
		batchIndices[i] = i + 1
	}
	for _, tc := range []struct {
		name             string
		mode             string
		key              string
		channelType      int
		settings         string
		wantKeys         []string
		wantInputIndices []int
	}{
		{name: "single", mode: "single", key: firstKey, wantKeys: []string{firstKey}, wantInputIndices: []int{0}},
		{name: "batch duplicate keys", mode: "batch", key: "\n" + firstKey + "\n\n" + firstKey + "\n" + secondKey, wantKeys: []string{firstKey, firstKey, secondKey}, wantInputIndices: []int{1, 3, 4}},
		{name: "batch one channel", mode: "batch", key: firstKey + "\n", wantKeys: []string{firstKey}, wantInputIndices: []int{0}},
		{name: "batch preserves whitespace", mode: "batch", key: "\n \n" + firstKey, wantKeys: []string{" ", firstKey}, wantInputIndices: []int{1, 2}},
		{name: "multi to single", mode: "multi_to_single", key: "\n " + firstKey + " \n\n" + secondKey + "\n", wantKeys: []string{firstKey + "\n" + secondKey}, wantInputIndices: []int{1, 3}},
		{name: "multi preserves trimmed blank", mode: "multi_to_single", key: firstKey + "\n \n" + secondKey, wantKeys: []string{firstKey + "\n\n" + secondKey}, wantInputIndices: []int{0, 1, 2}},
		{name: "multi whitespace only", mode: "multi_to_single", key: " ", wantKeys: []string{}, wantInputIndices: []int{}},
		{name: "multiple chunks", mode: "batch", key: "\n" + strings.Join(batchKeys, "\n"), wantKeys: batchKeys, wantInputIndices: batchIndices},
		{name: "empty batch", mode: "batch", key: "\n", wantKeys: []string{}, wantInputIndices: []int{}},
		{name: "vertex array", mode: "batch", key: vertexArray, channelType: constant.ChannelTypeVertexAi, wantKeys: vertexKeys, wantInputIndices: []int{1, 3, 4, 5, 6}},
		{name: "vertex multi", mode: "multi_to_single", key: vertexArray, channelType: constant.ChannelTypeVertexAi, wantKeys: []string{strings.Join(vertexKeys, "\n")}, wantInputIndices: []int{1, 3, 4, 5, 6}},
		{name: "single multiline json", mode: "single", key: vertexSingle, channelType: constant.ChannelTypeVertexAi, wantKeys: []string{vertexSingle}, wantInputIndices: []int{0}},
		{name: "vertex api key batch", mode: "batch", key: "\n" + firstKey + "\n\n" + secondKey, channelType: constant.ChannelTypeVertexAi, settings: `{"vertex_key_type":"api_key"}`, wantKeys: []string{firstKey, secondKey}, wantInputIndices: []int{1, 3}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := "created-id-" + tc.name
			existing := &model.Channel{Name: name, Type: 1, Key: firstKey, Models: "test-model", Group: "default"}
			require.NoError(t, existing.Insert())
			t.Cleanup(func() {
				var ids []int
				require.NoError(t, model.DB.Model(&model.Channel{}).Where("name = ?", name).Pluck("id", &ids).Error)
				_, err := model.BatchDeleteChannels(ids)
				require.NoError(t, err)
			})
			channel := &model.Channel{Name: name, Type: tc.channelType, Key: tc.key, Models: "test-model", Group: "default", OtherSettings: tc.settings}
			if channel.Type == 0 {
				channel.Type = constant.ChannelTypeOpenAI
			}
			if channel.Type == constant.ChannelTypeVertexAi {
				channel.Other = `{"default":"us-central1"}`
			}
			request, err := common.Marshal(AddChannelRequest{Mode: tc.mode, Channel: channel})
			require.NoError(t, err)
			response := postAddChannel(t, rootID, common.RoleRootUser, string(request))
			require.Equal(t, http.StatusOK, response.Code)
			var result struct {
				Success bool   `json:"success"`
				Message string `json:"message"`
				Data    struct {
					ID      *int  `json:"id"`
					IDs     []int `json:"ids"`
					Results []struct {
						InputIndex int `json:"input_index"`
						ChannelID  int `json:"channel_id"`
					} `json:"results"`
				} `json:"data"`
			}
			require.NoError(t, common.Unmarshal(response.Body.Bytes(), &result))
			require.True(t, result.Success, response.Body.String())
			assert.Empty(t, result.Message)
			require.NotNil(t, result.Data.IDs, "empty creations must return an array, not null")
			require.Len(t, result.Data.IDs, len(tc.wantKeys))
			assert.NotContains(t, result.Data.IDs, existing.Id)
			var created []model.Channel
			require.NoError(t, model.DB.Where("name = ? AND id <> ?", name, existing.Id).Order("id").Find(&created).Error)
			require.Len(t, created, len(tc.wantKeys))
			for i, channel := range created {
				assert.Positive(t, result.Data.IDs[i])
				assert.Equal(t, channel.Id, result.Data.IDs[i])
				assert.Equal(t, tc.wantKeys[i], channel.Key)
				assert.Equal(t, tc.mode == "multi_to_single", channel.ChannelInfo.IsMultiKey)
			}
			require.NotNil(t, result.Data.Results, "empty creations must return an empty results array")
			require.Len(t, result.Data.Results, len(tc.wantInputIndices))
			results := make([]map[string]int, 0, len(tc.wantInputIndices))
			for i, inputIndex := range tc.wantInputIndices {
				channelIndex := i
				if tc.mode == "multi_to_single" {
					channelIndex = 0
				}
				assert.Equal(t, inputIndex, result.Data.Results[i].InputIndex)
				assert.Equal(t, created[channelIndex].Id, result.Data.Results[i].ChannelID)
				results = append(results, map[string]int{"input_index": inputIndex, "channel_id": created[channelIndex].Id})
			}
			if tc.mode == "multi_to_single" && len(created) == 1 {
				assert.Equal(t, len(tc.wantInputIndices), created[0].ChannelInfo.MultiKeySize)
			}
			data := map[string]any{"ids": result.Data.IDs, "results": results}
			if len(created) == 1 {
				require.NotNil(t, result.Data.ID)
				assert.Equal(t, created[0].Id, *result.Data.ID)
				data["id"] = created[0].Id
			} else {
				assert.Nil(t, result.Data.ID)
			}
			expected, err := common.Marshal(map[string]any{
				"success":         true,
				"message":         "",
				"data":            data,
				"unpriced_models": []string{"test-model"},
			})
			require.NoError(t, err)
			assert.JSONEq(t, string(expected), response.Body.String(), "the response must contain only IDs, not channel credentials")
		})
	}
}

func TestAddChannelInvalidVertexBatchDoesNotReturnResults(t *testing.T) {
	rootID := setupChannelCreateTest(t)
	for _, mode := range []string{"batch", "multi_to_single"} {
		for _, key := range []string{"[]", `["", "  "]`, "[{"} {
			t.Run(mode+"/"+key, func(t *testing.T) {
				request, err := common.Marshal(AddChannelRequest{Mode: mode, Channel: &model.Channel{
					Name: "invalid-vertex-array", Type: constant.ChannelTypeVertexAi, Key: key,
					Models: "test-model", Group: "default", Other: `{"default":"us-central1"}`,
				}})
				require.NoError(t, err)
				response := postAddChannel(t, rootID, common.RoleRootUser, string(request))
				assert.Equal(t, http.StatusOK, response.Code)
				var result map[string]any
				require.NoError(t, common.Unmarshal(response.Body.Bytes(), &result))
				assert.Equal(t, false, result["success"])
				assert.NotEmpty(t, result["message"])
				assert.NotContains(t, result, "data")
				var count int64
				require.NoError(t, model.DB.Model(&model.Channel{}).Where("name = ?", "invalid-vertex-array").Count(&count).Error)
				assert.Zero(t, count)
			})
		}
	}
}

func TestAddChannelRollbackDoesNotReturnIDs(t *testing.T) {
	rootID := setupChannelCreateTest(t)
	// Force a real database error in the second chunk, after the first 50 rows
	// received IDs. This constraint exists only in the isolated test database.
	column := `"key"`
	if common.UsingMainDatabase(common.DatabaseTypeMySQL) {
		column = "`key`(191)"
	}
	const indexName = "channel_create_test_unique_key"
	require.NoError(t, model.DB.Exec("CREATE UNIQUE INDEX "+indexName+" ON channels ("+column+")").Error)
	t.Cleanup(func() { require.NoError(t, model.DB.Migrator().DropIndex(&model.Channel{}, indexName)) })
	keys := make([]string, 51)
	for i := range keys[:50] {
		keys[i] = fmt.Sprintf("sk-create-rollback-%02d", i)
	}
	keys[50] = keys[0]
	request, err := common.Marshal(AddChannelRequest{Mode: "batch", Channel: &model.Channel{
		Name: "created-id-rollback", Type: 1, Key: strings.Join(keys, "\n"), Models: "test-model", Group: "default",
	}})
	require.NoError(t, err)
	response := postAddChannel(t, rootID, common.RoleRootUser, string(request))
	assert.Equal(t, http.StatusOK, response.Code)
	var result map[string]any
	require.NoError(t, common.Unmarshal(response.Body.Bytes(), &result))
	assert.Equal(t, false, result["success"])
	assert.NotEmpty(t, result["message"])
	assert.NotContains(t, result, "data")
	var channels, abilities int64
	require.NoError(t, model.DB.Model(&model.Channel{}).Where("name = ?", "created-id-rollback").Count(&channels).Error)
	require.NoError(t, model.DB.Model(&model.Ability{}).Count(&abilities).Error)
	assert.Zero(t, channels)
	assert.Zero(t, abilities)
}

func TestAddChannelPanicRollsBackWithoutSuccess(t *testing.T) {
	rootID := setupChannelCreateTest(t)
	database := model.DB
	channelCreates := 0
	const callback = "test:channel-create-panic"
	require.NoError(t, database.Callback().Create().Before("gorm:create").Register(callback, func(tx *gorm.DB) {
		if tx.Statement.Table == "channels" {
			channelCreates++
			if channelCreates == 2 {
				panic("second channel chunk failed")
			}
		}
	}))
	t.Cleanup(func() { require.NoError(t, database.Callback().Create().Remove(callback)) })
	keys := make([]string, 51)
	for i := range keys {
		keys[i] = fmt.Sprintf("sk-create-panic-%02d", i)
	}
	request, err := common.Marshal(AddChannelRequest{Mode: "batch", Channel: &model.Channel{
		Name: "created-id-panic", Type: 1, Key: strings.Join(keys, "\n"), Models: "test-model", Group: "default",
	}})
	require.NoError(t, err)
	require.PanicsWithValue(t, "second channel chunk failed", func() {
		postAddChannel(t, rootID, common.RoleRootUser, string(request))
	}, "a rolled-back transaction must not reach the success response")
	assert.Equal(t, 2, channelCreates)
	var channels, abilities int64
	require.NoError(t, database.Model(&model.Channel{}).Where("name = ?", "created-id-panic").Count(&channels).Error)
	require.NoError(t, database.Model(&model.Ability{}).Count(&abilities).Error)
	assert.Zero(t, channels)
	assert.Zero(t, abilities)
}

func TestAddChannelRefreshesMemoryCacheForImmediateRouting(t *testing.T) {
	rootID := setupChannelCreateTest(t)
	common.MemoryCacheEnabled = true
	require.NoError(t, model.ReloadChannelCache())

	before, err := model.GetCandidateChannels("default", "zz-cache-new-model", 0, nil, nil)
	require.NoError(t, err)
	require.Empty(t, before)

	request, err := common.Marshal(AddChannelRequest{
		Mode: "single",
		Channel: &model.Channel{
			Name:   "cache-refresh-channel",
			Type:   constant.ChannelTypeOpenAI,
			Key:    "sk-cache-refresh",
			Models: "zz-cache-new-model",
			Group:  "default",
		},
	})
	require.NoError(t, err)
	response := postAddChannel(t, rootID, common.RoleRootUser, string(request))
	require.Equal(t, http.StatusOK, response.Code)
	var result struct {
		Success bool `json:"success"`
	}
	require.NoError(t, common.Unmarshal(response.Body.Bytes(), &result))
	require.True(t, result.Success, response.Body.String())

	after, err := model.GetCandidateChannels("default", "zz-cache-new-model", 0, nil, nil)
	require.NoError(t, err)
	require.Len(t, after, 1)
	assert.Equal(t, "cache-refresh-channel", after[0].Name)
}

func TestAddChannelAllowsSharedModelAcrossChannels(t *testing.T) {
	rootID := setupChannelCreateTest(t)
	for _, name := range []string{"shared-model-a", "shared-model-b"} {
		request, err := common.Marshal(AddChannelRequest{
			Mode: "single",
			Channel: &model.Channel{
				Name:   name,
				Type:   constant.ChannelTypeOpenAI,
				Key:    "sk-" + name,
				Models: "gpt-4o-mini",
				Group:  "default,vip",
			},
		})
		require.NoError(t, err)
		response := postAddChannel(t, rootID, common.RoleRootUser, string(request))
		require.Equal(t, http.StatusOK, response.Code)
		var result struct {
			Success bool   `json:"success"`
			Message string `json:"message"`
		}
		require.NoError(t, common.Unmarshal(response.Body.Bytes(), &result))
		require.True(t, result.Success, result.Message)
	}
	candidates, err := model.GetCandidateChannels("vip", "gpt-4o-mini", 0, nil, nil)
	require.NoError(t, err)
	require.Len(t, candidates, 2)
}

func TestAddChannelAcceptsLongMultiGroupList(t *testing.T) {
	rootID := setupChannelCreateTest(t)
	request, err := common.Marshal(AddChannelRequest{
		Mode: "single",
		Channel: &model.Channel{
			Name:   "oversized-groups",
			Type:   constant.ChannelTypeOpenAI,
			Key:    "sk-oversized-groups",
			Models: "gpt-4o-mini",
			Group:  "default,vip,svip,enterprise,education,research,internal,partner,ops",
		},
	})
	require.NoError(t, err)
	response := postAddChannel(t, rootID, common.RoleRootUser, string(request))
	require.Equal(t, http.StatusOK, response.Code)
	var result struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
	}
	require.NoError(t, common.Unmarshal(response.Body.Bytes(), &result))
	require.True(t, result.Success, result.Message)
}

func TestAddChannelRejectsOversizedGroupName(t *testing.T) {
	rootID := setupChannelCreateTest(t)
	request, err := common.Marshal(AddChannelRequest{
		Mode: "single",
		Channel: &model.Channel{
			Name:   "oversized-group-name",
			Type:   constant.ChannelTypeOpenAI,
			Key:    "sk-oversized-group-name",
			Models: "gpt-4o-mini",
			Group:  "abcdefghijklmnopqrstuvwxyzabcdefghijklmnopqrstuvwxyzabcdefghijklm",
		},
	})
	require.NoError(t, err)
	response := postAddChannel(t, rootID, common.RoleRootUser, string(request))
	require.Equal(t, http.StatusOK, response.Code)
	var result struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
	}
	require.NoError(t, common.Unmarshal(response.Body.Bytes(), &result))
	require.False(t, result.Success)
	assert.Contains(t, result.Message, "channel group name exceeds 64 characters")
}

func TestAddChannelAcceptsMultibyteGroupListWithinCharLimit(t *testing.T) {
	rootID := setupChannelCreateTest(t)
	group := "一二三四五六七八九十一二三四五六七八九十一二"
	require.Greater(t, len(group), 64)
	require.LessOrEqual(t, len([]rune(group)), 64)
	request, err := common.Marshal(AddChannelRequest{
		Mode: "single",
		Channel: &model.Channel{
			Name:   "multibyte-groups",
			Type:   constant.ChannelTypeOpenAI,
			Key:    "sk-multibyte-groups",
			Models: "gpt-4o-mini",
			Group:  group,
		},
	})
	require.NoError(t, err)
	response := postAddChannel(t, rootID, common.RoleRootUser, string(request))
	require.Equal(t, http.StatusOK, response.Code)
	var result struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
	}
	require.NoError(t, common.Unmarshal(response.Body.Bytes(), &result))
	require.True(t, result.Success, result.Message)
}

func TestAddChannelReportsUnpricedModels(t *testing.T) {
	rootID := setupChannelCreateTest(t)
	ratio_setting.InitRatioSettings()
	require.True(t, helper.HasModelBillingConfig("gpt-4o-mini"))
	require.False(t, helper.HasModelBillingConfig("kling-v3"))

	request, err := common.Marshal(AddChannelRequest{
		Mode: "single",
		Channel: &model.Channel{
			Name:   "unpriced-report",
			Type:   constant.ChannelTypeOpenAI,
			Key:    "sk-unpriced-report",
			Models: "gpt-4o-mini, kling-v3, gpt-4o-mini",
			Group:  "default",
		},
	})
	require.NoError(t, err)
	response := postAddChannel(t, rootID, common.RoleRootUser, string(request))
	require.Equal(t, http.StatusOK, response.Code)
	var result struct {
		Success        bool     `json:"success"`
		UnpricedModels []string `json:"unpriced_models"`
	}
	require.NoError(t, common.Unmarshal(response.Body.Bytes(), &result))
	require.True(t, result.Success, response.Body.String())
	require.Equal(t, []string{"kling-v3"}, result.UnpricedModels)
}

func TestUpdateChannelReportsUnpricedModels(t *testing.T) {
	rootID := setupChannelCreateTest(t)
	ratio_setting.InitRatioSettings()
	require.True(t, helper.HasModelBillingConfig("gpt-4o-mini"))
	require.False(t, helper.HasModelBillingConfig("kling-v3"))

	request, err := common.Marshal(AddChannelRequest{
		Mode: "single",
		Channel: &model.Channel{
			Name:   "unpriced-update",
			Type:   constant.ChannelTypeOpenAI,
			Key:    "sk-unpriced-update",
			Models: "gpt-4o-mini,kling-v3",
			Group:  "default",
		},
	})
	require.NoError(t, err)
	created := postAddChannel(t, rootID, common.RoleRootUser, string(request))
	require.Equal(t, http.StatusOK, created.Code)
	var createdChannel model.Channel
	require.NoError(t, model.DB.Where("name = ?", "unpriced-update").First(&createdChannel).Error)

	putUpdate := func(body string) []string {
		t.Helper()
		gin.SetMode(gin.TestMode)
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Set("id", rootID)
		ctx.Set("role", common.RoleRootUser)
		ctx.Request = httptest.NewRequest(http.MethodPut, "/api/channel/", strings.NewReader(body))
		ctx.Request.Header.Set("Content-Type", "application/json")
		UpdateChannel(ctx)
		require.Equal(t, http.StatusOK, recorder.Code)
		var result struct {
			Success        bool     `json:"success"`
			Message        string   `json:"message"`
			UnpricedModels []string `json:"unpriced_models"`
		}
		require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &result))
		require.True(t, result.Success, result.Message)
		return result.UnpricedModels
	}

	require.Equal(t, []string{"kling-v3"}, putUpdate(fmt.Sprintf(`{"id":%d,"name":"unpriced-update-renamed"}`, createdChannel.Id)))
	require.Equal(t, []string{"kling-v3"}, putUpdate(fmt.Sprintf(`{"id":%d,"models":"gpt-4o-mini,kling-v3"}`, createdChannel.Id)))
}

func TestUpdateChannelOmittedBaseURLKeepsStoredAzureAddress(t *testing.T) {
	rootID := setupChannelCreateTest(t)
	ratio_setting.InitRatioSettings()

	baseURL := "https://example.openai.azure.com"
	request, err := common.Marshal(AddChannelRequest{
		Mode: "single",
		Channel: &model.Channel{
			Name:    "azure-keep-url",
			Type:    constant.ChannelTypeAzure,
			Key:     "sk-azure-keep-url",
			Models:  "gpt-4o-mini",
			Group:   "default",
			BaseURL: &baseURL,
		},
	})
	require.NoError(t, err)
	created := postAddChannel(t, rootID, common.RoleRootUser, string(request))
	require.Equal(t, http.StatusOK, created.Code)
	var createdChannel model.Channel
	require.NoError(t, model.DB.Where("name = ?", "azure-keep-url").First(&createdChannel).Error)

	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Set("id", rootID)
	ctx.Set("role", common.RoleRootUser)
	ctx.Request = httptest.NewRequest(http.MethodPut, "/api/channel/", strings.NewReader(fmt.Sprintf(`{"id":%d,"type":%d,"name":"azure-keep-url-renamed"}`, createdChannel.Id, constant.ChannelTypeAzure)))
	ctx.Request.Header.Set("Content-Type", "application/json")
	UpdateChannel(ctx)
	require.Equal(t, http.StatusOK, recorder.Code)
	var result struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &result))
	require.True(t, result.Success, result.Message)

	var updated model.Channel
	require.NoError(t, model.DB.First(&updated, createdChannel.Id).Error)
	assert.Equal(t, "azure-keep-url-renamed", updated.Name)
	require.NotNil(t, updated.BaseURL)
	assert.Equal(t, baseURL, *updated.BaseURL)
}

func TestUpdateChannelVertexMultiKeyAppendWithoutTypeAndRejectsCyclicMapping(t *testing.T) {
	rootID := setupChannelCreateTest(t)
	ratio_setting.InitRatioSettings()

	firstKey := `{"type":"service_account","project_id":"p1","private_key":"k1"}`
	secondKey := "{\n  \"type\": \"service_account\",\n  \"project_id\": \"p2\",\n  \"private_key\": \"k2\"\n}"
	channel := &model.Channel{
		Name:   "vertex-multi",
		Type:   constant.ChannelTypeVertexAi,
		Key:    "[" + firstKey + "]",
		Models: "gemini-2.5-pro",
		Group:  "default",
		Other:  `{"default":"us-central1"}`,
		ChannelInfo: model.ChannelInfo{
			IsMultiKey:   true,
			MultiKeySize: 1,
		},
	}
	require.NoError(t, channel.Insert())

	putUpdate := func(payload string) (bool, string) {
		gin.SetMode(gin.TestMode)
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Set("id", rootID)
		ctx.Set("role", common.RoleRootUser)
		ctx.Request = httptest.NewRequest(http.MethodPut, "/api/channel/", strings.NewReader(payload))
		ctx.Request.Header.Set("Content-Type", "application/json")
		UpdateChannel(ctx)
		require.Equal(t, http.StatusOK, recorder.Code)
		var result struct {
			Success bool   `json:"success"`
			Message string `json:"message"`
		}
		require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &result))
		return result.Success, result.Message
	}

	// Partial update omitting type and settings appends a multiline JSON key without splitting by newline.
	appendBody, err := common.Marshal(map[string]any{
		"id":       channel.Id,
		"key_mode": "append",
		"key":      secondKey,
	})
	require.NoError(t, err)
	ok, msg := putUpdate(string(appendBody))
	require.True(t, ok, msg)

	var updated model.Channel
	require.NoError(t, model.DB.First(&updated, channel.Id).Error)
	var storedKeys []map[string]any
	require.NoError(t, common.UnmarshalJsonStr(updated.Key, &storedKeys))
	require.Len(t, storedKeys, 2)
	assert.Equal(t, "p1", storedKeys[0]["project_id"])
	assert.Equal(t, "p2", storedKeys[1]["project_id"])

	// Invalid JSON and cyclic model_mapping are rejected on save.
	ok, _ = putUpdate(fmt.Sprintf(`{"id":%d,"model_mapping":"{\"a\":\"b\",}"}`, channel.Id))
	assert.False(t, ok)
	ok, _ = putUpdate(fmt.Sprintf(`{"id":%d,"model_mapping":"{\"a\":\"b\",\"b\":\"a\"}"}`, channel.Id))
	assert.False(t, ok)
	// Self-map stays valid.
	ok, msg = putUpdate(fmt.Sprintf(`{"id":%d,"model_mapping":"{\"gemini-2.5-pro\":\"gemini-2.5-pro\"}"}`, channel.Id))
	assert.True(t, ok, msg)

	// Vertex API-key multi-key channel sending empty settings preserves stored vertex_key_type=api_key on append.
	apiKeyCh := &model.Channel{
		Name:          "vertex-api-key-multi",
		Type:          constant.ChannelTypeVertexAi,
		Key:           "AIzaKey1\nAIzaKey2",
		Models:        "gemini-2.5-pro",
		Group:         "default",
		OtherSettings: `{"vertex_key_type":"api_key"}`,
		ChannelInfo:   model.ChannelInfo{IsMultiKey: true, MultiKeySize: 2},
	}
	require.NoError(t, apiKeyCh.Insert())
	ok, msg = putUpdate(fmt.Sprintf(`{"id":%d,"settings":"","key_mode":"append","key":"AIzaKey3"}`, apiKeyCh.Id))
	require.True(t, ok, msg)
	var updatedAPIKey model.Channel
	require.NoError(t, model.DB.First(&updatedAPIKey, apiKeyCh.Id).Error)
	assert.Equal(t, "AIzaKey1\nAIzaKey2\nAIzaKey3", updatedAPIKey.Key)
}

func TestEditTagChannelsReportsUnpricedModels(t *testing.T) {
	rootID := setupChannelCreateTest(t)
	ratio_setting.InitRatioSettings()
	require.False(t, helper.HasModelBillingConfig("kling-v3"))

	channel := &model.Channel{
		Name:   "unpriced-tag",
		Type:   constant.ChannelTypeOpenAI,
		Key:    "sk-unpriced-tag",
		Models: "gpt-4o-mini",
		Group:  "default",
		Tag:    common.GetPointer("unpriced-tag"),
	}
	require.NoError(t, channel.Insert())

	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Set("id", rootID)
	ctx.Set("role", common.RoleRootUser)
	ctx.Request = httptest.NewRequest(http.MethodPut, "/api/channel/tag", strings.NewReader(`{"tag":"unpriced-tag","models":"gpt-4o-mini,kling-v3"}`))
	ctx.Request.Header.Set("Content-Type", "application/json")
	EditTagChannels(ctx)
	require.Equal(t, http.StatusOK, recorder.Code)
	var result struct {
		Success        bool     `json:"success"`
		Message        string   `json:"message"`
		UnpricedModels []string `json:"unpriced_models"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &result))
	require.True(t, result.Success, result.Message)
	require.Equal(t, []string{"kling-v3"}, result.UnpricedModels)
}

func TestAddChannelBatchKeyPrefixDoesNotAccumulateNames(t *testing.T) {
	rootID := setupChannelCreateTest(t)
	ratio_setting.InitRatioSettings()

	reqBody, err := common.Marshal(AddChannelRequest{
		Mode:                      "batch",
		BatchAddSetKeyPrefix2Name: true,
		Channel: &model.Channel{
			Name:   "Pool",
			Type:   constant.ChannelTypeOpenAI,
			Key:    "sk-aaaa1111xxxx\nsk-bbbb2222yyyy\nsk-cccc3333zzzz",
			Models: "gpt-4o-mini",
			Group:  "default",
		},
	})
	require.NoError(t, err)

	response := postAddChannel(t, rootID, common.RoleRootUser, string(reqBody))
	require.Equal(t, http.StatusOK, response.Code)
	var result struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
		Data    struct {
			IDs []int `json:"ids"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(response.Body.Bytes(), &result))
	require.True(t, result.Success, result.Message)
	require.Len(t, result.Data.IDs, 3)

	var created []model.Channel
	require.NoError(t, model.DB.Where("id IN ?", result.Data.IDs).Order("id ASC").Find(&created).Error)
	require.Len(t, created, 3)
	assert.Equal(t, []string{"Pool sk-aaaa1", "Pool sk-bbbb2", "Pool sk-cccc3"}, []string{created[0].Name, created[1].Name, created[2].Name})
	assert.Equal(t, []string{"sk-aaaa1111xxxx", "sk-bbbb2222yyyy", "sk-cccc3333zzzz"}, []string{created[0].Key, created[1].Key, created[2].Key})
}
