package service

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	taskdto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

var volcAssetTestDBSeq atomic.Int64

func setupVolcAssetTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	require.NoError(t, i18n.Init())

	originalDB := model.DB
	originalDBType := common.MainDatabaseType()
	originalMemoryCacheEnabled := common.MemoryCacheEnabled
	originalAutoGroups := setting.AutoGroups2JsonString()
	originalUsableGroups := setting.UserUsableGroups2JSONString()
	originalGroupRatios := ratio_setting.GroupRatio2JSONString()
	originalMaxTokenAutoGroups := setting.GetMaxTokenAutoGroups()
	originalTestClient := volcAssetTestHTTPClient
	originalSkipSSRF := volcAssetSkipBaseURLSSRFForTest

	dialect := common.DatabaseType(strings.TrimSpace(os.Getenv("TEST_TASK_DB_DIALECT")))
	var driver gorm.Dialector
	gormCfg := &gorm.Config{}
	dropTablesOnCleanup := false
	switch dialect {
	case "", common.DatabaseTypeSQLite:
		dialect = common.DatabaseTypeSQLite
		dsn := fmt.Sprintf("file:%s_%d?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"), volcAssetTestDBSeq.Add(1))
		driver = sqlite.Open(dsn)
	case common.DatabaseTypeMySQL:
		dsn := strings.TrimSpace(os.Getenv("TEST_MYSQL_DSN"))
		require.NotEmpty(t, dsn, "TEST_MYSQL_DSN is required when TEST_TASK_DB_DIALECT=mysql")
		driver = mysql.Open(dsn)
		gormCfg.NamingStrategy = schema.NamingStrategy{TablePrefix: fmt.Sprintf("va_%d_", volcAssetTestDBSeq.Add(1))}
		dropTablesOnCleanup = true
	case common.DatabaseTypePostgreSQL:
		dsn := strings.TrimSpace(os.Getenv("TEST_POSTGRES_DSN"))
		require.NotEmpty(t, dsn, "TEST_POSTGRES_DSN is required when TEST_TASK_DB_DIALECT=postgres")
		driver = postgres.New(postgres.Config{DSN: dsn, PreferSimpleProtocol: true})
		gormCfg.NamingStrategy = schema.NamingStrategy{TablePrefix: fmt.Sprintf("va_%d_", volcAssetTestDBSeq.Add(1))}
		dropTablesOnCleanup = true
	default:
		t.Fatalf("unsupported TEST_TASK_DB_DIALECT %q", dialect)
	}

	db, err := gorm.Open(driver, gormCfg)
	require.NoError(t, err)
	common.SetMainDatabaseType(dialect)
	require.NoError(t, db.AutoMigrate(
		&model.User{},
		&model.Channel{},
		&model.Ability{},
		&model.VolcAssetCredential{},
		&model.VolcAssetBinding{},
		&model.SystemTask{},
	))
	// Run AutoMigrate a second time to verify migration idempotency.
	require.NoError(t, db.AutoMigrate(
		&model.User{},
		&model.Channel{},
		&model.Ability{},
		&model.VolcAssetCredential{},
		&model.VolcAssetBinding{},
		&model.SystemTask{},
	))

	model.DB = db
	common.MemoryCacheEnabled = true

	require.NoError(t, setting.UpdateAutoGroupsByJsonString(`["vip","default"]`))
	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"Default","vip":"VIP"}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1,"vip":2}`))
	require.NoError(t, setting.UpdateMaxTokenAutoGroups("2"))

	t.Cleanup(func() {
		if dropTablesOnCleanup {
			_ = db.Migrator().DropTable(
				&model.VolcAssetBinding{},
				&model.SystemTask{},
				&model.VolcAssetCredential{},
				&model.Ability{},
				&model.Channel{},
				&model.User{},
			)
		}
		model.DB = originalDB
		common.SetMainDatabaseType(originalDBType)
		common.MemoryCacheEnabled = originalMemoryCacheEnabled
		volcAssetTestHTTPClient = originalTestClient
		volcAssetSkipBaseURLSSRFForTest = originalSkipSSRF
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

func seedVolcAssetChannel(t *testing.T, db *gorm.DB, id int, group, modelName string, priority int64, cred *model.VolcAssetCredential) *model.Channel {
	t.Helper()
	weight := uint(100)
	autoBan := 1
	ch := &model.Channel{
		Id:       id,
		Type:     constant.ChannelTypeDoubaoVideo,
		Key:      fmt.Sprintf("sk-test-channel-%d", id),
		Status:   common.ChannelStatusEnabled,
		Name:     fmt.Sprintf("volc-ch-%d", id),
		Weight:   &weight,
		Models:   modelName,
		Group:    group,
		Priority: &priority,
		AutoBan:  &autoBan,
	}
	require.NoError(t, db.Create(ch).Error)
	for g := range strings.SplitSeq(group, ",") {
		g = strings.TrimSpace(g)
		if g == "" {
			continue
		}
		for m := range strings.SplitSeq(modelName, ",") {
			m = strings.TrimSpace(m)
			if m == "" {
				continue
			}
			require.NoError(t, db.Create(&model.Ability{
				Group:     g,
				Model:     m,
				ChannelId: id,
				Enabled:   true,
				Priority:  &priority,
				Weight:    weight,
			}).Error)
		}
	}
	if cred != nil {
		cred.ChannelId = id
		_, err := model.UpsertVolcAssetCredential(cred)
		require.NoError(t, err)
	}
	model.InitChannelCache()
	return ch
}

func newVolcAssetGinContext(userId, tokenId int, group, userGroup string) *gin.Context {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/video/assets/ark", nil)
	c.Set("id", userId)
	common.SetContextKey(c, constant.ContextKeyTokenId, tokenId)
	common.SetContextKey(c, constant.ContextKeyUsingGroup, group)
	common.SetContextKey(c, constant.ContextKeyUserGroup, userGroup)
	return c
}

func TestSignVolcAssetRequestGoldenVectorAndPathNormalization(t *testing.T) {
	fixedNow := time.Date(2026, 7, 4, 9, 30, 0, 0, time.UTC)

	// Golden vector aligned byte-for-byte with production Volcengine Ark V4 signing.
	signed, err := SignVolcAssetRequest(VolcAssetSignParams{
		AccessKeyID: "test-access-key-id",
		SecretKey:   "test-secret-key-value",
		BaseURL:     "https://ark.cn-beijing.volcengineapi.com",
		Action:      "CreateAssetGroup",
		Version:     VolcAssetAPIVersion,
		BodyBytes:   []byte(`{"Name":"seedance_test_group","Description":"测试素材组","GroupType":"AIGC"}`),
		Now:         fixedNow,
	})
	require.NoError(t, err)
	assert.Equal(t, "Action=CreateAssetGroup&Version=2024-01-01", signed.QueryString)
	assert.Equal(t, "20260704T093000Z", signed.Headers["X-Date"])
	assert.Equal(t, "3564e9c6caea7c69a49dcd9d698fcf479d931158e9fa8563e298d9fc48a7006f", signed.Headers["X-Content-Sha256"])
	assert.Equal(
		t,
		"HMAC-SHA256 Credential=test-access-key-id/20260704/cn-beijing/ark/request, SignedHeaders=content-type;host;x-content-sha256;x-date, Signature=8552f36b459868d296dc5efba39e2232a0eb535cfb87c5a046282547e8f03332",
		signed.Headers["Authorization"],
	)
	assert.Equal(t, "https://ark.cn-beijing.volcengineapi.com/?Action=CreateAssetGroup&Version=2024-01-01", signed.URL)

	// Non-root paths normalize with trailing slash and change canonical signature.
	withPath, err := SignVolcAssetRequest(VolcAssetSignParams{
		AccessKeyID: "nova-ak",
		SecretKey:   "nova-sk",
		BaseURL:     "https://nova.shanhaix.com/api/v3/ark",
		Action:      "ListAssetGroups",
		BodyBytes:   []byte(`{"PageNumber":1,"PageSize":10}`),
		Now:         fixedNow,
	})
	require.NoError(t, err)
	assert.Equal(t, "nova.shanhaix.com", withPath.Host)
	assert.Equal(t, "/api/v3/ark/", withPath.Path)
	assert.Equal(t, "https://nova.shanhaix.com/api/v3/ark/?Action=ListAssetGroups&Version=2024-01-01", withPath.URL)

	withTrailingSlash, err := SignVolcAssetRequest(VolcAssetSignParams{
		AccessKeyID: "nova-ak",
		SecretKey:   "nova-sk",
		BaseURL:     "https://nova.shanhaix.com/api/v3/ark/",
		Action:      "ListAssetGroups",
		BodyBytes:   []byte(`{"PageNumber":1,"PageSize":10}`),
		Now:         fixedNow,
	})
	require.NoError(t, err)
	assert.Equal(t, withPath.Headers["Authorization"], withTrailingSlash.Headers["Authorization"])

	withRootPath, err := SignVolcAssetRequest(VolcAssetSignParams{
		AccessKeyID: "nova-ak",
		SecretKey:   "nova-sk",
		BaseURL:     "https://nova.shanhaix.com",
		Action:      "ListAssetGroups",
		BodyBytes:   []byte(`{"PageNumber":1,"PageSize":10}`),
		Now:         fixedNow,
	})
	require.NoError(t, err)
	assert.NotEqual(t, withPath.Headers["Authorization"], withRootPath.Headers["Authorization"])
}

func TestNormalizeVolcAssetActionWhitelist(t *testing.T) {
	allowed := []struct {
		raw  string
		want string
	}{
		{"CreateAssetGroup", "CreateAssetGroup"},
		{"list_asset_groups", "ListAssetGroups"},
		{"GETASSETGROUP", "GetAssetGroup"},
		{"update-asset-group", "UpdateAssetGroup"},
		{"DeleteAssetGroup", "DeleteAssetGroup"},
		{"createasset", "CreateAsset"},
		{"ListAssets", "ListAssets"},
		{"get_asset", "GetAsset"},
		{"UpdateAsset", "UpdateAsset"},
		{"delete_asset", "DeleteAsset"},
		{"CreateVisualValidateSession", "CreateVisualValidateSession"},
		{"get_visual_validate_result", "GetVisualValidateResult"},
	}
	for _, tc := range allowed {
		got, ok := NormalizeVolcAssetAction(tc.raw)
		assert.True(t, ok, tc.raw)
		assert.Equal(t, tc.want, got)
	}

	rejected := []string{"", "ListUsers", "CreateAsset&Version=foo", "../DeleteAsset", "Create Asset", "DropTable"}
	for _, raw := range rejected {
		_, ok := NormalizeVolcAssetAction(raw)
		assert.False(t, ok, raw)
	}
}

func TestVolcAssetStrictSSRFIndependentOfGlobalToggle(t *testing.T) {
	fetchSetting := system_setting.GetFetchSetting()
	prevEnable := fetchSetting.EnableSSRFProtection
	fetchSetting.EnableSSRFProtection = false
	t.Cleanup(func() { fetchSetting.EnableSSRFProtection = prevEnable })

	// BaseURL validation: strict https, no userinfo/query/fragment, no private IPs.
	assert.NoError(t, ValidateVolcAssetBaseURL("https://93.184.216.34/api/v3/ark"))
	for _, bad := range []string{
		"http://93.184.216.34/api/v3/ark",
		"https://user:pass@93.184.216.34/api/v3/ark",
		"https://93.184.216.34/api/v3/ark?Action=Foo",
		"https://93.184.216.34/api/v3/ark#frag",
		"https://127.0.0.1/api/v3/ark",
		"https://10.0.0.1/api/v3/ark",
		"https://169.254.169.254/latest/meta-data",
		"https://[::1]/api/v3/ark",
		"https://[::ffff:127.0.0.1]/api/v3/ark",
		"https://100.64.0.1/api/v3/ark",
		"https://93.184.216.34:6379/api/v3/ark",
	} {
		assert.Error(t, ValidateVolcAssetBaseURL(bad), "expected BaseURL SSRF reject: %s", bad)
	}

	// Media URL validation: http/https allowed, private IPs & userinfo blocked.
	assert.NoError(t, ValidateVolcAssetMediaURL("https://93.184.216.34/portrait.png"))
	assert.NoError(t, ValidateVolcAssetMediaURL("http://93.184.216.34/portrait.png"))
	for _, bad := range []string{
		"file:///etc/passwd",
		"https://user:pass@93.184.216.34/portrait.png",
		"http://127.0.0.1/portrait.png",
		"http://169.254.169.254/latest/meta-data",
		"http://192.168.1.10/portrait.png",
		"http://0.0.0.0/portrait.png",
		"http://[::1]/portrait.png",
		"http://[::ffff:127.0.0.1]/portrait.png",
	} {
		assert.Error(t, ValidateVolcAssetMediaURL(bad), "expected media URL SSRF reject: %s", bad)
	}
}

func TestVolcAssetProxyTenantIsolationDefaultGroupTruncateShanhaiAndRollback(t *testing.T) {
	db := setupVolcAssetTestDB(t)

	var mu sync.Mutex
	var recordedCalls []struct {
		Action string
		Body   map[string]any
	}
	failDeleteNotFound := false

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		action := r.URL.Query().Get("Action")
		raw, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		body := map[string]any{}
		if len(raw) > 0 {
			require.NoError(t, common.Unmarshal(raw, &body))
		}
		mu.Lock()
		recordedCalls = append(recordedCalls, struct {
			Action string
			Body   map[string]any
		}{Action: action, Body: body})
		notFoundMode := failDeleteNotFound
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch action {
		case "CreateAsset":
			_, _ = w.Write([]byte(`{"ResponseMetadata":{"RequestId":"r1"},"Result":{"Id":"asset-created-1","Status":"Active"}}`))
		case "CreateVisualValidateSession":
			_, _ = w.Write([]byte(`{"ResponseMetadata":{"RequestId":"r2"},"Result":{"BytedToken":"byted-tok-1","H5Link":"https://example.com/h5"}}`))
		case "GetVisualValidateResult":
			_, _ = w.Write([]byte(`{"ResponseMetadata":{"RequestId":"r3"},"Result":{"Status":"Passed","GroupId":"grp-liveness-1"}}`))
		case "DeleteAsset":
			if notFoundMode {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"ResponseMetadata":{"Error":{"Code":"ResourceNotFound","Message":"asset not found at shanhai https://nova.shanhaix.com"}}}`))
				return
			}
			_, _ = w.Write([]byte(`{"ResponseMetadata":{"RequestId":"r4"},"Result":{"Deleted":true}}`))
		case "ListAssetGroups":
			_, _ = w.Write([]byte(`{"ResponseMetadata":{"RequestId":"r5"},"Result":{"Items":[]}}`))
		default:
			_, _ = w.Write([]byte(`{"ResponseMetadata":{"RequestId":"r0"},"Result":{}}`))
		}
	}))
	defer upstream.Close()

	volcAssetTestHTTPClient = upstream.Client()
	volcAssetSkipBaseURLSSRFForTest = true

	seedVolcAssetChannel(t, db, 101, "default", "doubao-seedance-2.5", 100, &model.VolcAssetCredential{
		BaseURL:        upstream.URL + "/api/v3/ark",
		AccessKeyID:    "AK-TEST-101",
		SecretKey:      "SK-TEST-SECRET-101",
		ProjectName:    "proj-shanhai",
		DefaultGroup:   "grp-shared-default",
		ProviderFlavor: model.VolcAssetProviderFlavorShanhai,
	})

	// 1. Credential upsert with empty SecretKey preserves stored secret.
	updatedCred, err := model.UpsertVolcAssetCredential(&model.VolcAssetCredential{
		ChannelId:      101,
		BaseURL:        upstream.URL + "/api/v3/ark",
		AccessKeyID:    "AK-TEST-101",
		SecretKey:      "",
		ProjectName:    "proj-shanhai",
		DefaultGroup:   "grp-shared-default",
		ProviderFlavor: model.VolcAssetProviderFlavorShanhai,
	})
	require.NoError(t, err)
	assert.Equal(t, "SK-TEST-SECRET-101", updatedCred.SecretKey)

	// 2. CreateAsset auto-fills DefaultGroup, truncates 70 Chinese runes to 64 valid UTF-8 runes, and injects ProjectName.
	ctxUser1 := newVolcAssetGinContext(1, 10, "default", "default")
	longChineseName := strings.Repeat("真", 70)
	_, assetErr := ProxyVolcAssetArkAction(ctxUser1, VolcAssetProxyRequest{
		Action:  "CreateAsset",
		Version: VolcAssetAPIVersion,
		Model:   "doubao-seedance-2.5",
		Body: map[string]any{
			"URL":       "https://93.184.216.34/portrait.png",
			"Name":      longChineseName,
			"AssetType": "Image",
		},
	})
	require.Nil(t, assetErr)

	mu.Lock()
	require.Len(t, recordedCalls, 1)
	assert.Equal(t, "CreateAsset", recordedCalls[0].Action)
	assert.Equal(t, "grp-shared-default", recordedCalls[0].Body["GroupId"])
	assert.Equal(t, "proj-shanhai", recordedCalls[0].Body["ProjectName"])
	sentName, _ := recordedCalls[0].Body["Name"].(string)
	assert.True(t, utf8.ValidString(sentName))
	assert.Equal(t, 64, utf8.RuneCountInString(sentName))
	mu.Unlock()

	// 3. Binding ownership conflict must never overwrite UserId.
	_, conflictErr := model.CreateVolcAssetBinding(&model.VolcAssetBinding{
		ResourceType: model.VolcAssetResourceTypeAsset,
		ResourceId:   "asset-created-1",
		ChannelId:    101,
		UserId:       2,
		Status:       "Active",
	})
	assert.ErrorIs(t, conflictErr, model.ErrVolcAssetOwnershipConflict)

	// 4. Local multi-tenant ListAssets NEVER calls upstream and isolates users.
	_, err = model.CreateVolcAssetBinding(&model.VolcAssetBinding{
		ResourceType:  model.VolcAssetResourceTypeAsset,
		ResourceId:    "asset-user2-secret",
		ChannelId:     101,
		UserId:        2,
		ParentGroupId: "grp-shared-default",
		Name:          "user2-face",
		AssetType:     "Image",
		Status:        "Active",
	})
	require.NoError(t, err)

	callsBeforeList := len(recordedCalls)
	listResp, listErr := ProxyVolcAssetArkAction(ctxUser1, VolcAssetProxyRequest{
		Action:  "ListAssets",
		Version: VolcAssetAPIVersion,
		Body:    map[string]any{"PageNumber": 1, "PageSize": 20},
	})
	require.Nil(t, listErr)
	assert.Equal(t, callsBeforeList, len(recordedCalls), "ListAssets must not call upstream")
	assert.Contains(t, string(listResp), "asset-created-1")
	assert.NotContains(t, string(listResp), "asset-user2-secret")

	// 5. DefaultGroup is strictly protected against UpdateAssetGroup / DeleteAssetGroup (403).
	for _, tc := range []struct {
		action string
		body   map[string]any
	}{
		{action: "UpdateAssetGroup", body: map[string]any{"Id": "grp-shared-default", "Name": "hacked"}},
		{action: "DeleteAssetGroup", body: map[string]any{"Id": "grp-shared-default"}},
	} {
		_, protErr := ProxyVolcAssetArkAction(ctxUser1, VolcAssetProxyRequest{
			Action:  tc.action,
			Version: VolcAssetAPIVersion,
			Body:    tc.body,
		})
		require.NotNil(t, protErr)
		assert.Equal(t, http.StatusForbidden, protErr.StatusCode)
	}

	// 6. Shanhai CreateVisualValidateSession rejects CallbackURL, verifies AssetId ownership, strips AssetId upstream, and binds session.
	_, cbErr := ProxyVolcAssetArkAction(ctxUser1, VolcAssetProxyRequest{
		Action:  "CreateVisualValidateSession",
		Version: VolcAssetAPIVersion,
		Body:    map[string]any{"AssetId": "asset-created-1", "CallbackURL": "https://evil.example/cb"},
	})
	require.NotNil(t, cbErr)
	assert.Equal(t, http.StatusBadRequest, cbErr.StatusCode)

	_, sessErr := ProxyVolcAssetArkAction(ctxUser1, VolcAssetProxyRequest{
		Action:  "CreateVisualValidateSession",
		Version: VolcAssetAPIVersion,
		Body:    map[string]any{"AssetId": "asset-created-1"},
	})
	require.Nil(t, sessErr)

	mu.Lock()
	lastCall := recordedCalls[len(recordedCalls)-1]
	assert.Equal(t, "CreateVisualValidateSession", lastCall.Action)
	_, hasAssetId := lastCall.Body["AssetId"]
	assert.False(t, hasAssetId, "shanhai flavor must strip AssetId")
	mu.Unlock()

	// Cross-tenant GetVisualValidateResult is blocked with 403.
	ctxUser2 := newVolcAssetGinContext(2, 20, "default", "default")
	_, crossSessErr := ProxyVolcAssetArkAction(ctxUser2, VolcAssetProxyRequest{
		Action:  "GetVisualValidateResult",
		Version: VolcAssetAPIVersion,
		Body:    map[string]any{"BytedToken": "byted-tok-1"},
	})
	require.NotNil(t, crossSessErr)
	assert.Equal(t, http.StatusForbidden, crossSessErr.StatusCode)

	// Owner GetVisualValidateResult succeeds and binds returned GroupId.
	_, ownSessErr := ProxyVolcAssetArkAction(ctxUser1, VolcAssetProxyRequest{
		Action:  "GetVisualValidateResult",
		Version: VolcAssetAPIVersion,
		Body:    map[string]any{"BytedToken": "byted-tok-1"},
	})
	require.Nil(t, ownSessErr)
	livenessGroup, err := model.GetVolcAssetBinding(model.VolcAssetResourceTypeGroup, "grp-liveness-1")
	require.NoError(t, err)
	assert.Equal(t, 1, livenessGroup.UserId)
	assert.Equal(t, 101, livenessGroup.ChannelId)

	// 7. DeleteAsset cleans local binding even when upstream returns NotFound, and sanitizes upstream error.
	mu.Lock()
	failDeleteNotFound = true
	mu.Unlock()
	_, delErr := ProxyVolcAssetArkAction(ctxUser1, VolcAssetProxyRequest{
		Action:  "DeleteAsset",
		Version: VolcAssetAPIVersion,
		Body:    map[string]any{"Id": "asset-created-1"},
	})
	require.NotNil(t, delErr)
	assert.Equal(t, http.StatusNotFound, delErr.StatusCode)
	assert.NotContains(t, strings.ToLower(delErr.Message), "shanhai")
	assert.NotContains(t, delErr.Message, "nova.shanhaix.com")
	_, lookupAfterDel := model.GetVolcAssetBinding(model.VolcAssetResourceTypeAsset, "asset-created-1")
	assert.ErrorIs(t, lookupAfterDel, gorm.ErrRecordNotFound)

	// 8. Admin connectivity test runs read-only ListAssetGroups with Filter.GroupType=AIGC.
	testRes, testErr := TestVolcAssetCredential(context.Background(), 101, nil)
	require.NoError(t, testErr)
	assert.True(t, testRes.OK)
	// Overriding BaseURL without supplying a SecretKey must not sign requests with the saved secret.
	_, crossHostErr := TestVolcAssetCredential(context.Background(), 101, &VolcAssetCredentialTestOverride{
		BaseURL:     upstream.URL + "/other-host",
		AccessKeyID: "AK_TEST_001",
	})
	require.Error(t, crossHostErr)
	assert.Contains(t, crossHostErr.Error(), "secret_key")

	// 9. Best-effort upstream rollback DeleteAsset when DB persistence fails.
	mu.Lock()
	failDeleteNotFound = false
	beforeRollbackCount := len(recordedCalls)
	mu.Unlock()
	require.NoError(t, db.Migrator().DropTable(&model.VolcAssetBinding{}))
	_, rollbackErr := ProxyVolcAssetArkAction(ctxUser1, VolcAssetProxyRequest{
		Action:  "CreateAsset",
		Version: VolcAssetAPIVersion,
		Body: map[string]any{
			"URL":       "https://93.184.216.34/rollback.png",
			"Name":      "rollback-test",
			"AssetType": "Image",
		},
	})
	require.NotNil(t, rollbackErr)
	assert.Equal(t, http.StatusInternalServerError, rollbackErr.StatusCode)
	mu.Lock()
	require.GreaterOrEqual(t, len(recordedCalls), beforeRollbackCount+2)
	assert.Equal(t, "CreateAsset", recordedCalls[len(recordedCalls)-2].Action)
	assert.Equal(t, "DeleteAsset", recordedCalls[len(recordedCalls)-1].Action)
	assert.Equal(t, "asset-created-1", recordedCalls[len(recordedCalls)-1].Body["Id"])
	mu.Unlock()
}

func TestDisableChannelCascadesLinkedDlpSplitTierSiblings(t *testing.T) {
	db := setupVolcAssetTestDB(t)

	tag := "鲸彩"
	otherTag := "360商中"
	sharedKey := "sk-shared-supplier-key"
	chPrimary := seedVolcAssetChannel(t, db, 201, "default", "gpt-5", 100, nil)
	chSiblingSameKey := seedVolcAssetChannel(t, db, 202, "default", "claude-opus-4.7", 90, nil)
	chSiblingDiffKey := seedVolcAssetChannel(t, db, 203, "default", "gemini-2.5-pro", 85, nil)
	chUnrelatedTagSameKey := seedVolcAssetChannel(t, db, 204, "default", "deepseek-v4", 80, nil)

	require.NoError(t, db.Model(&model.Channel{}).Where("id IN ?", []int{chPrimary.Id, chSiblingSameKey.Id}).Updates(map[string]any{"tag": tag, "key": sharedKey}).Error)
	require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", chSiblingDiffKey.Id).Updates(map[string]any{"tag": tag, "key": "sk-independent-gemini-key"}).Error)
	require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", chUnrelatedTagSameKey.Id).Updates(map[string]any{"tag": otherTag, "key": sharedKey}).Error)
	model.InitChannelCache()

	DisableChannel(types.ChannelError{
		ChannelId:   chPrimary.Id,
		ChannelName: chPrimary.Name,
		AutoBan:     true,
	}, "upstream returned status code 402: insufficient_balance")

	reloadedPrimary, err := model.GetChannelById(chPrimary.Id, false)
	require.NoError(t, err)
	assert.Equal(t, common.ChannelStatusAutoDisabled, reloadedPrimary.Status)

	reloadedSameKey, err := model.GetChannelById(chSiblingSameKey.Id, false)
	require.NoError(t, err)
	assert.Equal(t, common.ChannelStatusAutoDisabled, reloadedSameKey.Status)

	// Same Chinese supplier tag with an independent physical API key must stay enabled.
	reloadedDiffKey, err := model.GetChannelById(chSiblingDiffKey.Id, false)
	require.NoError(t, err)
	assert.Equal(t, common.ChannelStatusEnabled, reloadedDiffKey.Status)

	// Different supplier tag must stay enabled even with matching key.
	reloadedUnrelated, err := model.GetChannelById(chUnrelatedTagSameKey.Id, false)
	require.NoError(t, err)
	assert.Equal(t, common.ChannelStatusEnabled, reloadedUnrelated.Status)

	// Multi-key single-key failure (source stays enabled) must cascade ONLY to siblings containing that exact key.
	weight := uint(100)
	priority := int64(100)
	autoBan := 1
	multiTag := "芯化和云海外"
	mkSource := &model.Channel{
		Id:       210,
		Type:     constant.ChannelTypeOpenAI,
		Key:      "sk-mk-bad\nsk-mk-good",
		Status:   common.ChannelStatusEnabled,
		Name:     "mk-source",
		Models:   "gpt-5",
		Group:    "default",
		Tag:      &multiTag,
		Priority: &priority,
		Weight:   &weight,
		AutoBan:  &autoBan,
		ChannelInfo: model.ChannelInfo{
			IsMultiKey:   true,
			MultiKeySize: 2,
		},
	}
	mkSiblingShared := &model.Channel{
		Id:       211,
		Type:     constant.ChannelTypeOpenAI,
		Key:      "sk-mk-bad\nsk-mk-other",
		Status:   common.ChannelStatusEnabled,
		Name:     "mk-sibling-shared",
		Models:   "claude-opus-4.8",
		Group:    "default",
		Tag:      &multiTag,
		Priority: &priority,
		Weight:   &weight,
		AutoBan:  &autoBan,
		ChannelInfo: model.ChannelInfo{
			IsMultiKey:   true,
			MultiKeySize: 2,
		},
	}
	mkSiblingDisjoint := &model.Channel{
		Id:       212,
		Type:     constant.ChannelTypeOpenAI,
		Key:      "sk-mk-completely-different",
		Status:   common.ChannelStatusEnabled,
		Name:     "mk-sibling-disjoint",
		Models:   "gemini-2.5-pro",
		Group:    "default",
		Tag:      &multiTag,
		Priority: &priority,
		Weight:   &weight,
		AutoBan:  &autoBan,
	}
	require.NoError(t, db.Create(mkSource).Error)
	require.NoError(t, db.Create(mkSiblingShared).Error)
	require.NoError(t, db.Create(mkSiblingDisjoint).Error)
	model.InitChannelCache()

	DisableChannel(types.ChannelError{
		ChannelId:   mkSource.Id,
		ChannelName: mkSource.Name,
		UsingKey:    "sk-mk-bad",
		AutoBan:     true,
	}, "HTTP/1.1 401 invalid_api_key")

	reloadedMKSource, err := model.GetChannelById(mkSource.Id, false)
	require.NoError(t, err)
	assert.Equal(t, common.ChannelStatusEnabled, reloadedMKSource.Status)
	assert.Equal(t, common.ChannelStatusAutoDisabled, reloadedMKSource.ChannelInfo.MultiKeyStatusList[0])

	reloadedMKSiblingShared, err := model.GetChannelById(mkSiblingShared.Id, false)
	require.NoError(t, err)
	assert.Equal(t, common.ChannelStatusEnabled, reloadedMKSiblingShared.Status)
	assert.Equal(t, common.ChannelStatusAutoDisabled, reloadedMKSiblingShared.ChannelInfo.MultiKeyStatusList[0])

	reloadedMKSiblingDisjoint, err := model.GetChannelById(mkSiblingDisjoint.Id, false)
	require.NoError(t, err)
	assert.Equal(t, common.ChannelStatusEnabled, reloadedMKSiblingDisjoint.Status)
}

func TestVolcAssetHardeningAuthSSRFUpsertSessionAndCleanup(t *testing.T) {
	db := setupVolcAssetTestDB(t)

	// 1. SignVolcAssetRequest lowercases host and strips default :443/:80 ports.
	fixedNow := time.Date(2026, 7, 4, 9, 30, 0, 0, time.UTC)
	canonicalSig, err := SignVolcAssetRequest(VolcAssetSignParams{
		AccessKeyID: "test-ak",
		SecretKey:   "test-sk",
		BaseURL:     "https://ark.cn-beijing.volcengineapi.com",
		Action:      "ListAssetGroups",
		BodyBytes:   []byte(`{"PageSize":1}`),
		Now:         fixedNow,
	})
	require.NoError(t, err)
	upperPortSig, err := SignVolcAssetRequest(VolcAssetSignParams{
		AccessKeyID: "test-ak",
		SecretKey:   "test-sk",
		BaseURL:     "https://ARK.CN-BEIJING.VOLCENGINEAPI.COM:443",
		Action:      "ListAssetGroups",
		BodyBytes:   []byte(`{"PageSize":1}`),
		Now:         fixedNow,
	})
	require.NoError(t, err)
	assert.Equal(t, "ark.cn-beijing.volcengineapi.com", upperPortSig.Host)
	assert.Equal(t, canonicalSig.Headers["Authorization"], upperPortSig.Headers["Authorization"])

	httpPortSig, err := SignVolcAssetRequest(VolcAssetSignParams{
		AccessKeyID: "test-ak",
		SecretKey:   "test-sk",
		BaseURL:     "http://EXAMPLE.COM:80/api/v3/ark",
		Action:      "ListAssetGroups",
		BodyBytes:   []byte(`{}`),
		Now:         fixedNow,
	})
	require.NoError(t, err)
	assert.Equal(t, "example.com", httpPortSig.Host)

	longBytedToken := "byted-jwt-" + strings.Repeat("x", 180)
	var mu sync.Mutex
	mode := "normal"
	var hitServers []string

	makeServer := func(label string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			action := r.URL.Query().Get("Action")
			mu.Lock()
			hitServers = append(hitServers, label+":"+action)
			curMode := mode
			mu.Unlock()

			w.Header().Set("Content-Type", "application/json")
			switch {
			case curMode == "raw_long_500":
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(strings.Repeat("E", 1200)))
			case curMode == "vendor_code_500":
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"ResponseMetadata":{"Error":{"Code":"ShanhaiInternalError","Message":"broken upstream"}}}`))
			case action == "CreateAssetGroup":
				_, _ = w.Write([]byte(`{"ResponseMetadata":{"RequestId":"r1"},"Result":{"Id":"grp-new-1"}}`))
			case action == "GetAssetGroup":
				_, _ = w.Write([]byte(`{"ResponseMetadata":{"RequestId":"r2"},"Result":{"Id":"grp-shared-default"}}`))
			case action == "CreateVisualValidateSession":
				_, _ = w.Write([]byte(`{"ResponseMetadata":{"RequestId":"r3"},"Result":{"BytedToken":"` + longBytedToken + `"}}`))
			case action == "GetVisualValidateResult":
				_, _ = w.Write([]byte(`{"ResponseMetadata":{"RequestId":"r4"},"Result":{"Status":"Passed","GroupId":"grp-shared-default"}}`))
			default:
				_, _ = w.Write([]byte(`{"ResponseMetadata":{"RequestId":"r0"},"Result":{"Items":[]}}`))
			}
		}))
	}
	srv1 := makeServer("ch301")
	defer srv1.Close()
	srv2 := makeServer("ch302")
	defer srv2.Close()

	volcAssetTestHTTPClient = srv1.Client()
	volcAssetSkipBaseURLSSRFForTest = true

	seedVolcAssetChannel(t, db, 301, "default", "doubao-seedance-2.5", 100, &model.VolcAssetCredential{
		BaseURL:      srv1.URL + "/api/v3/ark",
		AccessKeyID:  "AK-301",
		SecretKey:    "SK-301",
		DefaultGroup: "grp-shared-default",
	})
	seedVolcAssetChannel(t, db, 302, "default", "doubao-seedance-2.0", 50, &model.VolcAssetCredential{
		BaseURL:      srv2.URL + "/api/v3/ark",
		AccessKeyID:  "AK-302",
		SecretKey:    "SK-302",
		DefaultGroup: "grp-other-default",
	})

	// 2. UpsertVolcAssetCredential requires SecretKey when BaseURL or AccessKeyID changes.
	_, err = model.UpsertVolcAssetCredential(&model.VolcAssetCredential{
		ChannelId:   301,
		BaseURL:     srv2.URL + "/api/v3/ark",
		AccessKeyID: "AK-301",
		SecretKey:   "",
	})
	assert.ErrorIs(t, err, model.ErrVolcAssetSecretRequiredOnChange)

	_, err = model.UpsertVolcAssetCredential(&model.VolcAssetCredential{
		ChannelId:   301,
		BaseURL:     srv1.URL + "/api/v3/ark",
		AccessKeyID: "AK-CHANGED",
		SecretKey:   "",
	})
	assert.ErrorIs(t, err, model.ErrVolcAssetSecretRequiredOnChange)

	// Preserves SecretKey when normalized BaseURL (trailing slash) and AccessKeyID match.
	keptCred, err := model.UpsertVolcAssetCredential(&model.VolcAssetCredential{
		ChannelId:    301,
		BaseURL:      srv1.URL + "/api/v3/ark/",
		AccessKeyID:  "AK-301",
		SecretKey:    "",
		ProjectName:  "updated-proj",
		DefaultGroup: "grp-shared-default",
	})
	require.NoError(t, err)
	assert.Equal(t, "SK-301", keptCred.SecretKey)
	assert.Equal(t, "updated-proj", keptCred.ProjectName)

	// 3. TokenModelLimit enforced even when model parameter is omitted.
	ctxRestricted := newVolcAssetGinContext(1, 10, "default", "default")
	common.SetContextKey(ctxRestricted, constant.ContextKeyTokenModelLimitEnabled, true)
	common.SetContextKey(ctxRestricted, constant.ContextKeyTokenModelLimit, map[string]bool{"gpt-4o-mini": true})
	_, limitErr := ProxyVolcAssetArkAction(ctxRestricted, VolcAssetProxyRequest{
		Action:  "CreateAssetGroup",
		Version: VolcAssetAPIVersion,
		Model:   "",
		Body:    map[string]any{"Name": "blocked-group"},
	})
	require.NotNil(t, limitErr)
	assert.Equal(t, http.StatusForbidden, limitErr.StatusCode)
	assert.Equal(t, "token_model_forbidden", limitErr.Code)

	// 4. PinSourceToken overrides priority selection.
	ctxPinned := newVolcAssetGinContext(1, 11, "default", "default")
	GetChannelConstraints(ctxPinned).AddPin(taskdto.ChannelPin{
		ChannelId: 302,
		Source:    taskdto.PinSourceToken,
		Rank:      taskdto.PinRankToken,
		RetryMode: taskdto.PinRetrySingleAttempt,
	})
	_, pinErr := ProxyVolcAssetArkAction(ctxPinned, VolcAssetProxyRequest{
		Action:  "CreateAssetGroup",
		Version: VolcAssetAPIVersion,
		Body:    map[string]any{"Name": "pinned-group"},
	})
	require.Nil(t, pinErr)
	mu.Lock()
	require.NotEmpty(t, hitServers)
	assert.Equal(t, "ch302:CreateAssetGroup", hitServers[len(hitServers)-1])
	mu.Unlock()

	// 5. CreateAsset hides internal SSRF IP/DNS details and bounds AssetType <= 32 runes.
	ctxUser1 := newVolcAssetGinContext(1, 12, "default", "default")
	_, ssrfErr := ProxyVolcAssetArkAction(ctxUser1, VolcAssetProxyRequest{
		Action:  "CreateAsset",
		Version: VolcAssetAPIVersion,
		Body:    map[string]any{"URL": "http://127.0.0.1/internal.png"},
	})
	require.NotNil(t, ssrfErr)
	assert.Equal(t, http.StatusBadRequest, ssrfErr.StatusCode)
	assert.Equal(t, "URL is not allowed by SSRF policy", ssrfErr.Message)

	_, longTypeErr := ProxyVolcAssetArkAction(ctxUser1, VolcAssetProxyRequest{
		Action:  "CreateAsset",
		Version: VolcAssetAPIVersion,
		Body: map[string]any{
			"URL":       "https://93.184.216.34/portrait.png",
			"AssetType": strings.Repeat("T", 33),
		},
	})
	require.NotNil(t, longTypeErr)
	assert.Equal(t, http.StatusBadRequest, longTypeErr.StatusCode)

	// 6. Long (>128 char) BytedToken is hashed (64 hex chars), and GetVisualValidateResult skips personal binding for shared DefaultGroup.
	_, sessErr := ProxyVolcAssetArkAction(ctxUser1, VolcAssetProxyRequest{
		Action:  "CreateVisualValidateSession",
		Version: VolcAssetAPIVersion,
		Body:    map[string]any{},
	})
	require.Nil(t, sessErr)
	sessBinding, err := model.GetVolcAssetBinding(model.VolcAssetResourceTypeSession, sha256HexBytes([]byte(longBytedToken)))
	require.NoError(t, err)
	assert.Len(t, sessBinding.ResourceId, 64)

	_, resErr := ProxyVolcAssetArkAction(ctxUser1, VolcAssetProxyRequest{
		Action:  "GetVisualValidateResult",
		Version: VolcAssetAPIVersion,
		Body:    map[string]any{"BytedToken": longBytedToken},
	})
	require.Nil(t, resErr)
	_, defaultGroupPersonalBinding := model.GetVolcAssetBinding(model.VolcAssetResourceTypeGroup, "grp-shared-default")
	assert.ErrorIs(t, defaultGroupPersonalBinding, gorm.ErrRecordNotFound)

	// Even if a stray binding existed for DefaultGroup under user 1, user 2 can still GetAssetGroup(DefaultGroup).
	_, err = model.CreateVolcAssetBinding(&model.VolcAssetBinding{
		ResourceType: model.VolcAssetResourceTypeGroup,
		ResourceId:   "grp-shared-default",
		ChannelId:    301,
		UserId:       1,
		Status:       "Active",
	})
	require.NoError(t, err)
	ctxUser2 := newVolcAssetGinContext(2, 20, "default", "default")
	_, getDefErr := ProxyVolcAssetArkAction(ctxUser2, VolcAssetProxyRequest{
		Action:  "GetAssetGroup",
		Version: VolcAssetAPIVersion,
		Body:    map[string]any{"Id": "grp-shared-default"},
	})
	require.Nil(t, getDefErr)

	// 7. UpdateAsset rejects a deleted target group.
	_, err = model.CreateVolcAssetBinding(&model.VolcAssetBinding{
		ResourceType: model.VolcAssetResourceTypeGroup,
		ResourceId:   "grp-deleted",
		ChannelId:    301,
		UserId:       1,
		Status:       model.VolcAssetBindingStatusDeleted,
	})
	require.NoError(t, err)
	_, err = model.CreateVolcAssetBinding(&model.VolcAssetBinding{
		ResourceType:  model.VolcAssetResourceTypeAsset,
		ResourceId:    "asset-u1-move",
		ChannelId:     301,
		UserId:        1,
		ParentGroupId: "grp-shared-default",
		Status:        "Active",
	})
	require.NoError(t, err)
	_, updErr := ProxyVolcAssetArkAction(ctxUser1, VolcAssetProxyRequest{
		Action:  "UpdateAsset",
		Version: VolcAssetAPIVersion,
		Body:    map[string]any{"Id": "asset-u1-move", "GroupId": "grp-deleted"},
	})
	require.NotNil(t, updErr)
	assert.Equal(t, http.StatusForbidden, updErr.StatusCode)

	// 8. Non-2xx raw body truncated to <= 512 runes, vendor Error.Code sanitized, and network errors return generic message.
	mu.Lock()
	mode = "raw_long_500"
	mu.Unlock()
	_, longErr := ProxyVolcAssetArkAction(ctxUser1, VolcAssetProxyRequest{
		Action:  "CreateAssetGroup",
		Version: VolcAssetAPIVersion,
		Body:    map[string]any{"Name": "err-test"},
	})
	require.NotNil(t, longErr)
	assert.LessOrEqual(t, utf8.RuneCountInString(longErr.Message), volcAssetMaxErrorMessageRunes)

	mu.Lock()
	mode = "vendor_code_500"
	mu.Unlock()
	_, vendorCodeErr := ProxyVolcAssetArkAction(ctxUser1, VolcAssetProxyRequest{
		Action:  "CreateAssetGroup",
		Version: VolcAssetAPIVersion,
		Body:    map[string]any{"Name": "err-test"},
	})
	require.NotNil(t, vendorCodeErr)
	assert.Equal(t, "upstream_asset_error", vendorCodeErr.Code)

	// Closed server simulates network failure -> generic "upstream connection failed".
	deadSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := deadSrv.URL
	deadSrv.Close()
	_, _, netErr := callVolcAssetUpstream(context.Background(), &model.VolcAssetCredential{
		ChannelId:   301,
		BaseURL:     deadURL + "/api/v3/ark",
		AccessKeyID: "AK-301",
		SecretKey:   "SK-301",
	}, "ListAssetGroups", VolcAssetAPIVersion, map[string]any{})
	require.NotNil(t, netErr)
	assert.Equal(t, "upstream connection failed", netErr.Message)

	// 9. Zombie binding cleanup when channel was deleted, plus atomic disabled channel cleanup.
	_, err = model.CreateVolcAssetBinding(&model.VolcAssetBinding{
		ResourceType: model.VolcAssetResourceTypeAsset,
		ResourceId:   "asset-zombie-1",
		ChannelId:    9999,
		UserId:       1,
		Status:       "Active",
	})
	require.NoError(t, err)
	delZombieResp, delZombieErr := ProxyVolcAssetArkAction(ctxUser1, VolcAssetProxyRequest{
		Action:  "DeleteAsset",
		Version: VolcAssetAPIVersion,
		Body:    map[string]any{"Id": "asset-zombie-1"},
	})
	require.Nil(t, delZombieErr)
	assert.Contains(t, string(delZombieResp), `"Deleted":true`)
	_, zombieAfter := model.GetVolcAssetBinding(model.VolcAssetResourceTypeAsset, "asset-zombie-1")
	assert.ErrorIs(t, zombieAfter, gorm.ErrRecordNotFound)

	// Disable ch 302 and run DeleteDisabledChannelsAtomic: ch 302 cred & bindings deleted, ch 301 intact.
	_, err = model.CreateVolcAssetBinding(&model.VolcAssetBinding{
		ResourceType: model.VolcAssetResourceTypeAsset,
		ResourceId:   "asset-on-disabled-302",
		ChannelId:    302,
		UserId:       1,
		Status:       "Active",
	})
	require.NoError(t, err)
	require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", 302).Update("status", common.ChannelStatusManuallyDisabled).Error)
	deletedRows, deletedIDs, _, atomicErr := model.DeleteDisabledChannelsAtomic()
	require.NoError(t, atomicErr)
	assert.Equal(t, int64(1), deletedRows)
	assert.Equal(t, []int{302}, deletedIDs)
	_, cred302Err := model.GetVolcAssetCredentialByChannelId(302)
	assert.ErrorIs(t, cred302Err, gorm.ErrRecordNotFound)
	_, bind302Err := model.GetVolcAssetBinding(model.VolcAssetResourceTypeAsset, "asset-on-disabled-302")
	assert.ErrorIs(t, bind302Err, gorm.ErrRecordNotFound)
	cred301, cred301Err := model.GetVolcAssetCredentialByChannelId(301)
	require.NoError(t, cred301Err)
	assert.Equal(t, "SK-301", cred301.SecretKey)
}

func TestDlpCascadePrecisionMultiKeyAndCostMultiplierValidation(t *testing.T) {
	db := setupVolcAssetTestDB(t)

	// 1. isAccountLevelDisableReason precision.
	for _, nonAccount := range []string{
		"Quota exceeded for quota metric 'generate_content_free_tier_requests' per minute",
		"upstream error req-401-abcd failed",
		"trace_id=402 rate limited",
		"403 unauthorized model access",
		"status code: 429 too many requests",
		"status code: 500 internal server error",
	} {
		assert.False(t, isAccountLevelDisableReason(nonAccount), "should NOT cascade on: %s", nonAccount)
	}
	for _, accountReason := range []string{
		"status code: 401",
		"upstream returned status code 402",
		"status_code=401 invalid key",
		"HTTP/1.1 402 Payment Required",
		"insufficient_balance",
		"exceeded your current quota",
		"invalid_api_key",
		"余额不足",
	} {
		assert.True(t, isAccountLevelDisableReason(accountReason), "SHOULD cascade on: %s", accountReason)
	}

	// 2. Non-account-level quota/RPM error must NOT cascade to dlp: sibling.
	tag := "dlp:precision-test"
	chA := seedVolcAssetChannel(t, db, 401, "default", "gemini-2.5-pro", 100, nil)
	chB := seedVolcAssetChannel(t, db, 402, "default", "gpt-5", 90, nil)
	require.NoError(t, db.Model(&model.Channel{}).Where("id IN ?", []int{chA.Id, chB.Id}).Update("tag", tag).Error)
	model.InitChannelCache()

	DisableChannel(types.ChannelError{
		ChannelId:   chA.Id,
		ChannelName: chA.Name,
		AutoBan:     true,
	}, "Quota exceeded for quota metric 'requests' per minute (req-401-xyz)")

	reloadedA, err := model.GetChannelById(chA.Id, false)
	require.NoError(t, err)
	assert.Equal(t, common.ChannelStatusAutoDisabled, reloadedA.Status)
	reloadedB, err := model.GetChannelById(chB.Id, false)
	require.NoError(t, err)
	assert.Equal(t, common.ChannelStatusEnabled, reloadedB.Status)

	// 3. Multi-key UpdateChannelStatus with non-matching key returns false (no false write).
	weight := uint(100)
	priority := int64(100)
	multiCh := &model.Channel{
		Id:       403,
		Type:     constant.ChannelTypeOpenAI,
		Key:      "sk-key-1\nsk-key-2",
		Status:   common.ChannelStatusEnabled,
		Name:     "multi-key-ch",
		Models:   "gpt-5",
		Group:    "default",
		Priority: &priority,
		Weight:   &weight,
		ChannelInfo: model.ChannelInfo{
			IsMultiKey:   true,
			MultiKeySize: 2,
		},
	}
	require.NoError(t, db.Create(multiCh).Error)
	model.InitChannelCache()
	assert.False(t, model.UpdateChannelStatus(multiCh.Id, "sk-non-existent", common.ChannelStatusAutoDisabled, "insufficient_balance"))
	reloadedMulti, err := model.GetChannelById(multiCh.Id, false)
	require.NoError(t, err)
	assert.Equal(t, common.ChannelStatusEnabled, reloadedMulti.Status)

	// 4. Channel.ValidateSettings cost_multiplier bounds.
	for _, validJSON := range []string{
		`{}`,
		`{"cost_multiplier":0}`,
		`{"cost_multiplier":0.001}`,
		`{"cost_multiplier":1.5}`,
		`{"cost_multiplier":10000}`,
	} {
		s := validJSON
		ch := &model.Channel{Setting: &s}
		assert.NoError(t, ch.ValidateSettings(), "expected valid setting: %s", validJSON)
	}
	for _, invalidJSON := range []string{
		`{"cost_multiplier":-1}`,
		`{"cost_multiplier":0.0001}`,
		`{"cost_multiplier":1e-308}`,
		`{"cost_multiplier":10000.1}`,
	} {
		s := invalidJSON
		ch := &model.Channel{Setting: &s}
		assert.Error(t, ch.ValidateSettings(), "expected invalid setting: %s", invalidJSON)
	}
}

func TestVolcAssetKeyCaseSmugglingAndFieldAllowlist(t *testing.T) {
	db := setupVolcAssetTestDB(t)

	var mu sync.Mutex
	var recordedBodies []map[string]any
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		body := map[string]any{}
		if len(raw) > 0 {
			require.NoError(t, common.Unmarshal(raw, &body))
		}
		mu.Lock()
		recordedBodies = append(recordedBodies, body)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ResponseMetadata":{"RequestId":"r1"},"Result":{"Id":"grp-clean-1"}}`))
	}))
	defer upstream.Close()

	volcAssetTestHTTPClient = upstream.Client()
	volcAssetSkipBaseURLSSRFForTest = true
	seedVolcAssetChannel(t, db, 501, "default", "doubao-seedance-2.5", 100, &model.VolcAssetCredential{
		BaseURL:      upstream.URL + "/api/v3/ark",
		AccessKeyID:  "AK-501",
		SecretKey:    "SK-501",
		ProjectName:  "proj-enforced",
		DefaultGroup: "grp-default-501",
	})

	ctx := newVolcAssetGinContext(1, 10, "default", "default")

	duplicateCases := []struct {
		name   string
		action string
		body   map[string]any
	}{
		{"Id vs iD", "GetAsset", map[string]any{"Id": "a", "iD": "b"}},
		{"URL vs Url", "CreateAsset", map[string]any{"URL": "https://93.184.216.34/a.png", "Url": "http://127.0.0.1/b.png"}},
		{"URL vs image_url", "CreateAsset", map[string]any{"URL": "https://93.184.216.34/a.png", "image_url": "https://93.184.216.34/b.png"}},
		{"GroupId vs groupId", "CreateAsset", map[string]any{"URL": "https://93.184.216.34/a.png", "GroupId": "g1", "groupId": "g2"}},
		{"CallbackURL vs CallbackUrl", "CreateVisualValidateSession", map[string]any{"CallbackURL": "", "CallbackUrl": "https://evil.example/cb"}},
		{"ProjectName vs projectName", "CreateAssetGroup", map[string]any{"Name": "g", "ProjectName": "a", "projectName": "b"}},
		{"AssetId vs AssetID", "CreateVisualValidateSession", map[string]any{"AssetId": "a1", "AssetID": "a2"}},
		{"BytedToken vs bytedToken", "GetVisualValidateResult", map[string]any{"BytedToken": "t1", "bytedToken": "t2"}},
	}
	for _, tc := range duplicateCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ProxyVolcAssetArkAction(ctx, VolcAssetProxyRequest{
				Action:  tc.action,
				Version: VolcAssetAPIVersion,
				Body:    tc.body,
			})
			require.NotNil(t, err)
			assert.Equal(t, http.StatusBadRequest, err.StatusCode)
			assert.Equal(t, "duplicate_parameter", err.Code)
		})
	}

	// Single mixed-case key must still be canonicalized and validated.
	_, ssrfErr := ProxyVolcAssetArkAction(ctx, VolcAssetProxyRequest{
		Action:  "CreateAsset",
		Version: VolcAssetAPIVersion,
		Body:    map[string]any{"Url": "http://127.0.0.1/internal.png"},
	})
	require.NotNil(t, ssrfErr)
	assert.Equal(t, http.StatusBadRequest, ssrfErr.StatusCode)
	assert.Equal(t, "invalid_media_url", ssrfErr.Code)

	_, cbErr := ProxyVolcAssetArkAction(ctx, VolcAssetProxyRequest{
		Action:  "CreateVisualValidateSession",
		Version: VolcAssetAPIVersion,
		Body:    map[string]any{"CallbackUrl": "https://evil.example/cb"},
	})
	require.NotNil(t, cbErr)
	assert.Equal(t, http.StatusBadRequest, cbErr.StatusCode)
	assert.Equal(t, "callback_url_not_allowed", cbErr.Code)

	// Unknown / smuggled keys rejected by strict per-action allowlist.
	_, unknownErr := ProxyVolcAssetArkAction(ctx, VolcAssetProxyRequest{
		Action:  "GetAsset",
		Version: VolcAssetAPIVersion,
		Body:    map[string]any{"Id": "asset-1", "SmuggledField": "evil"},
	})
	require.NotNil(t, unknownErr)
	assert.Equal(t, http.StatusBadRequest, unknownErr.StatusCode)
	assert.Equal(t, "unsupported_parameter", unknownErr.Code)

	// Client-supplied projectName is stripped and replaced with channel cred.ProjectName,
	// while legitimate fields (Name, Description, GroupType) are preserved.
	_, okErr := ProxyVolcAssetArkAction(ctx, VolcAssetProxyRequest{
		Action:  "CreateAssetGroup",
		Version: VolcAssetAPIVersion,
		Body: map[string]any{
			"name":        "valid-group",
			"description": "valid-desc",
			"group_type":  "AIGC",
			"projectName": "attacker-project",
		},
	})
	require.Nil(t, okErr)
	mu.Lock()
	require.Len(t, recordedBodies, 1)
	assert.Equal(t, "valid-group", recordedBodies[0]["Name"])
	assert.Equal(t, "valid-desc", recordedBodies[0]["Description"])
	assert.Equal(t, "AIGC", recordedBodies[0]["GroupType"])
	assert.Equal(t, "proj-enforced", recordedBodies[0]["ProjectName"])
	_, hasLowerProj := recordedBodies[0]["projectName"]
	assert.False(t, hasLowerProj)
	mu.Unlock()
}

func TestVolcAssetBoundResourceAuthEnforcesPinGroupAndModelLimit(t *testing.T) {
	db := setupVolcAssetTestDB(t)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ResponseMetadata":{"RequestId":"r1"},"Result":{"Status":"Active"}}`))
	}))
	defer upstream.Close()

	volcAssetTestHTTPClient = upstream.Client()
	volcAssetSkipBaseURLSSRFForTest = true

	seedVolcAssetChannel(t, db, 601, "vip", "doubao-seedance-2.5", 100, &model.VolcAssetCredential{
		BaseURL:      upstream.URL + "/api/v3/ark",
		AccessKeyID:  "AK-601",
		SecretKey:    "SK-601",
		DefaultGroup: "grp-def-601",
	})
	seedVolcAssetChannel(t, db, 602, "vip", "doubao-seedance-2.0", 90, &model.VolcAssetCredential{
		BaseURL:      upstream.URL + "/api/v3/ark",
		AccessKeyID:  "AK-602",
		SecretKey:    "SK-602",
		DefaultGroup: "grp-def-602",
	})

	_, err := model.CreateVolcAssetBinding(&model.VolcAssetBinding{
		ResourceType: model.VolcAssetResourceTypeGroup,
		ResourceId:   "grp-bound-601",
		ChannelId:    601,
		UserId:       1,
		Status:       "Active",
	})
	require.NoError(t, err)
	_, err = model.CreateVolcAssetBinding(&model.VolcAssetBinding{
		ResourceType:  model.VolcAssetResourceTypeAsset,
		ResourceId:    "asset-bound-601",
		ChannelId:     601,
		UserId:        1,
		ParentGroupId: "grp-bound-601",
		Status:        "Active",
	})
	require.NoError(t, err)
	bytedTok := "tok-bound-601"
	_, err = model.CreateVolcAssetBinding(&model.VolcAssetBinding{
		ResourceType: model.VolcAssetResourceTypeSession,
		ResourceId:   sha256HexBytes([]byte(bytedTok)),
		ChannelId:    601,
		UserId:       1,
		Status:       "Pending",
	})
	require.NoError(t, err)

	boundRequests := []VolcAssetProxyRequest{
		{Action: "GetAssetGroup", Version: VolcAssetAPIVersion, Body: map[string]any{"Id": "grp-bound-601"}},
		{Action: "UpdateAssetGroup", Version: VolcAssetAPIVersion, Body: map[string]any{"Id": "grp-bound-601", "Name": "renamed"}},
		{Action: "DeleteAssetGroup", Version: VolcAssetAPIVersion, Body: map[string]any{"Id": "grp-bound-601"}},
		{Action: "GetAsset", Version: VolcAssetAPIVersion, Body: map[string]any{"Id": "asset-bound-601"}},
		{Action: "UpdateAsset", Version: VolcAssetAPIVersion, Body: map[string]any{"Id": "asset-bound-601", "Name": "renamed"}},
		{Action: "DeleteAsset", Version: VolcAssetAPIVersion, Body: map[string]any{"Id": "asset-bound-601"}},
		{Action: "GetVisualValidateResult", Version: VolcAssetAPIVersion, Body: map[string]any{"BytedToken": bytedTok}},
	}

	for _, req := range boundRequests {
		// 1. Group mismatch ("default" cannot access "vip" channel 601).
		ctxWrongGroup := newVolcAssetGinContext(1, 10, "default", "default")
		_, gErr := ProxyVolcAssetArkAction(ctxWrongGroup, req)
		require.NotNil(t, gErr, "expected group 403 for %s", req.Action)
		assert.Equal(t, http.StatusForbidden, gErr.StatusCode, req.Action)

		// 2. Token channel pin mismatch (pinned to 602 cannot access 601).
		ctxWrongPin := newVolcAssetGinContext(1, 11, "vip", "vip")
		GetChannelConstraints(ctxWrongPin).AddPin(taskdto.ChannelPin{
			ChannelId: 602,
			Source:    taskdto.PinSourceToken,
			Rank:      taskdto.PinRankToken,
			RetryMode: taskdto.PinRetrySingleAttempt,
		})
		_, pErr := ProxyVolcAssetArkAction(ctxWrongPin, req)
		require.NotNil(t, pErr, "expected pin 403 for %s", req.Action)
		assert.Equal(t, http.StatusForbidden, pErr.StatusCode, req.Action)

		// 3. Token model limit with omitted Model cannot access channel 601 if no allowed model matches.
		ctxWrongModel := newVolcAssetGinContext(1, 12, "vip", "vip")
		common.SetContextKey(ctxWrongModel, constant.ContextKeyTokenModelLimitEnabled, true)
		common.SetContextKey(ctxWrongModel, constant.ContextKeyTokenModelLimit, map[string]bool{"gpt-4o": true})
		_, mErr := ProxyVolcAssetArkAction(ctxWrongModel, req)
		require.NotNil(t, mErr, "expected model limit 403 for %s", req.Action)
		assert.Equal(t, http.StatusForbidden, mErr.StatusCode, req.Action)
	}

	// Matching group + token model limit succeeds for GetAsset.
	ctxAllowed := newVolcAssetGinContext(1, 13, "vip", "vip")
	common.SetContextKey(ctxAllowed, constant.ContextKeyTokenModelLimitEnabled, true)
	common.SetContextKey(ctxAllowed, constant.ContextKeyTokenModelLimit, map[string]bool{"doubao-seedance-2.5": true})
	_, allowErr := ProxyVolcAssetArkAction(ctxAllowed, VolcAssetProxyRequest{
		Action:  "GetAsset",
		Version: VolcAssetAPIVersion,
		Body:    map[string]any{"Id": "asset-bound-601"},
	})
	require.Nil(t, allowErr)

	// Orphan delete on a deleted channel is blocked when conflicting token pin or model limit applies.
	_, err = model.CreateVolcAssetBinding(&model.VolcAssetBinding{
		ResourceType: model.VolcAssetResourceTypeAsset,
		ResourceId:   "asset-orphan-601",
		ChannelId:    9998,
		UserId:       1,
		Status:       "Active",
	})
	require.NoError(t, err)

	ctxOrphanPinned := newVolcAssetGinContext(1, 14, "vip", "vip")
	GetChannelConstraints(ctxOrphanPinned).AddPin(taskdto.ChannelPin{
		ChannelId: 602,
		Source:    taskdto.PinSourceToken,
		Rank:      taskdto.PinRankToken,
		RetryMode: taskdto.PinRetrySingleAttempt,
	})
	_, orphanPinErr := ProxyVolcAssetArkAction(ctxOrphanPinned, VolcAssetProxyRequest{
		Action:  "DeleteAsset",
		Version: VolcAssetAPIVersion,
		Body:    map[string]any{"Id": "asset-orphan-601"},
	})
	require.NotNil(t, orphanPinErr)
	assert.Equal(t, http.StatusForbidden, orphanPinErr.StatusCode)

	ctxOrphanLimited := newVolcAssetGinContext(1, 15, "vip", "vip")
	common.SetContextKey(ctxOrphanLimited, constant.ContextKeyTokenModelLimitEnabled, true)
	common.SetContextKey(ctxOrphanLimited, constant.ContextKeyTokenModelLimit, map[string]bool{"gpt-4o": true})
	_, orphanLimitErr := ProxyVolcAssetArkAction(ctxOrphanLimited, VolcAssetProxyRequest{
		Action:  "DeleteAsset",
		Version: VolcAssetAPIVersion,
		Body:    map[string]any{"Id": "asset-orphan-601"},
	})
	require.NotNil(t, orphanLimitErr)
	assert.Equal(t, http.StatusForbidden, orphanLimitErr.StatusCode)

	// Atomic single-channel & batch deletion cleans VolcAsset credentials and bindings.
	require.NoError(t, (&model.Channel{Id: 601}).Delete())
	_, cred601Err := model.GetVolcAssetCredentialByChannelId(601)
	assert.ErrorIs(t, cred601Err, gorm.ErrRecordNotFound)
	_, bind601Err := model.GetVolcAssetBinding(model.VolcAssetResourceTypeAsset, "asset-bound-601")
	assert.ErrorIs(t, bind601Err, gorm.ErrRecordNotFound)

	_, err = model.CreateVolcAssetBinding(&model.VolcAssetBinding{
		ResourceType: model.VolcAssetResourceTypeAsset,
		ResourceId:   "asset-bound-602",
		ChannelId:    602,
		UserId:       1,
		Status:       "Active",
	})
	require.NoError(t, err)
	deletedBatch, batchErr := model.BatchDeleteChannels([]int{602})
	require.NoError(t, batchErr)
	assert.Equal(t, int64(1), deletedBatch)
	_, cred602Err := model.GetVolcAssetCredentialByChannelId(602)
	assert.ErrorIs(t, cred602Err, gorm.ErrRecordNotFound)
	_, bind602Err := model.GetVolcAssetBinding(model.VolcAssetResourceTypeAsset, "asset-bound-602")
	assert.ErrorIs(t, bind602Err, gorm.ErrRecordNotFound)
}

func TestDisableChannelCascadeMultiLineSingleKeyAndCRLFMultiKey(t *testing.T) {
	db := setupVolcAssetTestDB(t)

	tag := "vertex-multiline"
	multiLineCred := "{\n  \"type\": \"service_account\",\n  \"project_id\": \"demo-1\"\n}"
	otherMultiLineCred := "{\n  \"type\": \"service_account\",\n  \"project_id\": \"demo-2\"\n}"

	chSrc := seedVolcAssetChannel(t, db, 701, "default", "gemini-2.5-pro", 100, nil)
	chSame := seedVolcAssetChannel(t, db, 702, "default", "gemini-2.5-flash", 90, nil)
	chDiff := seedVolcAssetChannel(t, db, 703, "default", "gemini-2.0-flash", 80, nil)
	require.NoError(t, db.Model(&model.Channel{}).Where("id IN ?", []int{chSrc.Id, chSame.Id}).Updates(map[string]any{"tag": tag, "key": multiLineCred}).Error)
	require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", chDiff.Id).Updates(map[string]any{"tag": tag, "key": otherMultiLineCred}).Error)
	model.InitChannelCache()

	DisableChannel(types.ChannelError{
		ChannelId:   chSrc.Id,
		ChannelName: chSrc.Name,
		AutoBan:     true,
	}, "HTTP/1.1 401 authentication_error")

	reloadedSame, err := model.GetChannelById(chSame.Id, false)
	require.NoError(t, err)
	assert.Equal(t, common.ChannelStatusAutoDisabled, reloadedSame.Status)

	reloadedDiff, err := model.GetChannelById(chDiff.Id, false)
	require.NoError(t, err)
	assert.Equal(t, common.ChannelStatusEnabled, reloadedDiff.Status)

	// CRLF and space-padded multi-key siblings must cascade-disable the matching key index.
	crlfTag := "crlf-multi"
	weight := uint(100)
	priority := int64(100)
	autoBan := 1
	mkSrc := &model.Channel{
		Id:       710,
		Type:     constant.ChannelTypeOpenAI,
		Key:      "sk-crlf-bad\nsk-crlf-good",
		Status:   common.ChannelStatusEnabled,
		Name:     "mk-crlf-src",
		Models:   "gpt-5",
		Group:    "default",
		Tag:      &crlfTag,
		Priority: &priority,
		Weight:   &weight,
		AutoBan:  &autoBan,
		ChannelInfo: model.ChannelInfo{
			IsMultiKey:   true,
			MultiKeySize: 2,
		},
	}
	mkCRLF := &model.Channel{
		Id:       711,
		Type:     constant.ChannelTypeOpenAI,
		Key:      "sk-crlf-bad\r\nsk-crlf-other\r\n",
		Status:   common.ChannelStatusEnabled,
		Name:     "mk-crlf-sibling",
		Models:   "claude-opus-4.8",
		Group:    "default",
		Tag:      &crlfTag,
		Priority: &priority,
		Weight:   &weight,
		AutoBan:  &autoBan,
		ChannelInfo: model.ChannelInfo{
			IsMultiKey:   true,
			MultiKeySize: 2,
		},
	}
	mkPadded := &model.Channel{
		Id:       712,
		Type:     constant.ChannelTypeOpenAI,
		Key:      "  sk-crlf-bad  \nsk-crlf-other-2",
		Status:   common.ChannelStatusEnabled,
		Name:     "mk-padded-sibling",
		Models:   "gemini-2.5-pro",
		Group:    "default",
		Tag:      &crlfTag,
		Priority: &priority,
		Weight:   &weight,
		AutoBan:  &autoBan,
		ChannelInfo: model.ChannelInfo{
			IsMultiKey:   true,
			MultiKeySize: 2,
		},
	}
	require.NoError(t, db.Create(mkSrc).Error)
	require.NoError(t, db.Create(mkCRLF).Error)
	require.NoError(t, db.Create(mkPadded).Error)
	model.InitChannelCache()

	DisableChannel(types.ChannelError{
		ChannelId:   mkSrc.Id,
		ChannelName: mkSrc.Name,
		UsingKey:    "sk-crlf-bad",
		AutoBan:     true,
	}, "status code: 402 insufficient_balance")

	reloadedCRLF, err := model.GetChannelById(mkCRLF.Id, false)
	require.NoError(t, err)
	assert.Equal(t, common.ChannelStatusEnabled, reloadedCRLF.Status)
	assert.Equal(t, common.ChannelStatusAutoDisabled, reloadedCRLF.ChannelInfo.MultiKeyStatusList[0])

	reloadedPadded, err := model.GetChannelById(mkPadded.Id, false)
	require.NoError(t, err)
	assert.Equal(t, common.ChannelStatusEnabled, reloadedPadded.Status)
	assert.Equal(t, common.ChannelStatusAutoDisabled, reloadedPadded.ChannelInfo.MultiKeyStatusList[0])
}

func TestVolcAssetCredentialCacheMultiKeyReenableListAuthAndUXErgonomics(t *testing.T) {
	db := setupVolcAssetTestDB(t)

	// 1. Contract #1: HasVolcAssetCredentialForChannel cache, invalidation, and fail-closed on DB error.
	model.InvalidateVolcAssetCredentialCache()
	hasZero, err := model.HasVolcAssetCredentialForChannel(0)
	require.NoError(t, err)
	assert.False(t, hasZero)

	var mu sync.Mutex
	var recordedCalls []struct {
		Action string
		Body   map[string]any
		Host   string
	}
	makeUpstream := func(label string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			action := r.URL.Query().Get("Action")
			raw, _ := io.ReadAll(r.Body)
			body := map[string]any{}
			if len(raw) > 0 {
				_ = common.Unmarshal(raw, &body)
			}
			mu.Lock()
			recordedCalls = append(recordedCalls, struct {
				Action string
				Body   map[string]any
				Host   string
			}{Action: action, Body: body, Host: label})
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			switch action {
			case "CreateAsset":
				_, _ = w.Write([]byte(`{"ResponseMetadata":{"RequestId":"r1"},"Result":{"Id":"asset-created-ux","Status":"Active"}}`))
			case "UpdateAsset":
				_, _ = w.Write([]byte(`{"ResponseMetadata":{"RequestId":"r2"},"Result":{"Id":"asset-u1-move"}}`))
			default:
				_, _ = w.Write([]byte(`{"ResponseMetadata":{"RequestId":"r0"},"Result":{"Items":[]}}`))
			}
		}))
	}
	srvNoDef := makeUpstream("no-default")
	defer srvNoDef.Close()
	srvWithDef := makeUpstream("with-default")
	defer srvWithDef.Close()

	volcAssetTestHTTPClient = srvWithDef.Client()
	volcAssetSkipBaseURLSSRFForTest = true

	// Higher-priority channel 801 has NO DefaultGroup; lower-priority 802 HAS DefaultGroup; 803 is vip-only.
	seedVolcAssetChannel(t, db, 801, "default", "doubao-seedance-2.5", 200, &model.VolcAssetCredential{
		BaseURL:      srvNoDef.URL + "/api/v3/ark",
		AccessKeyID:  "AK-801",
		SecretKey:    "SK-801",
		ProjectName:  "proj-801",
		DefaultGroup: "",
	})
	seedVolcAssetChannel(t, db, 802, "default", "doubao-seedance-2.5", 100, &model.VolcAssetCredential{
		BaseURL:      srvWithDef.URL + "/api/v3/ark",
		AccessKeyID:  "AK-802",
		SecretKey:    "SK-802",
		ProjectName:  "proj-802",
		DefaultGroup: "grp-def-802",
	})
	seedVolcAssetChannel(t, db, 803, "vip", "doubao-seedance-2.0", 100, &model.VolcAssetCredential{
		BaseURL:      srvWithDef.URL + "/api/v3/ark",
		AccessKeyID:  "AK-803",
		SecretKey:    "SK-803",
		DefaultGroup: "grp-def-803",
	})
	seedVolcAssetChannel(t, db, 804, "default", "doubao-seedance-2.5", 50, nil)

	has801, err := model.HasVolcAssetCredentialForChannel(801)
	require.NoError(t, err)
	assert.True(t, has801)
	has804, err := model.HasVolcAssetCredentialForChannel(804)
	require.NoError(t, err)
	assert.False(t, has804)

	// Delete credential invalidates cache immediately.
	require.NoError(t, model.DeleteVolcAssetCredentialByChannelId(803))
	has803, err := model.HasVolcAssetCredentialForChannel(803)
	require.NoError(t, err)
	assert.False(t, has803)
	// Re-insert 803 invalidates cache back to true.
	_, err = model.UpsertVolcAssetCredential(&model.VolcAssetCredential{
		ChannelId:    803,
		BaseURL:      srvWithDef.URL + "/api/v3/ark",
		AccessKeyID:  "AK-803",
		SecretKey:    "SK-803",
		DefaultGroup: "grp-def-803",
	})
	require.NoError(t, err)
	has803, err = model.HasVolcAssetCredentialForChannel(803)
	require.NoError(t, err)
	assert.True(t, has803)

	// 2. P2-18: UpdateChannelStatus persists single-key re-enable on a still-enabled multi-key channel.
	for _, cacheEnabled := range []bool{true, false} {
		t.Run(fmt.Sprintf("multikey_reenable_cache=%t", cacheEnabled), func(t *testing.T) {
			common.MemoryCacheEnabled = cacheEnabled
			chID := 810
			if !cacheEnabled {
				chID = 811
			}
			priority := int64(100)
			weight := uint(100)
			mk := &model.Channel{
				Id:       chID,
				Type:     constant.ChannelTypeOpenAI,
				Key:      "sk-mk-a\nsk-mk-b",
				Status:   common.ChannelStatusEnabled,
				Name:     fmt.Sprintf("mk-reenable-%d", chID),
				Models:   "gpt-5",
				Group:    "default",
				Priority: &priority,
				Weight:   &weight,
				ChannelInfo: model.ChannelInfo{
					IsMultiKey:   true,
					MultiKeySize: 2,
				},
			}
			require.NoError(t, db.Create(mk).Error)
			model.InitChannelCache()

			require.True(t, model.UpdateChannelStatus(chID, "sk-mk-a", common.ChannelStatusAutoDisabled, "quota"))
			afterDisable, err := model.GetChannelById(chID, false)
			require.NoError(t, err)
			assert.Equal(t, common.ChannelStatusEnabled, afterDisable.Status)
			assert.Equal(t, common.ChannelStatusAutoDisabled, afterDisable.ChannelInfo.MultiKeyStatusList[0])

			// Re-enable sk-mk-a while channel.Status is already Enabled -> MUST persist channel_info to DB!
			require.True(t, model.UpdateChannelStatus(chID, "sk-mk-a", common.ChannelStatusEnabled, "test ok"))
			afterReenable, err := model.GetChannelById(chID, false)
			require.NoError(t, err)
			assert.Equal(t, common.ChannelStatusEnabled, afterReenable.Status)
			_, stillDisabled := afterReenable.ChannelInfo.MultiKeyStatusList[0]
			assert.False(t, stillDisabled, "re-enabled key must be persisted in DB")
			model.InitChannelCache()
			if cacheEnabled {
				cached, err := model.CacheGetChannel(chID)
				require.NoError(t, err)
				_, stillDisabledCached := cached.ChannelInfo.MultiKeyStatusList[0]
				assert.False(t, stillDisabledCached)
			}
		})
	}
	common.MemoryCacheEnabled = true
	model.InitChannelCache()

	// 3. UX-P2: CreateAsset with GroupId="default" prefers channel 802 (has DefaultGroup) over higher-priority 801 (empty DefaultGroup).
	ctxDefault := newVolcAssetGinContext(1, 30, "default", "default")
	_, createErr := ProxyVolcAssetArkAction(ctxDefault, VolcAssetProxyRequest{
		Action:  "CreateAsset",
		Version: VolcAssetAPIVersion,
		Body: map[string]any{
			"GroupId": "default",
			"URL":     "https://93.184.216.34/hero.png",
			"Name":    "hero-face",
		},
	})
	require.Nil(t, createErr)
	mu.Lock()
	require.NotEmpty(t, recordedCalls)
	assert.Equal(t, "with-default", recordedCalls[len(recordedCalls)-1].Host)
	assert.Equal(t, "grp-def-802", recordedCalls[len(recordedCalls)-1].Body["GroupId"])
	mu.Unlock()

	// 4. UX-P2: UpdateAsset resolves GroupId="default" to cred.DefaultGroup.
	_, err = model.CreateVolcAssetBinding(&model.VolcAssetBinding{
		ResourceType:  model.VolcAssetResourceTypeAsset,
		ResourceId:    "asset-u1-move",
		ChannelId:     802,
		UserId:        1,
		TokenId:       30,
		ParentGroupId: "grp-custom-1",
		Name:          "AlphaPortrait",
		Status:        "Active",
	})
	require.NoError(t, err)
	_, updDefErr := ProxyVolcAssetArkAction(ctxDefault, VolcAssetProxyRequest{
		Action:  "UpdateAsset",
		Version: VolcAssetAPIVersion,
		Body:    map[string]any{"Id": "asset-u1-move", "GroupId": "default"},
	})
	require.Nil(t, updDefErr)
	mu.Lock()
	assert.Equal(t, "grp-def-802", recordedCalls[len(recordedCalls)-1].Body["GroupId"])
	mu.Unlock()
	moved, err := model.GetVolcAssetBinding(model.VolcAssetResourceTypeAsset, "asset-u1-move")
	require.NoError(t, err)
	assert.Equal(t, "grp-def-802", moved.ParentGroupId)

	// 5. P2-19: Strict string type validation in normalizeVolcAssetBodyKeys & Filter.
	for _, tc := range []struct {
		name   string
		action string
		body   map[string]any
	}{
		{"numeric Id", "GetAsset", map[string]any{"Id": float64(123)}},
		{"array CallbackURL", "CreateVisualValidateSession", map[string]any{"CallbackURL": []any{"https://evil.example"}}},
		{"object URL", "CreateAsset", map[string]any{"URL": map[string]any{"href": "https://93.184.216.34/a.png"}}},
		{"bool NextToken", "ListAssets", map[string]any{"NextToken": true}},
		{"numeric Filter.NameContains", "ListAssets", map[string]any{"Filter": map[string]any{"NameContains": float64(42)}}},
		{"string Filter.AssetIds", "ListAssets", map[string]any{"Filter": map[string]any{"AssetIds": "not-an-array"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, typeErr := ProxyVolcAssetArkAction(ctxDefault, VolcAssetProxyRequest{
				Action:  tc.action,
				Version: VolcAssetAPIVersion,
				Body:    tc.body,
			})
			require.NotNil(t, typeErr)
			assert.Equal(t, http.StatusBadRequest, typeErr.StatusCode)
			assert.Equal(t, "invalid_parameter", typeErr.Code)
		})
	}

	// 6. P2-19 + UX-P2: ListAssets / ListAssetGroups enforce UsingGroup, PinSourceToken, TokenModelLimit, req.Model,
	// plus NextToken/MaxResults pagination and Filter.NameContains / AssetIds / GroupTypes.
	_, err = model.CreateVolcAssetBinding(&model.VolcAssetBinding{
		ResourceType:  model.VolcAssetResourceTypeAsset,
		ResourceId:    "asset-vip-803",
		ChannelId:     803,
		UserId:        1,
		TokenId:       31,
		ParentGroupId: "grp-def-803",
		Name:          "VipOnlyPortrait",
		Status:        "Active",
	})
	require.NoError(t, err)
	_, err = model.CreateVolcAssetBinding(&model.VolcAssetBinding{
		ResourceType: model.VolcAssetResourceTypeGroup,
		ResourceId:   "grp-vip-803",
		ChannelId:    803,
		UserId:       1,
		TokenId:      31,
		Name:         "VipGroup",
		Status:       "Active",
	})
	require.NoError(t, err)
	_, err = model.CreateVolcAssetBinding(&model.VolcAssetBinding{
		ResourceType: model.VolcAssetResourceTypeGroup,
		ResourceId:   "grp-def-user",
		ChannelId:    802,
		UserId:       1,
		TokenId:      30,
		Name:         "DefaultUserGroup",
		Status:       "Active",
	})
	require.NoError(t, err)

	// Default group caller must NOT see vip channel 803 assets or groups.
	listDefBytes, listDefErr := ProxyVolcAssetArkAction(ctxDefault, VolcAssetProxyRequest{
		Action:  "ListAssets",
		Version: VolcAssetAPIVersion,
		Body:    map[string]any{"MaxResults": 1},
	})
	require.Nil(t, listDefErr)
	assert.NotContains(t, string(listDefBytes), "asset-vip-803")
	var page1 struct {
		Result struct {
			TotalCount int64            `json:"TotalCount"`
			PageSize   int              `json:"PageSize"`
			NextToken  string           `json:"NextToken"`
			Items      []map[string]any `json:"Items"`
		} `json:"Result"`
	}
	require.NoError(t, common.Unmarshal(listDefBytes, &page1))
	assert.Equal(t, int64(2), page1.Result.TotalCount)
	assert.Equal(t, 1, page1.Result.PageSize)
	assert.Equal(t, "2", page1.Result.NextToken)
	require.Len(t, page1.Result.Items, 1)

	// NextToken fetches page 2 cleanly.
	listPage2Bytes, listPage2Err := ProxyVolcAssetArkAction(ctxDefault, VolcAssetProxyRequest{
		Action:  "ListAssets",
		Version: VolcAssetAPIVersion,
		Body:    map[string]any{"MaxResults": 1, "NextToken": page1.Result.NextToken},
	})
	require.Nil(t, listPage2Err)
	var page2 struct {
		Result struct {
			PageNumber int              `json:"PageNumber"`
			NextToken  string           `json:"NextToken"`
			Items      []map[string]any `json:"Items"`
		} `json:"Result"`
	}
	require.NoError(t, common.Unmarshal(listPage2Bytes, &page2))
	assert.Equal(t, 2, page2.Result.PageNumber)
	assert.Empty(t, page2.Result.NextToken)
	require.Len(t, page2.Result.Items, 1)
	assert.NotEqual(t, page1.Result.Items[0]["Id"], page2.Result.Items[0]["Id"])

	// Filter.NameContains + Filter.AssetIds + Filter.GroupTypes.
	listFilterBytes, listFilterErr := ProxyVolcAssetArkAction(ctxDefault, VolcAssetProxyRequest{
		Action:  "ListAssets",
		Version: VolcAssetAPIVersion,
		Body: map[string]any{
			"Filter": map[string]any{
				"NameContains": "alpha",
				"AssetIds":     []any{"asset-u1-move", "asset-created-ux"},
			},
		},
	})
	require.Nil(t, listFilterErr)
	assert.Contains(t, string(listFilterBytes), "asset-u1-move")
	assert.NotContains(t, string(listFilterBytes), "asset-created-ux")

	listGrpBytes, listGrpErr := ProxyVolcAssetArkAction(ctxDefault, VolcAssetProxyRequest{
		Action:  "ListAssetGroups",
		Version: VolcAssetAPIVersion,
		Body:    map[string]any{"Filter": map[string]any{"GroupTypes": []any{"AIGC"}}},
	})
	require.Nil(t, listGrpErr)
	assert.Contains(t, string(listGrpBytes), "grp-def-user")
	assert.NotContains(t, string(listGrpBytes), "grp-vip-803")

	// PinSourceToken to accessible channel 801 hides bindings on 802.
	ctxPin801 := newVolcAssetGinContext(1, 32, "default", "default")
	GetChannelConstraints(ctxPin801).AddPin(taskdto.ChannelPin{
		ChannelId: 801,
		Source:    taskdto.PinSourceToken,
		Rank:      taskdto.PinRankToken,
		RetryMode: taskdto.PinRetrySingleAttempt,
	})
	listPin801, listPin801Err := ProxyVolcAssetArkAction(ctxPin801, VolcAssetProxyRequest{
		Action:  "ListAssets",
		Version: VolcAssetAPIVersion,
		Body:    map[string]any{},
	})
	require.Nil(t, listPin801Err)
	assert.NotContains(t, string(listPin801), "asset-u1-move")

	// PinSourceToken to inaccessible vip channel 803 from default group returns 403.
	ctxPin803Denied := newVolcAssetGinContext(1, 33, "default", "default")
	GetChannelConstraints(ctxPin803Denied).AddPin(taskdto.ChannelPin{
		ChannelId: 803,
		Source:    taskdto.PinSourceToken,
		Rank:      taskdto.PinRankToken,
		RetryMode: taskdto.PinRetrySingleAttempt,
	})
	_, listPin803Err := ProxyVolcAssetArkAction(ctxPin803Denied, VolcAssetProxyRequest{
		Action:  "ListAssets",
		Version: VolcAssetAPIVersion,
		Body:    map[string]any{},
	})
	require.NotNil(t, listPin803Err)
	assert.Equal(t, http.StatusForbidden, listPin803Err.StatusCode)

	// 7. P2-19: checkOrphanVolcAssetDeleteAllowed allows permitted req.Model OR creating token (binding.TokenId == tokenId).
	for _, id := range []string{"asset-orphan-own-tok", "asset-orphan-by-model"} {
		_, err = model.CreateVolcAssetBinding(&model.VolcAssetBinding{
			ResourceType: model.VolcAssetResourceTypeAsset,
			ResourceId:   id,
			ChannelId:    9997,
			UserId:       1,
			TokenId:      77,
			Status:       "Active",
		})
		require.NoError(t, err)
	}

	// Same creating token (77) with limitEnabled can clean up its own orphan without specifying Model.
	ctxOwnTok := newVolcAssetGinContext(1, 77, "default", "default")
	common.SetContextKey(ctxOwnTok, constant.ContextKeyTokenModelLimitEnabled, true)
	common.SetContextKey(ctxOwnTok, constant.ContextKeyTokenModelLimit, map[string]bool{"doubao-seedance-2.5": true})
	_, ownDelErr := ProxyVolcAssetArkAction(ctxOwnTok, VolcAssetProxyRequest{
		Action:  "DeleteAsset",
		Version: VolcAssetAPIVersion,
		Body:    map[string]any{"Id": "asset-orphan-own-tok"},
	})
	require.Nil(t, ownDelErr)

	// Different token (88) with limitEnabled MUST NOT bypass orphan deletion restrictions via caller-supplied req.Model.
	ctxOtherTok := newVolcAssetGinContext(1, 88, "default", "default")
	common.SetContextKey(ctxOtherTok, constant.ContextKeyTokenModelLimitEnabled, true)
	common.SetContextKey(ctxOtherTok, constant.ContextKeyTokenModelLimit, map[string]bool{"doubao-seedance-2.5": true})
	_, modelDelErr := ProxyVolcAssetArkAction(ctxOtherTok, VolcAssetProxyRequest{
		Action:  "DeleteAsset",
		Version: VolcAssetAPIVersion,
		Model:   "doubao-seedance-2.5",
		Body:    map[string]any{"Id": "asset-orphan-by-model"},
	})
	require.NotNil(t, modelDelErr)
	assert.Equal(t, http.StatusForbidden, modelDelErr.StatusCode)
	assert.Equal(t, "token_model_forbidden", modelDelErr.Code)

	// 8. UX-P2: TestVolcAssetCredential applies override ProjectName/DefaultGroup/ProviderFlavor even when reusing stored AK/SK/BaseURL.
	beforeTestCalls := len(recordedCalls)
	testRes, testErr := TestVolcAssetCredential(context.Background(), 802, &VolcAssetCredentialTestOverride{
		ProjectName:    "override-project-name",
		DefaultGroup:   "override-group",
		ProviderFlavor: model.VolcAssetProviderFlavorShanhai,
	})
	require.NoError(t, testErr)
	assert.True(t, testRes.OK)
	mu.Lock()
	require.Greater(t, len(recordedCalls), beforeTestCalls)
	assert.Equal(t, "override-project-name", recordedCalls[len(recordedCalls)-1].Body["ProjectName"])
	mu.Unlock()

	// Invalid provider flavor override is rejected even when reusing stored credentials.
	_, badFlavorErr := TestVolcAssetCredential(context.Background(), 802, &VolcAssetCredentialTestOverride{
		ProviderFlavor: "invalid-flavor",
	})
	assert.ErrorIs(t, badFlavorErr, ErrVolcAssetInvalidProviderFlavor)

	// 9. Contract #1 fail-closed: dropping volc_asset_credentials causes HasVolcAssetCredentialForChannel to return (false, err).
	model.InvalidateVolcAssetCredentialCache()
	require.NoError(t, db.Migrator().DropTable(&model.VolcAssetCredential{}))
	hasAfterDrop, dropErr := model.HasVolcAssetCredentialForChannel(801)
	assert.False(t, hasAfterDrop)
	assert.Error(t, dropErr)
}

func TestVolcAssetListDefaultGroupFilterPaginationOverflowEscapeAndUpdateStrip(t *testing.T) {
	db := setupVolcAssetTestDB(t)

	var lastAction string
	var lastBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastAction = r.URL.Query().Get("Action")
		raw, _ := io.ReadAll(r.Body)
		lastBody = map[string]any{}
		_ = common.Unmarshal(raw, &lastBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ResponseMetadata":{"RequestId":"req-ok","Action":"` + lastAction + `","Version":"2024-01-01","Service":"ark","Region":"cn-beijing"},"Result":{"Id":"ok"}}`))
	}))
	t.Cleanup(srv.Close)

	origClient := volcAssetTestHTTPClient
	origSkip := volcAssetSkipBaseURLSSRFForTest
	volcAssetTestHTTPClient = srv.Client()
	volcAssetSkipBaseURLSSRFForTest = true
	t.Cleanup(func() {
		volcAssetTestHTTPClient = origClient
		volcAssetSkipBaseURLSSRFForTest = origSkip
	})

	seedVolcAssetChannel(t, db, 910, "default", "doubao-seedance-2.0", 100, &model.VolcAssetCredential{
		BaseURL:      srv.URL,
		AccessKeyID:  "AK910",
		SecretKey:    "SK910",
		DefaultGroup: "grp-shared-910",
	})
	// Channel 911 has empty DefaultGroup -> falls back to "default".
	seedVolcAssetChannel(t, db, 911, "default", "doubao-seedance-2.0", 90, &model.VolcAssetCredential{
		BaseURL:     srv.URL,
		AccessKeyID: "AK911",
		SecretKey:   "SK911",
	})

	for _, b := range []*model.VolcAssetBinding{
		{ResourceType: model.VolcAssetResourceTypeAsset, ResourceId: "asset-def-910", ChannelId: 910, UserId: 1, ParentGroupId: "grp-shared-910", Name: "hero_100%!a\\b", Status: "Active"},
		{ResourceType: model.VolcAssetResourceTypeAsset, ResourceId: "asset-custom-910", ChannelId: 910, UserId: 1, ParentGroupId: "grp-custom-910", Name: "heroX1000X!aXb", Status: "Active"},
		{ResourceType: model.VolcAssetResourceTypeAsset, ResourceId: "asset-def-911", ChannelId: 911, UserId: 1, ParentGroupId: "default", Name: "plain", Status: "Active"},
		{ResourceType: model.VolcAssetResourceTypeGroup, ResourceId: "grp-shared-910", ChannelId: 910, UserId: 1, Name: "SharedGroup", Status: "Active"},
		{ResourceType: model.VolcAssetResourceTypeGroup, ResourceId: "grp-custom-910", ChannelId: 910, UserId: 1, Name: "CustomGroup", Status: "Active"},
	} {
		_, err := model.CreateVolcAssetBinding(b)
		require.NoError(t, err)
	}

	ctx := newVolcAssetGinContext(1, 50, "default", "default")

	// 1. GroupId: "default", Filter.GroupId: "default", and Filter.GroupIds: ["default"] filter to each channel's resolved default group.
	for _, body := range []map[string]any{
		{"GroupId": "default"},
		{"Filter": map[string]any{"GroupId": "default"}},
		{"Filter": map[string]any{"GroupIds": []any{"default"}}},
	} {
		respBytes, listErr := ProxyVolcAssetArkAction(ctx, VolcAssetProxyRequest{
			Action:  "ListAssets",
			Version: VolcAssetAPIVersion,
			Body:    body,
		})
		require.Nil(t, listErr)
		s := string(respBytes)
		assert.Contains(t, s, "asset-def-910")
		assert.Contains(t, s, "asset-def-911")
		assert.NotContains(t, s, "asset-custom-910")
	}

	grpBytes, grpErr := ProxyVolcAssetArkAction(ctx, VolcAssetProxyRequest{
		Action:  "ListAssetGroups",
		Version: VolcAssetAPIVersion,
		Body:    map[string]any{"Filter": map[string]any{"GroupIds": []any{"default"}}},
	})
	require.Nil(t, grpErr)
	assert.Contains(t, string(grpBytes), "grp-shared-910")
	assert.NotContains(t, string(grpBytes), "grp-custom-910")

	// 2. Filter.NameContains escapes !, \, %, and _ literally (no wildcard match on "heroX1000X!aXb").
	for _, needle := range []string{`100%`, `hero_100`, `a\b`, `%!a`} {
		likeBytes, likeErr := ProxyVolcAssetArkAction(ctx, VolcAssetProxyRequest{
			Action:  "ListAssets",
			Version: VolcAssetAPIVersion,
			Body:    map[string]any{"Filter": map[string]any{"NameContains": needle}},
		})
		require.Nil(t, likeErr, needle)
		assert.Contains(t, string(likeBytes), "asset-def-910", needle)
		assert.NotContains(t, string(likeBytes), "asset-custom-910", needle)
	}

	// 3. Strict integer validation & pagination overflow rejection (400 instead of negative SQL OFFSET 500).
	for _, badBody := range []map[string]any{
		{"PageNumber": "2"},
		{"PageNumber": float64(1.5)},
		{"PageNumber": float64(0)},
		{"PageNumber": float64(-3)},
		{"PageNumber": float64(1_000_001)},
		{"PageSize": "10"},
		{"PageSize": float64(0)},
		{"MaxResults": float64(2.25)},
		{"NextToken": "not-an-int"},
		{"NextToken": "0"},
		{"NextToken": "-5"},
		{"NextToken": "1000001"},
		{"NextToken": "9223372036854775807"},
	} {
		_, badErr := ProxyVolcAssetArkAction(ctx, VolcAssetProxyRequest{
			Action:  "ListAssets",
			Version: VolcAssetAPIVersion,
			Body:    badBody,
		})
		require.NotNil(t, badErr, "%v", badBody)
		assert.Equal(t, http.StatusBadRequest, badErr.StatusCode, "%v", badBody)
		assert.Equal(t, "invalid_parameter", badErr.Code, "%v", badBody)
	}

	// 4. UpdateAsset strips whitespace-only GroupId instead of forwarding blank GroupId upstream.
	_, updErr := ProxyVolcAssetArkAction(ctx, VolcAssetProxyRequest{
		Action:  "UpdateAsset",
		Version: VolcAssetAPIVersion,
		Body: map[string]any{
			"Id":      "asset-def-910",
			"Name":    "RenamedHero",
			"GroupId": "   \t  ",
		},
	})
	require.Nil(t, updErr)
	assert.Equal(t, "UpdateAsset", lastAction)
	_, sentGroupID := lastBody["GroupId"]
	assert.False(t, sentGroupID, "whitespace-only GroupId must be stripped before upstream call")

	// 5. P2-6: Deleting a channel's VolcAssetCredential makes existing bindings orphan-deletable.
	require.NoError(t, model.DeleteVolcAssetCredentialByChannelId(910))
	ctxOrphan := newVolcAssetGinContext(1, 50, "default", "default")
	_, delAssetErr := ProxyVolcAssetArkAction(ctxOrphan, VolcAssetProxyRequest{
		Action:  "DeleteAsset",
		Version: VolcAssetAPIVersion,
		Body:    map[string]any{"Id": "asset-def-910"},
	})
	require.Nil(t, delAssetErr)
	_, err := model.GetVolcAssetBinding(model.VolcAssetResourceTypeAsset, "asset-def-910")
	assert.ErrorIs(t, err, gorm.ErrRecordNotFound)

	_, delGrpErr := ProxyVolcAssetArkAction(ctxOrphan, VolcAssetProxyRequest{
		Action:  "DeleteAssetGroup",
		Version: VolcAssetAPIVersion,
		Body:    map[string]any{"Id": "grp-custom-910"},
	})
	require.Nil(t, delGrpErr)
	_, err = model.GetVolcAssetBinding(model.VolcAssetResourceTypeGroup, "grp-custom-910")
	assert.ErrorIs(t, err, gorm.ErrRecordNotFound)
}

func TestVolcAssetOrphanCleanupAtomic(t *testing.T) {
	db := setupVolcAssetTestDB(t)
	ctx := newVolcAssetGinContext(1, 11, "default", "default")
	req := VolcAssetProxyRequest{Action: "DeleteAssetGroup", Version: VolcAssetAPIVersion, Body: map[string]any{"Id": "old-group"}}
	for _, b := range []model.VolcAssetBinding{
		{ResourceType: "group", ResourceId: "old-group", UserId: 1, ChannelId: 888, TokenId: 11},
		{ResourceType: "asset", ResourceId: "child", ParentGroupId: "old-group", UserId: 1, ChannelId: 888, TokenId: 11},
		{ResourceType: "asset", ResourceId: "other", ParentGroupId: "old-group", UserId: 2, ChannelId: 888},
		{ResourceType: "asset", ResourceId: "other-channel", ParentGroupId: "old-group", UserId: 1, ChannelId: 777},
	} {
		_, err := model.CreateVolcAssetBinding(&b)
		require.NoError(t, err)
	}
	_, denied := ProxyVolcAssetArkAction(newVolcAssetGinContext(2, 22, "default", "default"), req)
	require.NotNil(t, denied)
	assert.Equal(t, 403, denied.StatusCode)
	deletes := 0
	require.NoError(t, db.Callback().Delete().Before("gorm:delete").Register("test:fail_cleanup", func(tx *gorm.DB) {
		deletes++
		if deletes == 2 {
			tx.AddError(fmt.Errorf("private-db-marker"))
		}
	}))
	_, failure := ProxyVolcAssetArkAction(ctx, req)
	require.NotNil(t, failure)
	assert.Equal(t, 503, failure.StatusCode)
	assert.Equal(t, "asset_cleanup_failed", failure.Code)
	assert.NotEmpty(t, failure.Message)
	assert.NotContains(t, failure.Message, "private-db-marker")
	original, err := model.GetVolcAssetBinding("group", "old-group")
	require.NoError(t, err)
	_, err = model.GetVolcAssetBinding("asset", "child")
	require.NoError(t, err)
	_, failure = ProxyVolcAssetArkAction(ctx, req)
	require.Nil(t, failure)
	_, err = model.GetVolcAssetBinding("group", "old-group")
	assert.ErrorIs(t, err, gorm.ErrRecordNotFound)
	_, err = model.GetVolcAssetBinding("asset", "child")
	assert.ErrorIs(t, err, gorm.ErrRecordNotFound)
	replacement, err := model.CreateVolcAssetBinding(&model.VolcAssetBinding{
		ResourceType: "group", ResourceId: "old-group", UserId: 1, ChannelId: 888, TokenId: 11,
	})
	require.NoError(t, err)
	assert.ErrorIs(t, model.DeleteOwnedVolcAsset(original, false), model.ErrVolcAssetOwnershipConflict)
	seedVolcAssetChannel(t, db, 888, "default", "doubao-seedance-2.5", 100, &model.VolcAssetCredential{
		BaseURL: "https://example.org/api/v3/ark", AccessKeyID: "test-id", SecretKey: "test-secret",
	})
	assert.ErrorIs(t, model.DeleteOwnedVolcAsset(replacement, true), model.ErrVolcAssetChannelPresent)
	current, err := model.GetVolcAssetBinding("group", "old-group")
	require.NoError(t, err)
	assert.Equal(t, replacement.Id, current.Id)

	for _, id := range []string{"other", "other-channel"} {
		_, err := model.GetVolcAssetBinding("asset", id)
		require.NoError(t, err)
	}

	legacy, err := model.GetVolcAssetBinding("asset", "other-channel")
	require.NoError(t, err)
	require.NoError(t, db.Model(legacy).Update("token_id", nil).Error)
	require.NoError(t, model.DeleteOwnedVolcAsset(legacy, true))
}

func TestVolcAssetDeleteRequiresUpstreamConfirmation(t *testing.T) {
	db := setupVolcAssetTestDB(t)
	type reply struct {
		status int
		body   string
	}
	type attempt struct {
		reply
		id string
	}
	var pending atomic.Pointer[attempt]
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		response := pending.Swap(nil)
		if response == nil {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		var request struct {
			ID string `json:"Id"`
		}
		if !assert.NoError(t, common.DecodeJson(r.Body, &request)) || !assert.NotEmpty(t, request.ID) {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		assert.Equal(t, response.id, request.ID, "deletion must target the authorized resource")
		w.WriteHeader(response.status)
		_, _ = io.WriteString(w, strings.ReplaceAll(response.body, "$action", r.URL.Query().Get("Action")))
	}))
	t.Cleanup(srv.Close)
	volcAssetTestHTTPClient = srv.Client()
	volcAssetSkipBaseURLSSRFForTest = true
	seedVolcAssetChannel(t, db, 999, "default", "doubao-seedance-2.5", 100, &model.VolcAssetCredential{BaseURL: srv.URL, AccessKeyID: "test-id", SecretKey: "test-secret"})
	for _, action := range []string{"DeleteAsset", "DeleteAssetGroup"} {
		for i, tc := range []struct {
			name     string
			response reply
			deleted  bool
		}{
			{"html", reply{200, "<html>ok</html>"}, false},
			{"missing envelope", reply{200, "{}"}, false},
			{"gateway 404", reply{404, "route not found"}, false},
			{"gateway 502", reply{502, "endpoint not found"}, false},
			{"service missing", reply{404, `{"ResponseMetadata":{"Error":{"Code":"ServiceNotFound"}}}`}, false},
			{"conflicting HTTP failure", reply{502, `{"ResponseMetadata":{"Error":{"Code":"ResourceNotFound"}}}`}, false},
			{"wrong action", reply{200, `{"ResponseMetadata":{"Action":"GetAsset","RequestId":"r"},"Result":{}}`}, false},
			{"rejected", reply{200, `{"ResponseMetadata":{"Action":"$action","RequestId":"r"},"Result":{"Deleted":false}}`}, false},
			{"wrong id", reply{200, `{"ResponseMetadata":{"Action":"$action","RequestId":"r"},"Result":{"Id":"different","Deleted":true}}`}, false},
			{"empty result", reply{200, `{"ResponseMetadata":{"Action":"$action","RequestId":"r"},"Result":{}}`}, true},
			{"confirmed", reply{200, `{"ResponseMetadata":{"RequestId":"r"},"Result":{"Deleted":true}}`}, true},
			{"missing resource", reply{404, `{"ResponseMetadata":{"Error":{"Code":"ResourceNotFound"}}}`}, true},
		} {
			t.Run(action+"/"+tc.name, func(t *testing.T) {
				id := fmt.Sprintf("%s-%d", action, i)
				resource := model.VolcAssetResourceTypeAsset
				if action == "DeleteAssetGroup" {
					resource = model.VolcAssetResourceTypeGroup
				}
				binding := &model.VolcAssetBinding{ResourceType: resource, ResourceId: id, ChannelId: 999, UserId: 1, TokenId: 22, Status: "Active"}
				_, err := model.CreateVolcAssetBinding(binding)
				require.NoError(t, err)
				if resource == model.VolcAssetResourceTypeGroup {
					_, err = model.CreateVolcAssetBinding(&model.VolcAssetBinding{ResourceType: model.VolcAssetResourceTypeAsset, ResourceId: id + "-child", ParentGroupId: id, ChannelId: 999, UserId: 1, TokenId: 22, Status: "Active"})
					require.NoError(t, err)
				}
				pending.Store(&attempt{tc.response, id})
				_, upErr := ProxyVolcAssetArkAction(newVolcAssetGinContext(1, 22, "default", "default"), VolcAssetProxyRequest{Action: action, Version: VolcAssetAPIVersion, Body: map[string]any{"Id": " " + id + " "}})
				require.Nil(t, pending.Load(), "expected an upstream delete attempt")
				if tc.deleted && tc.response.status == 200 {
					require.Nil(t, upErr)
				} else {
					require.NotNil(t, upErr)
				}
				_, err = model.GetVolcAssetBinding(resource, id)
				if tc.deleted {
					assert.ErrorIs(t, err, gorm.ErrRecordNotFound)
				} else {
					assert.NoError(t, err)
				}
				if resource == model.VolcAssetResourceTypeGroup {
					_, err = model.GetVolcAssetBinding(model.VolcAssetResourceTypeAsset, id+"-child")
					if tc.deleted {
						assert.ErrorIs(t, err, gorm.ErrRecordNotFound)
					} else {
						assert.NoError(t, err)
					}
				}
			})
		}
	}
}
