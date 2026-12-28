package middleware

import (
	"bytes"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	taskdto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func setupVolcAssetAffinityTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	require.NoError(t, i18n.Init())

	originalDB := model.DB
	originalMemoryCacheEnabled := common.MemoryCacheEnabled
	originalAutoGroups := setting.AutoGroups2JsonString()
	originalUsableGroups := setting.UserUsableGroups2JSONString()
	originalGroupRatios := ratio_setting.GroupRatio2JSONString()
	originalMaxTokenAutoGroups := setting.GetMaxTokenAutoGroups()

	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(
		&model.Channel{},
		&model.Ability{},
		&model.VolcAssetCredential{},
		&model.VolcAssetBinding{},
	))

	model.DB = db
	common.MemoryCacheEnabled = true
	require.NoError(t, setting.UpdateAutoGroupsByJsonString(`["vip","default"]`))
	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"Default","vip":"VIP","internal":"Internal"}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1,"vip":2,"internal":1}`))
	require.NoError(t, setting.UpdateMaxTokenAutoGroups("2"))

	t.Cleanup(func() {
		model.DB = originalDB
		common.MemoryCacheEnabled = originalMemoryCacheEnabled
		require.NoError(t, setting.UpdateAutoGroupsByJsonString(originalAutoGroups))
		require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(originalUsableGroups))
		require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(originalGroupRatios))
		require.NoError(t, setting.UpdateMaxTokenAutoGroups(fmt.Sprintf("%d", originalMaxTokenAutoGroups)))

		if originalMemoryCacheEnabled && originalDB != nil &&
			originalDB.Migrator().HasTable(&model.Channel{}) && originalDB.Migrator().HasTable(&model.Ability{}) {
			model.InitChannelCache()
		}
		if sqlDB, closeErr := db.DB(); closeErr == nil {
			require.NoError(t, sqlDB.Close())
		}
	})
	return db
}

func seedAffinityChannel(t *testing.T, db *gorm.DB, id int, status int, isMultiKey bool, group, modelName string) {
	t.Helper()
	priority := int64(100)
	weight := uint(100)
	ch := &model.Channel{
		Id:       id,
		Type:     constant.ChannelTypeDoubaoVideo,
		Key:      fmt.Sprintf("sk-test-%d", id),
		Status:   status,
		Name:     fmt.Sprintf("affinity-ch-%d", id),
		Models:   modelName,
		Group:    group,
		Priority: &priority,
		Weight:   &weight,
		ChannelInfo: model.ChannelInfo{
			IsMultiKey: isMultiKey,
		},
	}
	require.NoError(t, db.Create(ch).Error)
	if status == common.ChannelStatusEnabled {
		for g := range strings.SplitSeq(group, ",") {
			for m := range strings.SplitSeq(modelName, ",") {
				require.NoError(t, db.Create(&model.Ability{
					Group:     strings.TrimSpace(g),
					Model:     strings.TrimSpace(m),
					ChannelId: id,
					Enabled:   true,
					Priority:  &priority,
					Weight:    weight,
				}).Error)
			}
		}
	}
	model.InitChannelCache()
}

func newAffinityRequestContext(method, path, contentType, body string, userId int) (*gin.Context, *httptest.ResponseRecorder) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(method, path, strings.NewReader(body))
	if contentType != "" {
		c.Request.Header.Set("Content-Type", contentType)
	}
	c.Set("id", userId)
	return c, rec
}

func TestResolveVolcAssetAffinityEscapeBypassCrossTenantCrossChannelAndBase64(t *testing.T) {
	db := setupVolcAssetAffinityTestDB(t)
	seedAffinityChannel(t, db, 10, common.ChannelStatusEnabled, false, "default", "doubao-seedance-2.0")
	seedAffinityChannel(t, db, 20, common.ChannelStatusEnabled, true, "default", "doubao-seedance-2.5")
	seedAffinityChannel(t, db, 30, common.ChannelStatusManuallyDisabled, false, "default", "doubao-seedance-2.0")

	for _, b := range []*model.VolcAssetBinding{
		{ResourceType: model.VolcAssetResourceTypeAsset, ResourceId: "asset-u1-ch10", ChannelId: 10, UserId: 1, Status: "Active"},
		{ResourceType: model.VolcAssetResourceTypeAsset, ResourceId: "asset-u1-ch20", ChannelId: 20, UserId: 1, Status: "Active"},
		{ResourceType: model.VolcAssetResourceTypeAsset, ResourceId: "asset-u1-disabled", ChannelId: 30, UserId: 1, Status: "Active"},
		{ResourceType: model.VolcAssetResourceTypeAsset, ResourceId: "asset-u2-victim", ChannelId: 10, UserId: 2, Status: "Active"},
	} {
		_, err := model.CreateVolcAssetBinding(b)
		require.NoError(t, err)
	}

	// 1. Escaped JSON bypasses (asset:\/\/ and \u0061sset://) targeting another user's asset must be blocked with 403.
	escapePayloads := []struct {
		name string
		body string
	}{
		{
			name: "escaped slash",
			body: `{"model":"doubao-seedance-2.0","content":[{"type":"image_url","image_url":{"url":"asset:\/\/asset-u2-victim"}}]}`,
		},
		{
			name: "unicode escaped scheme",
			body: `{"model":"doubao-seedance-2.0","content":[{"type":"image_url","image_url":{"url":"\u0061sset://asset-u2-victim"}}]}`,
		},
		{
			name: "unicode escaped uppercase and slashes",
			body: `{"model":"doubao-seedance-2.0","input":[{"content":[{"type":"input_image","image_url":"\u0041SSET:\u002f\u002fasset-u2-victim"}]}]}`,
		},
		{
			name: "space padded input_reference",
			body: `{"model":"doubao-seedance-2.0","input_reference":"   asset://asset-u2-victim   "}`,
		},
	}
	for _, tc := range escapePayloads {
		t.Run(tc.name, func(t *testing.T) {
			c, rec := newAffinityRequestContext(http.MethodPost, "/v1/videos", "application/json", tc.body, 1)
			ResolveVolcAssetAffinity()(c)
			assert.True(t, c.IsAborted())
			assert.Equal(t, http.StatusForbidden, rec.Code)
			assert.Contains(t, rec.Body.String(), "asset_access_denied")
		})
	}

	for _, field := range []string{"first_frame", "firstFrame", "first_frame_url", "lastFrame", "last_frame_url", "end_frame", "ref_videos", "refVideos", "ref_images", "refImages", "refAudios", "reference_audio", "input_video", "media"} {
		t.Run(field, func(t *testing.T) {
			nested := fmt.Sprintf(`{"%s":[{"url":"asset://asset-u2-victim"}]}`, field)
			for _, body := range []string{nested, `{"input":` + nested + `}`, `{"metadata":{"extra_body":{"input":` + nested + `}}}`} {
				c, rec := newAffinityRequestContext(http.MethodPost, "/v1/videos", "application/json", body, 1)
				ResolveVolcAssetAffinity()(c)
				require.Equal(t, http.StatusForbidden, rec.Code, body)
			}
			var buf bytes.Buffer
			writer := multipart.NewWriter(&buf)
			require.NoError(t, writer.WriteField(field, `{"url":"asset://asset-u2-victim"}`))
			require.NoError(t, writer.Close())
			c, rec := newAffinityRequestContext(http.MethodPost, "/v1/videos", writer.FormDataContentType(), buf.String(), 1)
			ResolveVolcAssetAffinity()(c)
			assert.Equal(t, http.StatusForbidden, rec.Code)
		})
	}
	cPG, recPG := newAffinityRequestContext(http.MethodPost, "/pg/chat/completions", "application/json", `{"messages":[{"content":[{"type":"image_url","image_url":{"url":"asset://asset-u1-ch10"}}]}]}`, 1)
	ResolveVolcAssetAffinity()(cPG)
	require.False(t, cPG.IsAborted(), recPG.Body.String())
	require.NoError(t, ValidateOutboundVolcAssets(cPG, []byte(`{"firstFrame":"asset://asset-u1-ch10"}`)))
	require.Error(t, ValidateOutboundVolcAssets(cPG, []byte(`{"firstFrame":"asset://asset-u2-victim"}`)))

	// 2. Cross-channel asset mixing returns 400.
	cMix, recMix := newAffinityRequestContext(
		http.MethodPost,
		"/api/v3/contents/generations/tasks",
		"application/json",
		`{"model":"doubao-seedance-2.0","content":[{"type":"image_url","image_url":{"url":"asset://asset-u1-ch10"}},{"type":"video_url","video_url":{"url":"asset://asset-u1-ch20"}}]}`,
		1,
	)
	ResolveVolcAssetAffinity()(cMix)
	assert.True(t, cMix.IsAborted())
	assert.Equal(t, http.StatusBadRequest, recMix.Code)
	assert.Contains(t, recMix.Body.String(), "asset_cross_channel_conflict")

	// 3. Disabled channel returns 400 asset_channel_unavailable.
	cDisabled, recDisabled := newAffinityRequestContext(
		http.MethodPost,
		"/v1/videos",
		"application/json",
		`{"model":"doubao-seedance-2.0","image":"asset://asset-u1-disabled"}`,
		1,
	)
	ResolveVolcAssetAffinity()(cDisabled)
	assert.True(t, cDisabled.IsAborted())
	assert.Equal(t, http.StatusBadRequest, recDisabled.Code)
	assert.Contains(t, recDisabled.Body.String(), "asset_channel_unavailable")

	// 4. Single-key channel pins with PinRetrySingleAttempt; multi-key channel pins with PinRetrySameChannel.
	// Also wrap BodyStorage with streamedBodyStorage to prove storage.Bytes() is NEVER called,
	// and embed a large (>4KB) Base64 data URI before the asset:// reference.
	largeBase64 := "data:image/png;base64," + strings.Repeat("A", 128<<10)
	largeJSON := `{"model":"doubao-seedance-2.0","content":[{"type":"image_url","image_url":{"url":"` + largeBase64 + `"}},{"type":"image_url","image_url":{"url":"asset://asset-u1-ch10"}}]}`
	cSingle, recSingle := newAffinityRequestContext(http.MethodPost, "/v1/videos", "application/json", "", 1)
	rawStorage, err := common.CreateBodyStorage([]byte(largeJSON))
	require.NoError(t, err)
	t.Cleanup(func() { _ = rawStorage.Close() })
	cSingle.Set(common.KeyBodyStorage, streamedBodyStorage{BodyStorage: rawStorage})
	ResolveVolcAssetAffinity()(cSingle)
	assert.False(t, cSingle.IsAborted(), recSingle.Body.String())
	pin, found, _ := service.GetChannelConstraints(cSingle).ResolvedPin()
	require.True(t, found)
	assert.Equal(t, 10, pin.ChannelId)
	assert.Equal(t, taskdto.PinSourceVolcAsset, pin.Source)
	assert.Equal(t, taskdto.PinRetrySingleAttempt, pin.RetryMode)

	cMulti, recMulti := newAffinityRequestContext(
		http.MethodPost,
		"/v1/videos",
		"application/json",
		`{"model":"doubao-seedance-2.5","metadata":{"content":[{"type":"audio_url","audio_url":{"url":"asset://asset-u1-ch20"}}]}}`,
		1,
	)
	ResolveVolcAssetAffinity()(cMulti)
	assert.False(t, cMulti.IsAborted(), recMulti.Body.String())
	pinMulti, foundMulti, _ := service.GetChannelConstraints(cMulti).ResolvedPin()
	require.True(t, foundMulti)
	assert.Equal(t, 20, pinMulti.ChannelId)
	assert.Equal(t, taskdto.PinRetrySameChannel, pinMulti.RetryMode)

	// 5. Prompt text containing asset:// must NOT trigger false-positive rejection.
	cPrompt, recPrompt := newAffinityRequestContext(
		http.MethodPost,
		"/v1/videos",
		"application/json",
		`{"model":"doubao-seedance-2.0","prompt":"mention asset://not-owned-in-text only"}`,
		1,
	)
	ResolveVolcAssetAffinity()(cPrompt)
	assert.False(t, cPrompt.IsAborted(), recPrompt.Body.String())
	_, promptPinned, _ := service.GetChannelConstraints(cPrompt).ResolvedPin()
	assert.False(t, promptPinned)

	// 6. Multipart form-data only scans text fields (e.g. metadata), skips binary file uploads.
	var mpBuf bytes.Buffer
	mpWriter := multipart.NewWriter(&mpBuf)
	filePart, err := mpWriter.CreateFormFile("file", "sample.bin")
	require.NoError(t, err)
	_, err = filePart.Write([]byte("binary-data-containing-asset://not-a-real-asset"))
	require.NoError(t, err)
	require.NoError(t, mpWriter.WriteField("metadata", `{"content":[{"type":"image_url","image_url":{"url":"asset://asset-u1-ch10"}}]}`))
	require.NoError(t, mpWriter.Close())

	cMP, recMP := newAffinityRequestContext(http.MethodPost, "/v1/videos", mpWriter.FormDataContentType(), mpBuf.String(), 1)
	ResolveVolcAssetAffinity()(cMP)
	assert.False(t, cMP.IsAborted(), recMP.Body.String())
	pinMP, foundMP, _ := service.GetChannelConstraints(cMP).ResolvedPin()
	require.True(t, foundMP)
	assert.Equal(t, 10, pinMP.ChannelId)
}

func TestPinSourceVolcAssetEnforcesTokenModelLimitGroupIsolationAndConflict(t *testing.T) {
	db := setupVolcAssetAffinityTestDB(t)
	seedAffinityChannel(t, db, 40, common.ChannelStatusEnabled, false, "vip", "doubao-seedance-2.0")
	seedAffinityChannel(t, db, 50, common.ChannelStatusEnabled, false, "default", "doubao-seedance-2.5")

	// 1. PinSourceVolcAsset MUST NOT bypass TokenModelLimitAllows in Distribute().
	cLimit, recLimit := newAffinityRequestContext(
		http.MethodPost,
		"/v1/video/generations",
		"application/json",
		`{"model":"doubao-seedance-2.0"}`,
		1,
	)
	common.SetContextKey(cLimit, constant.ContextKeyUsingGroup, "vip")
	common.SetContextKey(cLimit, constant.ContextKeyUserGroup, "vip")
	common.SetContextKey(cLimit, constant.ContextKeyTokenModelLimitEnabled, true)
	common.SetContextKey(cLimit, constant.ContextKeyTokenModelLimit, map[string]bool{"cheap-model": true})
	service.GetChannelConstraints(cLimit).AddPin(taskdto.ChannelPin{
		ChannelId: 40,
		Source:    taskdto.PinSourceVolcAsset,
		Rank:      taskdto.PinRankVolcAsset,
		RetryMode: taskdto.PinRetrySingleAttempt,
	})
	Distribute()(cLimit)
	assert.True(t, cLimit.IsAborted())
	assert.Equal(t, http.StatusForbidden, recLimit.Code)

	// 2. Group isolation: token in "default" group CANNOT reach pinned channel 40 in "vip" group.
	cGroup, _ := newAffinityRequestContext(http.MethodPost, "/v1/videos", "application/json", `{"model":"doubao-seedance-2.0"}`, 1)
	common.SetContextKey(cGroup, constant.ContextKeyUsingGroup, "default")
	common.SetContextKey(cGroup, constant.ContextKeyUserGroup, "default")
	service.GetChannelConstraints(cGroup).AddPin(taskdto.ChannelPin{
		ChannelId: 40,
		Source:    taskdto.PinSourceVolcAsset,
		Rank:      taskdto.PinRankVolcAsset,
		RetryMode: taskdto.PinRetrySingleAttempt,
	})
	_, _, groupErr := service.SelectChannelForRequest(cGroup, "doubao-seedance-2.0", &service.RetryParam{
		Ctx: cGroup, ModelName: "doubao-seedance-2.0", TokenGroup: "default",
	})
	require.NotNil(t, groupErr)
	assert.Equal(t, http.StatusForbidden, groupErr.StatusCode)
	assert.Equal(t, "volc_asset_channel_forbidden", string(groupErr.Code))

	// 3. Auto group expansion permits pinned channel 40 when "vip" is in token auto groups.
	cAuto, _ := newAffinityRequestContext(http.MethodPost, "/v1/videos", "application/json", `{"model":"doubao-seedance-2.0"}`, 1)
	common.SetContextKey(cAuto, constant.ContextKeyUsingGroup, "auto")
	common.SetContextKey(cAuto, constant.ContextKeyUserGroup, "default")
	common.SetContextKey(cAuto, constant.ContextKeyTokenAutoGroups, []string{"vip", "default"})
	service.GetChannelConstraints(cAuto).AddPin(taskdto.ChannelPin{
		ChannelId: 40,
		Source:    taskdto.PinSourceVolcAsset,
		Rank:      taskdto.PinRankVolcAsset,
		RetryMode: taskdto.PinRetrySingleAttempt,
	})
	selectedCh, selectedGroup, autoErr := service.SelectChannelForRequest(cAuto, "doubao-seedance-2.0", &service.RetryParam{
		Ctx: cAuto, ModelName: "doubao-seedance-2.0", TokenGroup: "auto",
	})
	require.Nil(t, autoErr)
	require.NotNil(t, selectedCh)
	assert.Equal(t, 40, selectedCh.Id)
	assert.Equal(t, "vip", selectedGroup)
	assert.Equal(t, "vip", common.GetContextKeyString(cAuto, constant.ContextKeyAutoGroup))

	// 4. Pin conflict between PinSourceVolcAsset and PinSourceOriginTask returns 400 (no silent override).
	cConflict, _ := newAffinityRequestContext(http.MethodPost, "/v1/videos", "application/json", `{"model":"doubao-seedance-2.0"}`, 1)
	common.SetContextKey(cConflict, constant.ContextKeyUsingGroup, "vip")
	constraints := service.GetChannelConstraints(cConflict)
	constraints.AddPin(taskdto.ChannelPin{
		ChannelId: 40,
		Source:    taskdto.PinSourceVolcAsset,
		Rank:      taskdto.PinRankVolcAsset,
		RetryMode: taskdto.PinRetrySingleAttempt,
	})
	constraints.AddPin(taskdto.ChannelPin{
		ChannelId: 50,
		Source:    taskdto.PinSourceOriginTask,
		Rank:      taskdto.PinRankOriginTask,
		RetryMode: taskdto.PinRetrySameChannel,
	})
	_, _, conflictErr := service.SelectChannelForRequest(cConflict, "doubao-seedance-2.0", &service.RetryParam{
		Ctx: cConflict, ModelName: "doubao-seedance-2.0", TokenGroup: "vip",
	})
	require.NotNil(t, conflictErr)
	assert.Equal(t, http.StatusBadRequest, conflictErr.StatusCode)
	assert.Equal(t, "volc_asset_channel_conflict", string(conflictErr.Code))
}

func TestValidateOutboundVolcAssetsGuard(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Set(contextKeyVolcAssetWhitelist, map[string]struct{}{
		"asset-verified-1": {},
	})

	// Verified asset passes.
	assert.NoError(t, ValidateOutboundVolcAssets(c, []byte(`{"content":[{"type":"image_url","image_url":{"url":"asset://asset-verified-1"}}]}`)))

	// Unverified asset (including JSON-escaped variant) is rejected.
	assert.Error(t, ValidateOutboundVolcAssets(c, []byte(`{"content":[{"type":"image_url","image_url":{"url":"asset://asset-unverified-2"}}]}`)))
	assert.Error(t, ValidateOutboundVolcAssets(c, []byte(`{"custom_field":"\u0061sset:\/\/asset-unverified-2"}`)))

	// Text/prompt fields starting with asset:// do not cause false positives.
	assert.NoError(t, ValidateOutboundVolcAssets(c, []byte(`{"prompt":"asset://literal-prompt-text","content":[{"type":"text","text":"asset://literal-text"}]}`)))

	// Missing whitelist fails closed on outbound asset:// references.
	emptyCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
	assert.Error(t, ValidateOutboundVolcAssets(emptyCtx, []byte(`{"image":"asset://sneaky"}`)))
	assert.NoError(t, ValidateOutboundVolcAssets(emptyCtx, []byte(`{"image":"https://93.184.216.34/a.png"}`)))
}

func TestVolcAssetScannerFailClosedDepthAndTruncationBypass(t *testing.T) {
	db := setupVolcAssetAffinityTestDB(t)
	seedAffinityChannel(t, db, 10, common.ChannelStatusEnabled, false, "default", "doubao-seedance-2.0")
	for _, b := range []*model.VolcAssetBinding{
		{ResourceType: model.VolcAssetResourceTypeAsset, ResourceId: "asset-u1-owned", ChannelId: 10, UserId: 1, Status: "Active"},
		{ResourceType: model.VolcAssetResourceTypeAsset, ResourceId: "asset-u2-victim", ChannelId: 10, UserId: 2, Status: "Active"},
	} {
		_, err := model.CreateVolcAssetBinding(b)
		require.NoError(t, err)
	}

	deepNesting := strings.Repeat("[", volcAssetMaxJSONScanDepth+10) + strings.Repeat("]", volcAssetMaxJSONScanDepth+10)

	// 1. Nesting depth > 128 before asset:// must fail closed (400 inbound, error outbound).
	deepPayload := `{"a":` + deepNesting + `,"model":"doubao-seedance-2.0","content":[{"type":"image_url","image_url":{"url":"asset://asset-u2-victim"}}]}`
	cDeep, recDeep := newAffinityRequestContext(http.MethodPost, "/api/v3/contents/generations/tasks", "application/json", deepPayload, 1)
	ResolveVolcAssetAffinity()(cDeep)
	assert.True(t, cDeep.IsAborted())
	assert.Equal(t, http.StatusBadRequest, recDeep.Code)
	assert.Contains(t, recDeep.Body.String(), "invalid_volc_asset_request")

	// Outbound must fail closed even when no asset IDs were extracted prior to error.
	cOut, _ := gin.CreateTestContext(httptest.NewRecorder())
	cOut.Set(contextKeyVolcAssetWhitelist, map[string]struct{}{"asset-u1-owned": {}})
	assert.Error(t, ValidateOutboundVolcAssets(cOut, []byte(deepPayload)))
	assert.Error(t, ValidateOutboundVolcAssetsReader(cOut, strings.NewReader(deepPayload)))

	// 2. Owned asset BEFORE deep nesting must STILL fail closed both inbound and outbound.
	prefixOwnedDeepPayload := `{"image":"asset://asset-u1-owned","a":` + deepNesting + `,"content":[{"type":"image_url","image_url":{"url":"asset://asset-u2-victim"}}]}`
	cPrefixDeep, recPrefixDeep := newAffinityRequestContext(http.MethodPost, "/v1/videos", "application/json", prefixOwnedDeepPayload, 1)
	ResolveVolcAssetAffinity()(cPrefixDeep)
	assert.True(t, cPrefixDeep.IsAborted())
	assert.Equal(t, http.StatusBadRequest, recPrefixDeep.Code)
	assert.Error(t, ValidateOutboundVolcAssetsReader(cOut, strings.NewReader(prefixOwnedDeepPayload)))

	// 3. Trailing-space padding > 4KB on asset:// must never be silently skipped.
	paddedTrailing := `{"model":"doubao-seedance-2.0","content":[{"type":"image_url","image_url":{"url":"asset://asset-u2-victim` + strings.Repeat(" ", volcAssetMaxStringCaptureBytes+16) + `"}}]}`
	cPadTrail, recPadTrail := newAffinityRequestContext(http.MethodPost, "/v1/videos", "application/json", paddedTrailing, 1)
	ResolveVolcAssetAffinity()(cPadTrail)
	assert.True(t, cPadTrail.IsAborted())
	assert.Equal(t, http.StatusBadRequest, recPadTrail.Code)
	assert.Error(t, ValidateOutboundVolcAssetsReader(cOut, strings.NewReader(paddedTrailing)))

	// 4. Space padding after asset:// prefix exceeding 4KB must also be rejected.
	paddedMiddle := `{"model":"doubao-seedance-2.0","content":[{"type":"image_url","image_url":{"url":"asset://` + strings.Repeat(" ", volcAssetMaxStringCaptureBytes+16) + `asset-u2-victim"}}]}`
	cPadMid, recPadMid := newAffinityRequestContext(http.MethodPost, "/v1/videos", "application/json", paddedMiddle, 1)
	ResolveVolcAssetAffinity()(cPadMid)
	assert.True(t, cPadMid.IsAborted())
	assert.Equal(t, http.StatusBadRequest, recPadMid.Code)
	assert.Error(t, ValidateOutboundVolcAssetsReader(cOut, strings.NewReader(paddedMiddle)))

	// 5. Oversized (>256KB) stringified metadata must fail closed with 400 inbound and error outbound.
	oversizedMeta := `{"model":"doubao-seedance-2.0","metadata":"{\"pad\":\"` + strings.Repeat("x", volcAssetMaxMetadataStringBytes+1024) + `\",\"image\":\"asset://asset-u2-victim\"}"}`
	cMeta, recMeta := newAffinityRequestContext(http.MethodPost, "/v1/videos", "application/json", oversizedMeta, 1)
	ResolveVolcAssetAffinity()(cMeta)
	assert.True(t, cMeta.IsAborted())
	assert.Equal(t, http.StatusBadRequest, recMeta.Code)
	assert.Error(t, ValidateOutboundVolcAssetsReader(cOut, strings.NewReader(oversizedMeta)))

	// 6. Malformed JSON fails closed on outbound; non-JSON multipart body passes; large Base64 data URI passes.
	assert.Error(t, ValidateOutboundVolcAssetsReader(cOut, strings.NewReader(`{"image":`)))
	assert.NoError(t, ValidateOutboundVolcAssetsReader(cOut, strings.NewReader("--boundary123\r\nContent-Disposition: form-data; name=\"prompt\"\r\n\r\nhello\r\n--boundary123--")))
	largeBase64 := `{"content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,` + strings.Repeat("A", 64<<10) + `"}},{"type":"image_url","image_url":{"url":"asset://asset-u1-owned"}}]}`
	assert.NoError(t, ValidateOutboundVolcAssetsReader(cOut, strings.NewReader(largeBase64)))
}

func TestResolveVolcAssetAffinityCapsDistinctIDsAndChunksLookup(t *testing.T) {
	db := setupVolcAssetAffinityTestDB(t)
	seedAffinityChannel(t, db, 10, common.ChannelStatusEnabled, false, "default", "doubao-seedance-2.0")
	_, err := model.CreateVolcAssetBinding(&model.VolcAssetBinding{
		ResourceType: model.VolcAssetResourceTypeAsset,
		ResourceId:   "asset-repeated-1",
		ChannelId:    10,
		UserId:       1,
		Status:       "Active",
	})
	require.NoError(t, err)

	// 1. Exceeding maxVolcAssetIDsPerRequest (128) distinct asset:// IDs returns HTTP 400.
	items := make([]string, 0, maxVolcAssetIDsPerRequest+1)
	for i := range maxVolcAssetIDsPerRequest + 1 {
		items = append(items, fmt.Sprintf(`"asset://asset-many-%d"`, i))
	}
	tooManyBody := `{"model":"doubao-seedance-2.0","images":[` + strings.Join(items, ",") + `]}`
	cTooMany, recTooMany := newAffinityRequestContext(http.MethodPost, "/v1/videos", "application/json", tooManyBody, 1)
	ResolveVolcAssetAffinity()(cTooMany)
	assert.True(t, cTooMany.IsAborted())
	assert.Equal(t, http.StatusBadRequest, recTooMany.Code)
	assert.Contains(t, recTooMany.Body.String(), "invalid_volc_asset_request")

	// 2. Duplicate references to the same owned asset count as 1 distinct ID and pass.
	dupItems := make([]string, 0, maxVolcAssetIDsPerRequest+20)
	for range maxVolcAssetIDsPerRequest + 20 {
		dupItems = append(dupItems, `"asset://asset-repeated-1"`)
	}
	dupBody := `{"model":"doubao-seedance-2.0","images":[` + strings.Join(dupItems, ",") + `]}`
	cDup, recDup := newAffinityRequestContext(http.MethodPost, "/v1/videos", "application/json", dupBody, 1)
	ResolveVolcAssetAffinity()(cDup)
	assert.False(t, cDup.IsAborted(), recDup.Body.String())

	// 3. Chunked DB lookup handles >200 resource IDs cleanly across batch boundaries.
	ids := make([]string, 0, 250)
	for i := range 250 {
		id := fmt.Sprintf("asset-chunk-%d", i)
		ids = append(ids, id)
		if i == 0 || i == 205 || i == 249 {
			_, bindErr := model.CreateVolcAssetBinding(&model.VolcAssetBinding{
				ResourceType: model.VolcAssetResourceTypeAsset,
				ResourceId:   id,
				ChannelId:    10,
				UserId:       1,
				Status:       "Active",
			})
			require.NoError(t, bindErr)
		}
	}
	rows, queryErr := model.GetVolcAssetBindingsByResourceIds(model.VolcAssetResourceTypeAsset, ids)
	require.NoError(t, queryErr)
	assert.Len(t, rows, 3)
}

func TestVolcAssetMultipartFieldsAndOutboundMultipartGuard(t *testing.T) {
	db := setupVolcAssetAffinityTestDB(t)
	seedAffinityChannel(t, db, 10, common.ChannelStatusEnabled, false, "default", "doubao-seedance-2.0")
	for _, b := range []*model.VolcAssetBinding{
		{ResourceType: model.VolcAssetResourceTypeAsset, ResourceId: "asset-u1-ok", ChannelId: 10, UserId: 1, Status: "Active"},
		{ResourceType: model.VolcAssetResourceTypeAsset, ResourceId: "asset-u2-secret", ChannelId: 10, UserId: 2, Status: "Active"},
	} {
		_, err := model.CreateVolcAssetBinding(b)
		require.NoError(t, err)
	}

	// 1. Inbound multipart scans image[], mask, mask[], video, audio, reference_videos[], reference_audios[], image_urls, image_urls[], and extra_body fields.
	fieldCases := []struct {
		field string
		value string
	}{
		{"image[]", "asset://asset-u2-secret"},
		{"mask", "asset://asset-u2-secret"},
		{"mask[]", "asset://asset-u2-secret"},
		{"video", "asset://asset-u2-secret"},
		{"audio", "asset://asset-u2-secret"},
		{"reference_videos[]", "asset://asset-u2-secret"},
		{"reference_audios[]", "asset://asset-u2-secret"},
		{"image_urls", "asset://asset-u2-secret"},
		{"image_urls[]", "asset://asset-u2-secret"},
		{"extra_body", `{"image":"asset://asset-u2-secret"}`},
	}
	for _, tc := range fieldCases {
		t.Run("inbound_"+tc.field, func(t *testing.T) {
			var buf bytes.Buffer
			w := multipart.NewWriter(&buf)
			require.NoError(t, w.WriteField(tc.field, tc.value))
			require.NoError(t, w.Close())

			c, rec := newAffinityRequestContext(http.MethodPost, "/v1/images/edits", w.FormDataContentType(), buf.String(), 1)
			ResolveVolcAssetAffinity()(c)
			assert.True(t, c.IsAborted())
			assert.Equal(t, http.StatusForbidden, rec.Code)
			assert.Contains(t, rec.Body.String(), "asset_access_denied")
		})
	}

	// 2. Outbound multipart guard blocks unverified asset:// and permits verified/prompt/binary parts.
	cOut, _ := gin.CreateTestContext(httptest.NewRecorder())
	cOut.Set(contextKeyVolcAssetWhitelist, map[string]struct{}{"asset-u1-ok": {}})

	var verifiedMP bytes.Buffer
	vw := multipart.NewWriter(&verifiedMP)
	filePart, err := vw.CreateFormFile("file", "img.png")
	require.NoError(t, err)
	_, err = filePart.Write([]byte("raw-bytes-asset://asset-u2-secret"))
	require.NoError(t, err)
	require.NoError(t, vw.WriteField("prompt", "describe asset://asset-u2-secret literally"))
	require.NoError(t, vw.WriteField("image[]", "asset://asset-u1-ok"))
	require.NoError(t, vw.WriteField("extra_body", `{"mask":"asset://asset-u1-ok"}`))
	require.NoError(t, vw.Close())
	assert.NoError(t, ValidateOutboundVolcAssetsReader(cOut, bytes.NewReader(verifiedMP.Bytes())))

	var unverifiedMP bytes.Buffer
	uw := multipart.NewWriter(&unverifiedMP)
	require.NoError(t, uw.WriteField("image[]", "asset://asset-u2-secret"))
	require.NoError(t, uw.Close())
	assert.Error(t, ValidateOutboundVolcAssetsReader(cOut, bytes.NewReader(unverifiedMP.Bytes())))

	var unverifiedCustomMP bytes.Buffer
	cw := multipart.NewWriter(&unverifiedCustomMP)
	require.NoError(t, cw.WriteField("extra_body", `{"nested_ref":"asset://asset-u2-secret"}`))
	require.NoError(t, cw.Close())
	assert.Error(t, ValidateOutboundVolcAssetsReader(cOut, bytes.NewReader(unverifiedCustomMP.Bytes())))
}

func TestOutboundVolcAssetMultipartBoundaryBypassAndNonJSONFallback(t *testing.T) {
	gin.SetMode(gin.TestMode)
	newOutCtx := func(contentType string) *gin.Context {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/videos", nil)
		if contentType != "" {
			c.Request.Header.Set("Content-Type", contentType)
		}
		c.Set(contextKeyVolcAssetWhitelist, map[string]struct{}{"asset-u1-ok": {}})
		return c
	}

	// 1. P0-1: RFC-2046 boundary ending in "--" must NOT be stripped into a closing boundary.
	suffixBoundary := "abc--"
	var suffixedUnverified bytes.Buffer
	sw := multipart.NewWriter(&suffixedUnverified)
	require.NoError(t, sw.SetBoundary(suffixBoundary))
	require.NoError(t, sw.WriteField("image", "asset://asset-u2-secret"))
	require.NoError(t, sw.Close())

	// With matching Content-Type header boundary.
	assert.Error(t, ValidateOutboundVolcAssetsReader(
		newOutCtx(sw.FormDataContentType()),
		bytes.NewReader(suffixedUnverified.Bytes()),
	))
	// Without matching Content-Type header (adaptor-rewritten boundary ending in "--").
	assert.Error(t, ValidateOutboundVolcAssetsReader(
		newOutCtx("multipart/form-data; boundary=original-boundary"),
		bytes.NewReader(suffixedUnverified.Bytes()),
	))
	assert.Error(t, ValidateOutboundVolcAssetsReader(
		newOutCtx(""),
		bytes.NewReader(suffixedUnverified.Bytes()),
	))

	// Whitelisted asset under "--"-suffixed boundary passes cleanly.
	var suffixedVerified bytes.Buffer
	swOK := multipart.NewWriter(&suffixedVerified)
	require.NoError(t, swOK.SetBoundary(suffixBoundary))
	require.NoError(t, swOK.WriteField("image", "asset://asset-u1-ok"))
	require.NoError(t, swOK.Close())
	assert.NoError(t, ValidateOutboundVolcAssetsReader(
		newOutCtx(swOK.FormDataContentType()),
		bytes.NewReader(suffixedVerified.Bytes()),
	))

	// Genuine empty multipart closing line "--b--\r\n" passes cleanly.
	assert.NoError(t, ValidateOutboundVolcAssetsReader(
		newOutCtx("multipart/form-data; boundary=b"),
		strings.NewReader("--b--\r\n"),
	))
	assert.NoError(t, ValidateOutboundVolcAssetsReader(
		newOutCtx(""),
		strings.NewReader("--b--\r\n"),
	))

	// 2. P1-5: Format-converted bodies (multipart -> x-www-form-urlencoded or plain text) are not misclassified as malformed multipart.
	assert.NoError(t, ValidateOutboundVolcAssetsReader(
		newOutCtx("multipart/form-data; boundary=orig"),
		strings.NewReader("prompt=hello+world&size=1024x1024"),
	))
	assert.NoError(t, ValidateOutboundVolcAssetsReader(
		newOutCtx("multipart/form-data; boundary=orig"),
		strings.NewReader("--not-a-multipart\njust plain text without mime headers"),
	))

	// 3. P1-5: Non-JSON text fields starting with "[" or "{" allow clean text and block unverified literal/escaped asset://.
	var cleanTextMP bytes.Buffer
	cleanW := multipart.NewWriter(&cleanTextMP)
	require.NoError(t, cleanW.WriteField("style", "[scene 1] walk in the rain"))
	require.NoError(t, cleanW.WriteField("caption", "{hero} smiles"))
	require.NoError(t, cleanW.WriteField("note", "[scene 2] asset://asset-u1-ok"))
	require.NoError(t, cleanW.Close())
	assert.NoError(t, ValidateOutboundVolcAssetsReader(newOutCtx(cleanW.FormDataContentType()), bytes.NewReader(cleanTextMP.Bytes())))

	for _, tc := range []struct {
		name string
		val  string
	}{
		{"multipart literal asset", "[scene 1] asset://asset-u2-secret"},
		{"multipart unicode escaped asset", `[scene 1] \u0061sset:\/\/asset-u2-secret`},
		{"multipart truncated json asset", `{"image":"asset://asset-u2-secret"`},
		{"multipart deep nesting hard limit", strings.Repeat("[", volcAssetMaxJSONScanDepth+5)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			w := multipart.NewWriter(&buf)
			require.NoError(t, w.WriteField("style", tc.val))
			require.NoError(t, w.Close())
			assert.Error(t, ValidateOutboundVolcAssetsReader(newOutCtx(w.FormDataContentType()), bytes.NewReader(buf.Bytes())))
		})
	}

	// JSON metadata / extra_body non-JSON strings starting with "[" or "{".
	assert.NoError(t, ValidateOutboundVolcAssets(newOutCtx("application/json"), []byte(`{"metadata":"[scene 1] walk","extra_body":"{hero} smiles"}`)))
	assert.Error(t, ValidateOutboundVolcAssets(newOutCtx("application/json"), []byte(`{"metadata":"[scene 1] asset://asset-u2-secret"}`)))
	assert.Error(t, ValidateOutboundVolcAssets(newOutCtx("application/json"), []byte(`{"extra_body":"{broken \\u0061sset:\\/\\/asset-u2-secret"}`)))
	assert.Error(t, ValidateOutboundVolcAssets(newOutCtx("application/json"), []byte(`{"metadata":"`+strings.Repeat("[", volcAssetMaxJSONScanDepth+5)+`"}`)))
}

func TestDistributeReleasesHalfOpenProbeOnNonSettlingHandlerAndSetupError(t *testing.T) {
	db := setupVolcAssetAffinityTestDB(t)
	seedAffinityChannel(t, db, 81, common.ChannelStatusEnabled, false, "default", "probe-model")
	seedAffinityChannel(t, db, 82, common.ChannelStatusEnabled, false, "default", "probe-model")

	routingSetting := operation_setting.GetSmartRoutingSetting()
	origSetting := *routingSetting
	routingSetting.CircuitBreakerEnabled = true
	routingSetting.FailureThreshold = 1
	routingSetting.BaseCooldownSeconds = 1
	routingSetting.MaxCooldownSeconds = 10
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	restoreClock := service.SetSmartRouterClockForTest(func() time.Time { return now })
	t.Cleanup(func() {
		restoreClock()
		*routingSetting = origSetting
		service.ResetSmartRouterForTest()
	})
	service.ResetSmartRouterForTest()

	// Trip channel 81 and advance past cooldown so next selection claims a half-open probe on 81.
	service.RecordRouteFailure(81, "probe-model", &types.NewAPIError{StatusCode: http.StatusServiceUnavailable})
	now = now.Add(2 * time.Second)

	// 1. Non-settling downstream handler (e.g. CountClaudeTokens / RelayTaskFetch) must release the probe via Distribute's defer.
	router := gin.New()
	router.POST("/v1/messages/count_tokens", func(c *gin.Context) {
		common.SetContextKey(c, constant.ContextKeyUsingGroup, "default")
		common.SetContextKey(c, constant.ContextKeyUserGroup, "default")
	}, Distribute(), func(c *gin.Context) {
		assert.Equal(t, 81, c.GetInt("channel_id"))
		c.JSON(http.StatusOK, gin.H{"input_tokens": 12})
	})

	rec1 := httptest.NewRecorder()
	req1 := httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(`{"model":"probe-model"}`))
	req1.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec1, req1)
	require.Equal(t, http.StatusOK, rec1.Code)

	// Because Distribute released the probe immediately, the very next selection can probe channel 81 again instead of routing to 82 for 60s.
	cCheck, _ := gin.CreateTestContext(httptest.NewRecorder())
	chNext, _, errNext := service.CacheGetRandomSatisfiedChannel(&service.RetryParam{
		Ctx: cCheck, TokenGroup: "default", ModelName: "probe-model",
	})
	require.NoError(t, errNext)
	require.NotNil(t, chNext)
	assert.Equal(t, 81, chNext.Id)
	assert.True(t, service.ReleasePendingHalfOpenProbeForContext(cCheck))

	// 2. SetupContextForSelectedChannel error (multi-key channel with all keys disabled) aborts cleanly and releases probe.
	priority := int64(200)
	weight := uint(100)
	badMulti := &model.Channel{
		Id:       83,
		Type:     constant.ChannelTypeOpenAI,
		Key:      "sk-k1\nsk-k2",
		Status:   common.ChannelStatusEnabled,
		Name:     "all-keys-disabled-multi",
		Models:   "probe-setup-err",
		Group:    "default",
		Priority: &priority,
		Weight:   &weight,
		ChannelInfo: model.ChannelInfo{
			IsMultiKey:   true,
			MultiKeySize: 2,
			MultiKeyStatusList: map[int]int{
				0: common.ChannelStatusAutoDisabled,
				1: common.ChannelStatusAutoDisabled,
			},
		},
	}
	require.NoError(t, db.Create(badMulti).Error)
	require.NoError(t, db.Create(&model.Ability{
		Group: "default", Model: "probe-setup-err", ChannelId: 83, Enabled: true, Priority: &priority, Weight: weight,
	}).Error)
	model.InitChannelCache()

	service.RecordRouteFailure(83, "probe-setup-err", &types.NewAPIError{StatusCode: http.StatusServiceUnavailable})
	now = now.Add(2 * time.Second)

	setupErrRouter := gin.New()
	reachedHandler := false
	setupErrRouter.POST("/v1/chat/completions", func(c *gin.Context) {
		common.SetContextKey(c, constant.ContextKeyUsingGroup, "default")
		common.SetContextKey(c, constant.ContextKeyUserGroup, "default")
	}, Distribute(), func(c *gin.Context) {
		reachedHandler = true
		c.Status(http.StatusOK)
	})

	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"probe-setup-err"}`))
	req2.Header.Set("Content-Type", "application/json")
	setupErrRouter.ServeHTTP(rec2, req2)
	assert.False(t, reachedHandler)
	assert.GreaterOrEqual(t, rec2.Code, 400)

	// Probe on channel 83 was released immediately so a follow-up selection claims half_open_probe again.
	cCheck2, _ := gin.CreateTestContext(httptest.NewRecorder())
	ch83, _, err83 := service.CacheGetRandomSatisfiedChannel(&service.RetryParam{
		Ctx: cCheck2, TokenGroup: "default", ModelName: "probe-setup-err",
	})
	require.NoError(t, err83)
	require.NotNil(t, ch83)
	assert.Equal(t, 83, ch83.Id)
	assert.Equal(t, "half_open_probe", cCheck2.GetString("smart_route_decision"))
	assert.True(t, service.ReleasePendingHalfOpenProbeForContext(cCheck2))
}

func TestVolcAssetMultipartPreambleHeaderlessLWSPAndOversizedFieldGuard(t *testing.T) {
	db := setupVolcAssetAffinityTestDB(t)
	seedAffinityChannel(t, db, 10, common.ChannelStatusEnabled, false, "default", "doubao-seedance-2.0")
	for _, b := range []*model.VolcAssetBinding{
		{ResourceType: model.VolcAssetResourceTypeAsset, ResourceId: "asset-u1-ok", ChannelId: 10, UserId: 1, Status: "Active"},
		{ResourceType: model.VolcAssetResourceTypeAsset, ResourceId: "asset-u2-secret", ChannelId: 10, UserId: 2, Status: "Active"},
	} {
		_, err := model.CreateVolcAssetBinding(b)
		require.NoError(t, err)
	}

	newOutCtx := func(contentType string) *gin.Context {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/videos", nil)
		if contentType != "" {
			c.Request.Header.Set("Content-Type", contentType)
		}
		c.Set(contextKeyVolcAssetWhitelist, map[string]struct{}{"asset-u1-ok": {}})
		return c
	}

	// 1. RFC-2046 preamble before --<boundary> must still parse multipart and block unverified assets.
	preambleUnverified := "This is an RFC-2046 MIME preamble.\r\n--B1\r\nContent-Disposition: form-data; name=\"image\"\r\n\r\nasset://asset-u2-secret\r\n--B1--\r\n"
	assert.Error(t, ValidateOutboundVolcAssetsReader(newOutCtx("multipart/form-data; boundary=B1"), strings.NewReader(preambleUnverified)))

	preambleVerified := "This is an RFC-2046 MIME preamble.\r\n--B1\r\nContent-Disposition: form-data; name=\"prompt\"\r\n\r\nmention asset://asset-u2-secret\r\n--B1\r\nContent-Disposition: form-data; name=\"image\"\r\n\r\nasset://asset-u1-ok\r\n--B1--\r\n"
	assert.NoError(t, ValidateOutboundVolcAssetsReader(newOutCtx("multipart/form-data; boundary=B1"), strings.NewReader(preambleVerified)))

	// Preamble with adaptor-rewritten boundary falls back to text scan and still blocks unverified asset://.
	assert.Error(t, ValidateOutboundVolcAssetsReader(newOutCtx("multipart/form-data; boundary=orig"), strings.NewReader(preambleUnverified)))
	assert.Error(t, ValidateOutboundVolcAssetsReader(newOutCtx(""), strings.NewReader(preambleUnverified)))

	// 2. Headerless first part (--B\r\n\r\nasset://...) is detected with or without Content-Type boundary.
	headerlessUnverified := "--B2\r\n\r\nasset://asset-u2-secret\r\n--B2--\r\n"
	assert.Error(t, ValidateOutboundVolcAssetsReader(newOutCtx("multipart/form-data; boundary=B2"), strings.NewReader(headerlessUnverified)))
	assert.Error(t, ValidateOutboundVolcAssetsReader(newOutCtx(""), strings.NewReader(headerlessUnverified)))

	headerlessVerified := "--B2\r\n\r\nasset://asset-u1-ok\r\n--B2--\r\n"
	assert.NoError(t, ValidateOutboundVolcAssetsReader(newOutCtx(""), strings.NewReader(headerlessVerified)))

	// 3. >256B and >8192B linear whitespace (' ' / '\t') before CRLF on boundary lines.
	longLWSP := strings.Repeat(" \t", 5000)
	lwspUnverified := "--B3" + longLWSP + "\r\nContent-Disposition: form-data; name=\"prompt\"\r\n\r\nhello\r\n--B3" + longLWSP + "\r\nContent-Disposition: form-data; name=\"image\"\r\n\r\nasset://asset-u2-secret\r\n--B3--" + longLWSP + "\r\n"
	assert.Error(t, ValidateOutboundVolcAssetsReader(newOutCtx("multipart/form-data; boundary=B3"), strings.NewReader(lwspUnverified)))
	assert.Error(t, ValidateOutboundVolcAssetsReader(newOutCtx(""), strings.NewReader(lwspUnverified)))

	lwspVerified := "--B3" + longLWSP + "\r\nContent-Disposition: form-data; name=\"prompt\"\r\n\r\nmention asset://asset-u2-secret\r\n--B3" + longLWSP + "\r\nContent-Disposition: form-data; name=\"image\"\r\n\r\nasset://asset-u1-ok\r\n--B3--" + longLWSP + "\r\n"
	assert.NoError(t, ValidateOutboundVolcAssetsReader(newOutCtx("multipart/form-data; boundary=B3"), strings.NewReader(lwspVerified)))

	// 4. Non-JSON outbound body containing asset:// never returns nil silently.
	assert.Error(t, ValidateOutboundVolcAssetsReader(newOutCtx("application/x-www-form-urlencoded"), strings.NewReader("prompt=hi&image=asset://asset-u2-secret")))
	assert.NoError(t, ValidateOutboundVolcAssetsReader(newOutCtx("application/x-www-form-urlencoded"), strings.NewReader("prompt=hi&image=asset://asset-u1-ok")))

	// 5. >1 MiB multipart fields with 4096+ leading spaces + asset:// + >1 MiB padding are blocked on BOTH ingress and outbound.
	leadSpaces := strings.Repeat(" ", volcAssetMaxStringCaptureBytes+1024)
	tailPad := strings.Repeat(" ", volcAssetMaxMultipartFieldBytes+1024)

	for _, tc := range []struct {
		name       string
		fieldValue string
		wantAllow  bool
	}{
		{
			name:       "leading spaces + asset://victim + >1MiB padding",
			fieldValue: leadSpaces + "asset://asset-u2-secret" + tailPad,
			wantAllow:  false,
		},
		{
			name:       "non-URI prefix + spaces + asset://victim + >1MiB padding",
			fieldValue: "prefix " + leadSpaces + "asset://asset-u2-secret" + tailPad,
			wantAllow:  false,
		},
		{
			name:       ">1MiB padding before asset://victim",
			fieldValue: strings.Repeat("x", volcAssetMaxMultipartFieldBytes+2048) + " asset://asset-u2-secret",
			wantAllow:  false,
		},
		{
			name:       ">1MiB clean base64 data URI",
			fieldValue: "data:image/png;base64," + strings.Repeat("QUJD", (volcAssetMaxMultipartFieldBytes/4)+1024),
			wantAllow:  true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			w := multipart.NewWriter(&buf)
			require.NoError(t, w.WriteField("image", tc.fieldValue))
			require.NoError(t, w.Close())

			cIn, recIn := newAffinityRequestContext(http.MethodPost, "/v1/images/edits", w.FormDataContentType(), buf.String(), 1)
			ResolveVolcAssetAffinity()(cIn)
			outErr := ValidateOutboundVolcAssetsReader(newOutCtx(w.FormDataContentType()), bytes.NewReader(buf.Bytes()))
			if tc.wantAllow {
				assert.False(t, cIn.IsAborted(), recIn.Body.String())
				assert.NoError(t, outErr)
			} else {
				assert.True(t, cIn.IsAborted())
				assert.GreaterOrEqual(t, recIn.Code, http.StatusBadRequest)
				assert.Error(t, outErr)
			}
		})
	}
}

func TestVolcAssetIngressNonJSONBraceTextFallbackAndUTF16Surrogates(t *testing.T) {
	db := setupVolcAssetAffinityTestDB(t)
	seedAffinityChannel(t, db, 10, common.ChannelStatusEnabled, false, "default", "doubao-seedance-2.0")
	for _, b := range []*model.VolcAssetBinding{
		{ResourceType: model.VolcAssetResourceTypeAsset, ResourceId: "asset-u1-ok", ChannelId: 10, UserId: 1, Status: "Active"},
		{ResourceType: model.VolcAssetResourceTypeAsset, ResourceId: "asset-u2-secret", ChannelId: 10, UserId: 2, Status: "Active"},
	} {
		_, err := model.CreateVolcAssetBinding(b)
		require.NoError(t, err)
	}

	// 1. Ingress JSON with non-JSON "{hero}" / "[scene 1]" in metadata/extra_body alongside valid asset://owned (before AND after).
	for _, body := range []string{
		`{"model":"doubao-seedance-2.0","metadata":"{hero}","image":"asset://asset-u1-ok"}`,
		`{"model":"doubao-seedance-2.0","image":"asset://asset-u1-ok","metadata":"{hero}","extra_body":"[scene 1]"}`,
	} {
		c, rec := newAffinityRequestContext(http.MethodPost, "/v1/videos", "application/json", body, 1)
		ResolveVolcAssetAffinity()(c)
		require.False(t, c.IsAborted(), rec.Body.String())
		pin, found, _ := service.GetChannelConstraints(c).ResolvedPin()
		require.True(t, found)
		assert.Equal(t, 10, pin.ChannelId)
		assert.NoError(t, ValidateOutboundVolcAssets(c, []byte(body)))
	}

	// Non-JSON "{hero} asset://asset-u2-secret" in ingress metadata still blocks unowned asset with 403.
	cBadMeta, recBadMeta := newAffinityRequestContext(
		http.MethodPost,
		"/v1/videos",
		"application/json",
		`{"model":"doubao-seedance-2.0","metadata":"{hero} asset://asset-u2-secret","image":"asset://asset-u1-ok"}`,
		1,
	)
	ResolveVolcAssetAffinity()(cBadMeta)
	assert.True(t, cBadMeta.IsAborted())
	assert.Equal(t, http.StatusForbidden, recBadMeta.Code)

	// 2. Ingress multipart with non-JSON "{hero}" / "[scene 1]" in metadata, content, input, extra_body alongside valid asset://owned.
	var mpOK bytes.Buffer
	wOK := multipart.NewWriter(&mpOK)
	require.NoError(t, wOK.WriteField("metadata", "{hero}"))
	require.NoError(t, wOK.WriteField("content", "[scene 1]"))
	require.NoError(t, wOK.WriteField("input", "{hero} walks"))
	require.NoError(t, wOK.WriteField("extra_body", "{custom tag}"))
	require.NoError(t, wOK.WriteField("image", "asset://asset-u1-ok"))
	require.NoError(t, wOK.Close())

	cMPOK, recMPOK := newAffinityRequestContext(http.MethodPost, "/v1/videos", wOK.FormDataContentType(), mpOK.String(), 1)
	ResolveVolcAssetAffinity()(cMPOK)
	require.False(t, cMPOK.IsAborted(), recMPOK.Body.String())
	pinMP, foundMP, _ := service.GetChannelConstraints(cMPOK).ResolvedPin()
	require.True(t, foundMP)
	assert.Equal(t, 10, pinMP.ChannelId)

	// 3. Unpaired UTF-16 high surrogate \uD800 followed by \u0061 ('a') must NOT consume \u0061.
	assert.Equal(t, "\uFFFDasset://asset-u2-secret", unescapeJSONTextOnce(`\uD800\u0061sset://asset-u2-secret`))
	assert.Equal(t, "😀asset://asset-u1-ok", unescapeJSONTextOnce(`\uD83D\uDE00asset://asset-u1-ok`))

	surrogateEscapePayload := `{"model":"doubao-seedance-2.0","metadata":"{tag \\uD800\\u0061sset://asset-u2-secret}"}`
	cSurr, recSurr := newAffinityRequestContext(http.MethodPost, "/v1/videos", "application/json", surrogateEscapePayload, 1)
	ResolveVolcAssetAffinity()(cSurr)
	assert.True(t, cSurr.IsAborted())
	assert.Equal(t, http.StatusForbidden, recSurr.Code)

	cOut, _ := gin.CreateTestContext(httptest.NewRecorder())
	cOut.Set(contextKeyVolcAssetWhitelist, map[string]struct{}{"asset-u1-ok": {}})
	assert.Error(t, ValidateOutboundVolcAssets(cOut, []byte(surrogateEscapePayload)))
}

func TestVolcAssetPureTextExemptionNonTaskRoutesAndOversizedMultipartJSON(t *testing.T) {
	db := setupVolcAssetAffinityTestDB(t)
	seedAffinityChannel(t, db, 10, common.ChannelStatusEnabled, false, "default", "doubao-seed-1.6")
	for _, b := range []*model.VolcAssetBinding{
		{ResourceType: model.VolcAssetResourceTypeAsset, ResourceId: "asset-u1-ok", ChannelId: 10, UserId: 1, Status: "Active"},
		{ResourceType: model.VolcAssetResourceTypeAsset, ResourceId: "asset-u2-secret", ChannelId: 10, UserId: 2, Status: "Active"},
	} {
		_, err := model.CreateVolcAssetBinding(b)
		require.NoError(t, err)
	}

	// 1. P1-1: Pure-text keys starting with "asset://" must NOT trigger outbound 403.
	pureTextPayloads := []string{
		`{"model":"doubao-seed-1.6","messages":[{"role":"user","content":"asset://not-a-media-ref"}]}`,
		`{"model":"doubao-seed-1.6","input":"asset://plain-string","instructions":"asset://sys-instr","system":"asset://sys"}`,
		`{"model":"doubao-seed-1.6","input":["asset://str-1","asset://str-2"]}`,
		`{"model":"doubao-seed-1.6","query":"asset://search-q","documents":["asset://doc-1","asset://doc-2"]}`,
		`{"model":"doubao-seed-1.6","prompt":"asset://p","negative_prompt":"asset://np","text":"asset://t"}`,
	}
	for _, payload := range pureTextPayloads {
		cOut, _ := gin.CreateTestContext(httptest.NewRecorder())
		cOut.Set(contextKeyVolcAssetWhitelist, map[string]struct{}{})
		assert.NoError(t, ValidateOutboundVolcAssets(cOut, []byte(payload)), payload)
	}

	// Still reject unverified asset:// inside input object media fields.
	cOutBad, _ := gin.CreateTestContext(httptest.NewRecorder())
	cOutBad.Set(contextKeyVolcAssetWhitelist, map[string]struct{}{})
	assert.Error(t, ValidateOutboundVolcAssets(cOutBad, []byte(`{"input":[{"role":"user","content":[{"type":"input_image","image_url":"asset://asset-u2-secret"}]}]}`)))

	// 2. P1-1: Ingress scans "messages" (OpenAI & Claude) and "contents" (Gemini) media parts.
	for _, tc := range []struct {
		name string
		body string
	}{
		{
			name: "openai chat messages image_url",
			body: `{"model":"doubao-seed-1.6","messages":[{"role":"user","content":[{"type":"text","text":"asset://ignored"},{"type":"image_url","image_url":{"url":"asset://asset-u1-ok"}}]}]}`,
		},
		{
			name: "claude messages source url",
			body: `{"model":"doubao-seed-1.6","messages":[{"role":"user","content":[{"type":"image","source":{"type":"url","url":"asset://asset-u1-ok"}}]}]}`,
		},
		{
			name: "gemini contents file_data file_uri",
			body: `{"contents":[{"role":"user","parts":[{"text":"asset://ignored"},{"file_data":{"file_uri":"asset://asset-u1-ok"}}]}]}`,
		},
		{
			name: "gemini contents fileData fileUri",
			body: `{"contents":[{"role":"user","parts":[{"fileData":{"fileUri":"asset://asset-u1-ok"}}]}]}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, rec := newAffinityRequestContext(http.MethodPost, "/v1/chat/completions", "application/json", tc.body, 1)
			ResolveVolcAssetAffinity()(c)
			require.False(t, c.IsAborted(), rec.Body.String())
			pin, found, _ := service.GetChannelConstraints(c).ResolvedPin()
			require.True(t, found)
			assert.Equal(t, 10, pin.ChannelId)
			assert.NoError(t, ValidateOutboundVolcAssets(c, []byte(tc.body)))
		})
	}

	// 3. P1-2: >1 MiB non-asset:// multipart JSON fields stream through jsonStreamScanner instead of 400.
	bigB64 := "data:image/png;base64," + strings.Repeat("QUJD", (volcAssetMaxMultipartFieldBytes/4)+1024)
	for _, tc := range []struct {
		name      string
		fieldName string
		value     string
		wantAllow bool
	}{
		{
			name:      "extra_body >1MiB object with base64",
			fieldName: "extra_body",
			value:     `{"image":"` + bigB64 + `"}`,
			wantAllow: true,
		},
		{
			name:      "reference_images >1MiB array with base64",
			fieldName: "reference_images",
			value:     `["` + bigB64 + `"]`,
			wantAllow: true,
		},
		{
			name:      "input_reference >1MiB object with base64",
			fieldName: "input_reference",
			value:     `{"url":"` + bigB64 + `"}`,
			wantAllow: true,
		},
		{
			name:      "reference_images >1MiB array with unowned asset:// still blocked",
			fieldName: "reference_images",
			value:     `["` + bigB64 + `","asset://asset-u2-secret"]`,
			wantAllow: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			w := multipart.NewWriter(&buf)
			require.NoError(t, w.WriteField(tc.fieldName, tc.value))
			require.NoError(t, w.Close())

			cIn, recIn := newAffinityRequestContext(http.MethodPost, "/v1/videos", w.FormDataContentType(), buf.String(), 1)
			ResolveVolcAssetAffinity()(cIn)

			cOut, _ := gin.CreateTestContext(httptest.NewRecorder())
			cOut.Request = httptest.NewRequest(http.MethodPost, "/v1/videos", nil)
			cOut.Request.Header.Set("Content-Type", w.FormDataContentType())
			cOut.Set(contextKeyVolcAssetWhitelist, map[string]struct{}{"asset-u1-ok": {}})
			outErr := ValidateOutboundVolcAssetsReader(cOut, bytes.NewReader(buf.Bytes()))

			if tc.wantAllow {
				assert.False(t, cIn.IsAborted(), recIn.Body.String())
				assert.NoError(t, outErr)
			} else {
				assert.True(t, cIn.IsAborted())
				assert.Error(t, outErr)
			}
		})
	}
}
