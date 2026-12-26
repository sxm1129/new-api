package model

import (
	"fmt"
	"maps"
	"strings"
	"sync"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestValidateOptionValueRejectsInvalidMaxTokenAutoGroups(t *testing.T) {
	for _, value := range []string{"", "0", "-1", "1.5", "invalid"} {
		t.Run(value, func(t *testing.T) {
			assert.Error(t, validateOptionValue("MaxTokenAutoGroups", value))
		})
	}
	require.NoError(t, validateOptionValue("MaxTokenAutoGroups", "999999"))
}

func TestValidateOptionValueRejectsSystemTaskRetentionBelowOneDay(t *testing.T) {
	for _, value := range []string{"", "0", "-1", "1.5", "invalid"} {
		t.Run(value, func(t *testing.T) {
			assert.Error(t, validateOptionValue("system_task_setting.retention_days", value))
		})
	}
	require.NoError(t, validateOptionValue("system_task_setting.retention_days", "1"))
	require.NoError(t, validateOptionValue("system_task_setting.retention_days", "30"))
}

func TestValidateOptionValueEnforcesDefaultUseAutoGroupConsistency(t *testing.T) {
	origDefault := setting.GetDefaultUseAutoGroup()
	origUsable := setting.UserUsableGroups2JSONString()
	origSpecial := ratio_setting.GetGroupRatioSetting().GroupSpecialUsableGroup.MarshalJSONString()
	origAuto := setting.AutoGroups2JsonString()
	origRatios := ratio_setting.GroupRatio2JSONString()
	t.Cleanup(func() {
		setting.SetDefaultUseAutoGroup(origDefault)
		require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(origUsable))
		require.NoError(t, ratio_setting.GetGroupRatioSetting().GroupSpecialUsableGroup.UnmarshalJSON([]byte(origSpecial)))
		require.NoError(t, setting.UpdateAutoGroupsByJsonString(origAuto))
		require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(origRatios))
	})

	setting.SetDefaultUseAutoGroup(false)
	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"Default"}`))
	require.NoError(t, ratio_setting.GetGroupRatioSetting().GroupSpecialUsableGroup.UnmarshalJSON([]byte(`{}`)))
	require.NoError(t, setting.UpdateAutoGroupsByJsonString(`["default"]`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1}`))

	// Enabling DefaultUseAutoGroup without "auto" in effective usable groups must fail.
	require.Error(t, validateOptionValue("DefaultUseAutoGroup", "true"))
	// Non-canonical booleans ("1", "TRUE") must be rejected so validation matches updateOptionMap.
	for _, invalidBool := range []string{"1", "0", "TRUE", "True", "not-a-bool"} {
		require.Error(t, validateOptionValue("DefaultUseAutoGroup", invalidBool), invalidBool)
	}

	// Bulk update enabling both "auto" in UserUsableGroups and DefaultUseAutoGroup succeeds.
	require.NoError(t, validateAutoGroupOptions(map[string]string{
		"UserUsableGroups":    `{"default":"Default","auto":"Auto"}`,
		"AutoGroups":          `["default"]`,
		"DefaultUseAutoGroup": "true",
	}))

	// Per-tier GroupSpecialUsableGroup granting "+:auto" to "default" also satisfies DefaultUseAutoGroup.
	require.NoError(t, validateAutoGroupOptions(map[string]string{
		"group_ratio_setting.group_special_usable_group": `{"default":{"+:auto":"Auto"}}`,
		"DefaultUseAutoGroup":                            "true",
	}))

	// Enabling DefaultUseAutoGroup when AutoGroups has no selectable group with a ratio must fail.
	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"Default","auto":"Auto"}`))
	require.NoError(t, setting.UpdateAutoGroupsByJsonString(`["missing"]`))
	require.Error(t, validateOptionValue("DefaultUseAutoGroup", "true"))

	// Once both "auto" and at least one selectable group exist, enabling succeeds.
	require.NoError(t, setting.UpdateAutoGroupsByJsonString(`["default"]`))
	require.NoError(t, validateOptionValue("DefaultUseAutoGroup", "true"))

	// While DefaultUseAutoGroup is active and healthy, removing "auto" (directly or via special group)
	// or emptying selectable AutoGroups must fail.
	setting.SetDefaultUseAutoGroup(true)
	require.Error(t, validateOptionValue("UserUsableGroups", `{"default":"Default"}`))
	require.Error(t, validateOptionValue("group_ratio_setting.group_special_usable_group", `{"default":{"-:auto":""}}`))
	require.Error(t, validateOptionValue("AutoGroups", `[]`))
	require.Error(t, validateOptionValue("GroupRatio", `{"other":1}`))

	// Reconciling a pre-existing broken state (DefaultUseAutoGroup=true with "auto" missing and AutoGroups=[])
	// must allow incremental single-key repair writes without deadlock, while blocking regressions.
	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"Default"}`))
	require.NoError(t, setting.UpdateAutoGroupsByJsonString(`["default"]`))
	// Non-regressing repair writes succeed:
	require.NoError(t, validateOptionValue("GroupRatio", `{"default":1,"authorized":1,"internal":1}`))
	require.NoError(t, validateOptionValue("UserUsableGroups", `{"default":"Default","auto":"Auto"}`))
	// Regressing the already-healthy selectable half still fails:
	require.Error(t, validateOptionValue("AutoGroups", `[]`))

	// Disabling DefaultUseAutoGroup is always allowed even when state was previously inconsistent.
	require.NoError(t, validateOptionValue("DefaultUseAutoGroup", "false"))
}

func TestAutoGroupOptionsConcurrentLockOrderAndReloadNoDeadlock(t *testing.T) {
	origDB := DB
	origDefault := setting.GetDefaultUseAutoGroup()
	origUsable := setting.UserUsableGroups2JSONString()
	origSpecial := ratio_setting.GetGroupRatioSetting().GroupSpecialUsableGroup.MarshalJSONString()
	origAuto := setting.AutoGroups2JsonString()
	origRatios := ratio_setting.GroupRatio2JSONString()
	origRetryTimes := common.RetryTimes
	origPolicy := requestPolicySnapshot.Load()
	origServerAddress := system_setting.ServerAddress
	origPasskey := *system_setting.GetPasskeySettings()

	common.OptionMapRWMutex.Lock()
	origOptionMap := maps.Clone(common.OptionMap)
	if common.OptionMap == nil {
		common.OptionMap = make(map[string]string)
	}
	common.OptionMapRWMutex.Unlock()

	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, db.AutoMigrate(&Option{}, &PasskeyCredential{}))
	DB = db

	t.Cleanup(func() {
		DB = origDB
		common.RetryTimes = origRetryTimes
		system_setting.ServerAddress = origServerAddress
		*system_setting.GetPasskeySettings() = origPasskey
		requestPolicySnapshot.Store(origPolicy)
		common.OptionMapRWMutex.Lock()
		common.OptionMap = origOptionMap
		common.OptionMapRWMutex.Unlock()
		setting.SetDefaultUseAutoGroup(origDefault)
		require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(origUsable))
		require.NoError(t, ratio_setting.GetGroupRatioSetting().GroupSpecialUsableGroup.UnmarshalJSON([]byte(origSpecial)))
		require.NoError(t, setting.UpdateAutoGroupsByJsonString(origAuto))
		require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(origRatios))
		_ = sqlDB.Close()
	})

	setting.SetDefaultUseAutoGroup(false)
	require.NoError(t, UpdateOptionsBulk(map[string]string{
		"GroupRatio":          `{"default":1}`,
		"UserUsableGroups":    `{"default":"Default","auto":"Auto"}`,
		"AutoGroups":          `["default"]`,
		"DefaultUseAutoGroup": "true",
		"RetryTimes":          "2",
	}))

	// Exercise all 3 lock chains concurrently under -race to prove strict global
	// lock ordering (requestPolicyOptionMutex -> passkeyOptionMutex -> autoGroupOptionMutex):
	// 1. LoadOptionsFromDatabase (requestPolicy -> passkey -> autoGroup)
	// 2. UpdateOptionsBulk with passkey + autoGroup (passkey -> autoGroup)
	// 3. UpdateOptionsBulk with autoGroup + requestPolicy (requestPolicy -> autoGroup)
	errCh := make(chan error, 45)
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 15 {
			if err := LoadOptionsFromDatabase(); err != nil {
				errCh <- fmt.Errorf("LoadOptionsFromDatabase: %w", err)
			}
		}
	})
	wg.Go(func() {
		for range 15 {
			if err := UpdateOptionsBulk(map[string]string{
				"ServerAddress": "https://example.com",
				"AutoGroups":    `["default"]`,
			}); err != nil {
				errCh <- fmt.Errorf("UpdateOptionsBulk(passkey+auto): %w", err)
			}
		}
	})
	wg.Go(func() {
		for range 15 {
			if err := UpdateOptionsBulk(map[string]string{
				"AutoGroups": `["default"]`,
				"RetryTimes": "2",
			}); err != nil {
				errCh <- fmt.Errorf("UpdateOptionsBulk(auto+policy): %w", err)
			}
		}
	})
	wg.Wait()
	close(errCh)
	for runErr := range errCh {
		require.NoError(t, runErr)
	}
}
