package model

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

func TestBatchSetChannelTagDatabaseMatrix(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			var driver gorm.Dialector
			switch dialect {
			case "sqlite":
				driver = sqlite.Open(filepath.Join(t.TempDir(), "channel-tags.db"))
			case "mysql":
				dsn := os.Getenv("TEST_MYSQL_DSN")
				if dsn == "" {
					t.Skip("TEST_MYSQL_DSN is not configured")
				}
				driver = mysql.Open(dsn)
			case "postgres":
				dsn := os.Getenv("TEST_POSTGRES_DSN")
				if dsn == "" {
					t.Skip("TEST_POSTGRES_DSN is not configured")
				}
				driver = postgres.Open(dsn)
			}
			db, err := gorm.Open(driver, &gorm.Config{NamingStrategy: schema.NamingStrategy{TablePrefix: "channel_tag_test_"}})
			require.NoError(t, err)
			sqlDB, err := db.DB()
			require.NoError(t, err)
			sqlDB.SetMaxOpenConns(2)
			previousDB, previousType := DB, common.MainDatabaseType()
			DB = db
			common.SetMainDatabaseType(common.DatabaseType(dialect))
			initCol()
			t.Cleanup(func() {
				DB = previousDB
				common.SetMainDatabaseType(previousType)
				initCol()
				assert.NoError(t, db.Migrator().DropTable(&Ability{}, &Channel{}, &SystemTask{}))
				assert.NoError(t, sqlDB.Close())
			})
			require.NoError(t, db.AutoMigrate(&Channel{}, &Ability{}, &SystemTask{}))
			var version string
			versionQuery := "SELECT version()"
			if dialect == "sqlite" {
				versionQuery = "SELECT sqlite_version()"
			}
			require.NoError(t, db.Raw(versionQuery).Scan(&version).Error)
			t.Logf("database version: %s", version)

			oldTag, newTag := "old-tag", "new-tag"
			priority, weight := int64(7), uint(23)
			channels := []Channel{
				{Name: "enabled", Status: common.ChannelStatusEnabled},
				{Name: "disabled", Status: common.ChannelStatusAutoDisabled},
				{Name: "unselected", Status: common.ChannelStatusEnabled},
			}
			for i := range channels {
				channel := &channels[i]
				channel.Models, channel.Group = "model-a,model-b", "default,second"
				channel.Tag, channel.Priority, channel.Weight = &oldTag, &priority, &weight
				require.NoError(t, db.Create(channel).Error)
				require.NoError(t, channel.AddAbilities(db))
			}
			ids := []int{channels[0].Id, channels[1].Id}
			for _, tc := range []struct {
				name string
				tag  *string
			}{
				{name: "set", tag: &newTag},
				{name: "clear", tag: nil},
			} {
				t.Run(tc.name, func(t *testing.T) {
					require.NoError(t, BatchSetChannelTag(ids, tc.tag))
					for i, channel := range channels {
						wantTag := tc.tag
						if i == 2 {
							wantTag = &oldTag
						}
						var stored Channel
						require.NoError(t, db.First(&stored, channel.Id).Error)
						assert.Equal(t, wantTag, stored.Tag, channel.Name)
						assert.Equal(t, channel.Status, stored.Status, channel.Name)
						var abilities []Ability
						require.NoError(t, db.Where("channel_id = ?", channel.Id).Find(&abilities).Error)
						require.Len(t, abilities, 4)
						for _, ability := range abilities {
							assert.Equal(t, wantTag, ability.Tag, channel.Name)
							assert.Equal(t, channel.Status == common.ChannelStatusEnabled, ability.Enabled, channel.Name)
							assert.Equal(t, channel.Priority, ability.Priority, channel.Name)
							assert.Equal(t, weight, ability.Weight, channel.Name)
						}
					}
				})
			}
		})
	}
}

// channelsRevision is the id of the newest channels sync task, 0 without one.
func channelsRevision(t *testing.T) int64 {
	t.Helper()
	revisions, err := GetLatestSyncRevisions()
	require.NoError(t, err)
	return revisions[SyncTopicChannels]
}

func setupChannelStatusTest(t *testing.T) {
	t.Helper()
	truncateTables(t)
	require.NoError(t, DB.Exec("DELETE FROM abilities").Error)
	require.NoError(t, DB.Exec("DELETE FROM channels").Error)

	memoryCacheEnabled := common.MemoryCacheEnabled
	common.MemoryCacheEnabled = false
	t.Cleanup(func() {
		common.MemoryCacheEnabled = memoryCacheEnabled
	})
}

func TestUpdateChannelStatusPersistsMultiKeyState(t *testing.T) {
	setupChannelStatusTest(t)

	channel := Channel{
		Name:   "multi-key-status",
		Key:    "key-a\nkey-b",
		Status: common.ChannelStatusEnabled,
		ChannelInfo: ChannelInfo{
			IsMultiKey:           true,
			MultiKeySize:         2,
			MultiKeyMode:         constant.MultiKeyModePolling,
			MultiKeyPollingIndex: 1,
		},
	}
	require.NoError(t, DB.Create(&channel).Error)

	changed := UpdateChannelStatus(channel.Id, "key-a", common.ChannelStatusAutoDisabled, "provider rejected key")
	require.True(t, changed)

	var stored Channel
	require.NoError(t, DB.First(&stored, channel.Id).Error)
	assert.Equal(t, common.ChannelStatusEnabled, stored.Status)
	assert.Equal(t, common.ChannelStatusAutoDisabled, stored.ChannelInfo.MultiKeyStatusList[0])
	assert.Equal(t, "provider rejected key", stored.ChannelInfo.MultiKeyDisabledReason[0])
	assert.NotZero(t, stored.ChannelInfo.MultiKeyDisabledTime[0])
	assert.Equal(t, 1, stored.ChannelInfo.MultiKeyPollingIndex)
}

// writeAfterNextChannelRead stands for another node: right after the next
// read of the channel, before the writer under test writes, it stores the
// columns write returns for the channel it reads.
func writeAfterNextChannelRead(t *testing.T, channelID int, write func(stored *Channel) map[string]any) {
	t.Helper()
	var done atomic.Bool
	require.NoError(t, DB.Callback().Query().After("gorm:query").Register("test:other_node_write", func(tx *gorm.DB) {
		if !strings.HasSuffix(tx.Statement.Table, "channels") || !done.CompareAndSwap(false, true) {
			return
		}
		var stored Channel
		require.NoError(t, DB.First(&stored, "id = ?", channelID).Error)
		require.NoError(t, DB.Model(&Channel{}).Where("id = ?", channelID).Updates(write(&stored)).Error)
	}))
	t.Cleanup(func() { _ = DB.Callback().Query().Remove("test:other_node_write") })
}

// A writer of other_info writes back only while no other writer, on any node,
// changed it since the read; otherwise it reads again, so both changes are
// kept. It writes its own columns only, so a stale read never puts back the
// key, counters, models or channel_info another writer stored.
func TestChannelOtherInfoWritesKeepConcurrentChanges(t *testing.T) {
	useScheduledChannelDatabase(t)
	common.MemoryCacheEnabled = false

	t.Run("a status change and a balance query of another node", func(t *testing.T) {
		channel := Channel{Name: "status-race", Key: "original-key", Status: common.ChannelStatusEnabled, Models: "original-model", Group: "default", UsedQuota: 100}
		require.NoError(t, channel.Insert())
		concurrentInfo := ChannelInfo{MultiKeyMode: constant.MultiKeyModePolling, MultiKeyPollingIndex: 1}
		writeAfterNextChannelRead(t, channel.Id, func(stored *Channel) map[string]any {
			info := stored.GetOtherInfo()
			info[channelBalanceDetailKey] = map[string]any{"amount": 7, "currency": "USD"}
			stored.SetOtherInfo(info)
			return map[string]any{
				"other_info":   stored.OtherInfo,
				"key":          "rotated-key",
				"used_quota":   gorm.Expr("used_quota + ?", 250),
				"models":       "concurrent-model",
				"channel_info": concurrentInfo,
			}
		})

		require.True(t, UpdateChannelStatus(channel.Id, "", common.ChannelStatusManuallyDisabled, "manual operation"))

		var stored Channel
		require.NoError(t, DB.First(&stored, channel.Id).Error)
		assert.Equal(t, common.ChannelStatusManuallyDisabled, stored.Status)
		assert.Equal(t, "manual operation", stored.GetOtherInfo()["status_reason"])
		detail := stored.GetBalanceDetail()
		require.NotNil(t, detail, stored.OtherInfo)
		require.NotNil(t, detail.Amount)
		assert.Equal(t, 7.0, *detail.Amount)
		assert.Equal(t, "rotated-key", stored.Key)
		assert.Equal(t, int64(350), stored.UsedQuota)
		assert.Equal(t, "concurrent-model", stored.Models)
		assert.Equal(t, concurrentInfo, stored.ChannelInfo)
	})

	t.Run("a balance query and a status change of another node", func(t *testing.T) {
		channel := Channel{Name: "balance-race", Key: "key", Status: common.ChannelStatusEnabled, Models: "balance-model", Group: "default"}
		require.NoError(t, channel.Insert())
		// A channel stored before other_info was written has it NULL.
		require.NoError(t, DB.Model(&Channel{}).Where("id = ?", channel.Id).Update("other_info", gorm.Expr("NULL")).Error)
		writeAfterNextChannelRead(t, channel.Id, func(stored *Channel) map[string]any {
			info := stored.GetOtherInfo()
			info["status_reason"] = "other node"
			stored.SetOtherInfo(info)
			return map[string]any{"other_info": stored.OtherInfo, "status": common.ChannelStatusManuallyDisabled}
		})
		amount := 3.5
		detail, err := UpdateChannelBalanceDetail(channel.Id, func(*ChannelBalanceDetail) (*ChannelBalanceDetail, *float64) {
			return &ChannelBalanceDetail{BalanceResult: jsplugin.BalanceResult{Amount: &amount, Currency: "USD"}}, &amount
		})
		require.NoError(t, err)
		require.NotNil(t, detail)

		var stored Channel
		require.NoError(t, DB.First(&stored, channel.Id).Error)
		assert.Equal(t, common.ChannelStatusManuallyDisabled, stored.Status)
		assert.Equal(t, "other node", stored.GetOtherInfo()["status_reason"])
		assert.Equal(t, 3.5, stored.Balance)
		assert.NotZero(t, stored.BalanceUpdatedTime)
		require.NotNil(t, stored.GetBalanceDetail())
		assert.Equal(t, 3.5, *stored.GetBalanceDetail().Amount)

		// Storing the same failure twice writes the same values again, which
		// MySQL reports as no changed row.
		for range 2 {
			_, err = UpdateChannelBalanceDetail(channel.Id, func(stored *ChannelBalanceDetail) (*ChannelBalanceDetail, *float64) {
				stored.Error = "upstream failed"
				return stored, nil
			})
			require.NoError(t, err)
		}
		require.NoError(t, DB.First(&stored, channel.Id).Error)
		assert.Equal(t, "upstream failed", stored.GetBalanceDetail().Error)
		assert.Equal(t, "other node", stored.GetOtherInfo()["status_reason"])
	})
}

func TestAutoDisableKeepsManualDisable(t *testing.T) {
	for _, cacheEnabled := range []bool{false, true} {
		for _, tc := range []struct {
			name          string
			multiKey      bool
			initialStatus int
			wantChanged   bool
			wantStatus    int
		}{
			{name: "single key manual disable is kept", initialStatus: common.ChannelStatusManuallyDisabled, wantStatus: common.ChannelStatusManuallyDisabled},
			{name: "multi key manual disable is kept", multiKey: true, initialStatus: common.ChannelStatusManuallyDisabled, wantStatus: common.ChannelStatusManuallyDisabled},
			{name: "single key enabled is auto disabled", initialStatus: common.ChannelStatusEnabled, wantChanged: true, wantStatus: common.ChannelStatusAutoDisabled},
			{name: "multi key enabled is auto disabled", multiKey: true, initialStatus: common.ChannelStatusEnabled, wantChanged: true, wantStatus: common.ChannelStatusAutoDisabled},
		} {
			t.Run(fmt.Sprintf("cache=%t/%s", cacheEnabled, tc.name), func(t *testing.T) {
				setupChannelStatusTest(t)
				common.MemoryCacheEnabled = cacheEnabled

				channel := Channel{Name: t.Name(), Key: "key-a", Status: tc.initialStatus, Models: "test-model", Group: "default"}
				usingKey := "key-a"
				if tc.multiKey {
					// key-b already failed, so a failure on key-a disables every key.
					channel.Key = "key-a\nkey-b"
					channel.ChannelInfo = ChannelInfo{IsMultiKey: true, MultiKeySize: 2, MultiKeyStatusList: map[int]int{1: common.ChannelStatusAutoDisabled}}
				}
				channel.SetOtherInfo(map[string]any{"status_reason": "manual operation", "status_time": int64(1234)})
				require.NoError(t, channel.Insert())
				InitChannelCache()

				changed := UpdateChannelStatus(channel.Id, usingKey, common.ChannelStatusAutoDisabled, "provider rejected key")
				assert.Equal(t, tc.wantChanged, changed)

				stored, err := GetChannelById(channel.Id, true)
				require.NoError(t, err)
				assert.Equal(t, tc.wantStatus, stored.Status)
				if !tc.wantChanged {
					assert.Equal(t, "manual operation", stored.GetOtherInfo()["status_reason"])
					assert.Equal(t, float64(1234), stored.GetOtherInfo()["status_time"])
					assert.Equal(t, channel.ChannelInfo.MultiKeyStatusList, stored.ChannelInfo.MultiKeyStatusList)
				}
				var abilities []Ability
				require.NoError(t, DB.Where("channel_id = ?", channel.Id).Find(&abilities).Error)
				require.NotEmpty(t, abilities)
				for _, ability := range abilities {
					assert.False(t, ability.Enabled)
				}
				if cacheEnabled {
					cached, err := CacheGetChannel(channel.Id)
					require.NoError(t, err)
					assert.Equal(t, tc.wantStatus, cached.Status)
					assert.Equal(t, stored.ChannelInfo.MultiKeyStatusList, cached.ChannelInfo.MultiKeyStatusList)
				}
			})
		}
	}
}

// A status set by hand reaches every node at once through the channels topic.
// An automatic change, made for the key a request or a channel test used, is
// left to the periodic channel sync and bumps nothing.
func TestUpdateChannelStatusBumpsChannelsOnlyForChangesByHand(t *testing.T) {
	for _, cacheEnabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("cache=%t", cacheEnabled), func(t *testing.T) {
			setupChannelStatusTest(t)
			common.MemoryCacheEnabled = cacheEnabled
			revision := func() int64 { return channelsRevision(t) }
			single := Channel{Name: "status-single", Key: "key-a", Status: common.ChannelStatusEnabled, Models: "status-model", Group: "default"}
			multi := Channel{Name: "status-multi", Key: "key-a\nkey-b", Status: common.ChannelStatusEnabled, Models: "status-model", Group: "default",
				ChannelInfo: ChannelInfo{IsMultiKey: true, MultiKeySize: 2, MultiKeyMode: constant.MultiKeyModePolling}}
			require.NoError(t, single.Insert())
			require.NoError(t, multi.Insert())
			InitChannelCache()

			for _, step := range []struct {
				name     string
				id       int
				usingKey string
				status   int
				bump     bool
			}{
				{name: "a request disables a key", id: multi.Id, usingKey: "key-a", status: common.ChannelStatusAutoDisabled},
				{name: "a request disables a single-key channel", id: single.Id, usingKey: "key-a", status: common.ChannelStatusAutoDisabled},
				{name: "a test re-enables the channel", id: single.Id, usingKey: "key-a", status: common.ChannelStatusEnabled, bump: true},
				{name: "an admin disables a channel", id: single.Id, status: common.ChannelStatusManuallyDisabled, bump: true},
				{name: "an admin disables it again", id: single.Id, status: common.ChannelStatusManuallyDisabled},
				{name: "an admin enables a channel", id: single.Id, status: common.ChannelStatusEnabled, bump: true},
				{name: "an admin disables a multi-key channel", id: multi.Id, status: common.ChannelStatusManuallyDisabled, bump: true},
			} {
				before := revision()
				changed := UpdateChannelStatus(step.id, step.usingKey, step.status, step.name)
				assert.Equal(t, step.bump || step.usingKey != "", changed, step.name)
				assert.Equal(t, step.bump, before != revision(), step.name)
			}
		})
	}
}

// The master runs a plugin's scheduled hook when a key is disabled
// automatically, so a follower's automatic disable of such a key bumps the
// channels topic; the master's own, or one for a plugin without the hook,
// does not.
func TestAutoDisableOfAScheduledPluginKeyBumpsChannelsOnFollowers(t *testing.T) {
	setupChannelStatusTest(t)
	master := common.IsMasterNode
	t.Cleanup(func() { common.IsMasterNode = master })
	for key, hooks := range map[string]string{
		"status-scheduled": `export function scheduled() { return {next: 3600}; }`,
		"status-plain":     "",
	} {
		_, err := jsplugin.DefaultRegistry.Register(`export const meta = {apiVersion: 1, key: "`+key+`", name: "Status", version: "1.0.0", author: {name: "Test"}, relay: [{incoming_path: "/v1/chat/completions", upstream_path: "/chat"}]};`+hooks, jsplugin.Options{})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, jsplugin.DefaultRegistry.Unregister(key)) })
	}
	revision := func() int64 { return channelsRevision(t) }

	for _, tc := range []struct {
		plugin string
		master bool
		bump   bool
	}{
		{plugin: "status-scheduled", bump: true},
		{plugin: "status-scheduled", master: true},
		{plugin: "status-plain"},
	} {
		t.Run(fmt.Sprintf("%s/master=%t", tc.plugin, tc.master), func(t *testing.T) {
			common.IsMasterNode = tc.master
			channel := Channel{Type: constant.ChannelTypeTaskPlugin, Name: t.Name(), Key: "key-a", Status: common.ChannelStatusEnabled, Models: "status-model", Group: "default"}
			channel.SetSetting(dto.ChannelSettings{TaskPluginKey: tc.plugin})
			require.NoError(t, channel.Insert())

			before := revision()
			require.True(t, UpdateChannelStatus(channel.Id, "key-a", common.ChannelStatusAutoDisabled, "quota"))
			assert.Equal(t, tc.bump, before != revision())
		})
	}
}

func TestMultiKeyUpdateChannelStatusIdempotencyConcurrencyAndCascadeDelete(t *testing.T) {
	useScheduledChannelDatabase(t)
	require.NoError(t, DB.AutoMigrate(&VolcAssetCredential{}, &VolcAssetBinding{}))

	for _, cacheEnabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("cache=%t", cacheEnabled), func(t *testing.T) {
			common.MemoryCacheEnabled = cacheEnabled
			channel := Channel{
				Name:   "multi-key-idempotent",
				Key:    "key-0\nkey-1\nkey-2",
				Status: common.ChannelStatusEnabled,
				Models: "gpt-4o",
				Group:  "default",
				ChannelInfo: ChannelInfo{
					IsMultiKey:   true,
					MultiKeySize: 3,
					MultiKeyMode: constant.MultiKeyModePolling,
				},
			}
			require.NoError(t, channel.Insert())
			InitChannelCache()

			// 1. Disabling key-0 once returns true; repeating with same status returns false.
			require.True(t, UpdateChannelStatus(channel.Id, "key-0", common.ChannelStatusAutoDisabled, "quota 0"))
			assert.False(t, UpdateChannelStatus(channel.Id, "key-0", common.ChannelStatusAutoDisabled, "duplicate quota 0"))

			// 2. Enabling an already-enabled key-1 returns false.
			assert.False(t, UpdateChannelStatus(channel.Id, "key-1", common.ChannelStatusEnabled, ""))

			// 3. Disabling remaining keys transitions channel to AutoDisabled; repeating returns false.
			require.True(t, UpdateChannelStatus(channel.Id, "key-1", common.ChannelStatusAutoDisabled, "quota 1"))
			require.True(t, UpdateChannelStatus(channel.Id, "key-2", common.ChannelStatusAutoDisabled, "quota 2"))
			assert.False(t, UpdateChannelStatus(channel.Id, "key-2", common.ChannelStatusAutoDisabled, "duplicate quota 2"))

			stored, err := GetChannelById(channel.Id, true)
			require.NoError(t, err)
			assert.Equal(t, common.ChannelStatusAutoDisabled, stored.Status)
			assert.Len(t, stored.ChannelInfo.MultiKeyStatusList, 3)

			// 4. Re-enabling key-0 restores channel to Enabled once; repeating returns false.
			require.True(t, UpdateChannelStatus(channel.Id, "key-0", common.ChannelStatusEnabled, ""))
			assert.False(t, UpdateChannelStatus(channel.Id, "key-0", common.ChannelStatusEnabled, ""))

			stored, err = GetChannelById(channel.Id, true)
			require.NoError(t, err)
			assert.Equal(t, common.ChannelStatusEnabled, stored.Status)
			assert.NotContains(t, stored.ChannelInfo.MultiKeyStatusList, 0)
			assert.NotContains(t, stored.ChannelInfo.MultiKeyDisabledReason, 0)
			assert.Equal(t, common.ChannelStatusAutoDisabled, stored.ChannelInfo.MultiKeyStatusList[1])
			assert.Equal(t, common.ChannelStatusAutoDisabled, stored.ChannelInfo.MultiKeyStatusList[2])
		})
	}

	// 5. Concurrent multi-key disables across goroutines never lose updates.
	common.MemoryCacheEnabled = true
	concChannel := Channel{
		Name:   "multi-key-concurrent",
		Key:    "ck-0\nck-1\nck-2\nck-3",
		Status: common.ChannelStatusEnabled,
		Models: "gpt-4o",
		Group:  "default",
		ChannelInfo: ChannelInfo{
			IsMultiKey:   true,
			MultiKeySize: 4,
			MultiKeyMode: constant.MultiKeyModePolling,
		},
	}
	require.NoError(t, concChannel.Insert())
	InitChannelCache()

	doneCh := make(chan bool, 4)
	for idx := range 4 {
		key := fmt.Sprintf("ck-%d", idx)
		go func() {
			doneCh <- UpdateChannelStatus(concChannel.Id, key, common.ChannelStatusAutoDisabled, "concurrent fail")
		}()
	}
	changedCount := 0
	for range 4 {
		if <-doneCh {
			changedCount++
		}
	}
	assert.Equal(t, 4, changedCount)
	storedConc, err := GetChannelById(concChannel.Id, true)
	require.NoError(t, err)
	assert.Equal(t, common.ChannelStatusAutoDisabled, storedConc.Status)
	assert.Len(t, storedConc.ChannelInfo.MultiKeyStatusList, 4)

	// 6. MemoryCacheEnabled=false bypasses volcAssetCredChannelIDs cache so out-of-band DB writes are immediately visible.
	common.MemoryCacheEnabled = true
	InvalidateVolcAssetCredentialCache()
	hasBefore, err := HasVolcAssetCredentialForChannel(concChannel.Id)
	require.NoError(t, err)
	assert.False(t, hasBefore)

	// Simulate an out-of-band credential row inserted by another replica without invalidating local cache.
	require.NoError(t, DB.Create(&VolcAssetCredential{
		ChannelId:   concChannel.Id,
		BaseURL:     "https://ark.cn-beijing.volcengineapi.com",
		AccessKeyID: "AK-direct",
		SecretKey:   "SK-direct",
	}).Error)
	common.MemoryCacheEnabled = false
	hasDirect, err := HasVolcAssetCredentialForChannel(concChannel.Id)
	require.NoError(t, err)
	assert.True(t, hasDirect)

	// 7. DeleteDisabledChannel and DeleteChannelByStatus cascade-clean VolcAssetCredential & VolcAssetBinding.
	enabledKeep := Channel{Name: "keep-enabled", Key: "k", Status: common.ChannelStatusEnabled, Models: "m", Group: "default"}
	disabledAuto := Channel{Name: "del-auto", Key: "k", Status: common.ChannelStatusAutoDisabled, Models: "m", Group: "default"}
	disabledByStatus := Channel{Name: "del-status-99", Key: "k", Status: 99, Models: "m", Group: "default"}
	require.NoError(t, enabledKeep.Insert())
	require.NoError(t, disabledAuto.Insert())
	require.NoError(t, disabledByStatus.Insert())

	for _, chID := range []int{enabledKeep.Id, disabledAuto.Id, disabledByStatus.Id} {
		_, err := UpsertVolcAssetCredential(&VolcAssetCredential{
			ChannelId:   chID,
			BaseURL:     "https://ark.cn-beijing.volcengineapi.com",
			AccessKeyID: fmt.Sprintf("AK-%d", chID),
			SecretKey:   fmt.Sprintf("SK-%d", chID),
		})
		require.NoError(t, err)
		_, err = CreateVolcAssetBinding(&VolcAssetBinding{
			ResourceType: VolcAssetResourceTypeAsset,
			ResourceId:   fmt.Sprintf("asset-cascade-%d", chID),
			ChannelId:    chID,
			UserId:       1,
			Status:       "Active",
		})
		require.NoError(t, err)
	}

	delDisabledCount, err := DeleteDisabledChannel()
	require.NoError(t, err)
	assert.GreaterOrEqual(t, delDisabledCount, int64(2)) // concChannel + disabledAuto
	hasAutoCred, err := HasVolcAssetCredentialForChannel(disabledAuto.Id)
	require.NoError(t, err)
	assert.False(t, hasAutoCred)
	_, err = GetVolcAssetBinding(VolcAssetResourceTypeAsset, fmt.Sprintf("asset-cascade-%d", disabledAuto.Id))
	assert.ErrorIs(t, err, gorm.ErrRecordNotFound)

	delStatusCount, err := DeleteChannelByStatus(99)
	require.NoError(t, err)
	assert.Equal(t, int64(1), delStatusCount)
	has99Cred, err := HasVolcAssetCredentialForChannel(disabledByStatus.Id)
	require.NoError(t, err)
	assert.False(t, has99Cred)
	_, err = GetVolcAssetBinding(VolcAssetResourceTypeAsset, fmt.Sprintf("asset-cascade-%d", disabledByStatus.Id))
	assert.ErrorIs(t, err, gorm.ErrRecordNotFound)

	// Surviving enabled channel keeps its credential & binding.
	hasKeepCred, err := HasVolcAssetCredentialForChannel(enabledKeep.Id)
	require.NoError(t, err)
	assert.True(t, hasKeepCred)
	keepBind, err := GetVolcAssetBinding(VolcAssetResourceTypeAsset, fmt.Sprintf("asset-cascade-%d", enabledKeep.Id))
	require.NoError(t, err)
	assert.Equal(t, enabledKeep.Id, keepBind.ChannelId)
}

func TestUpdateChannelStatusAutoRecoveryRefreshesGroupModelCacheAndSearchEscapesWildcards(t *testing.T) {
	setupChannelStatusTest(t)
	common.MemoryCacheEnabled = true

	ch := Channel{
		Name:   "recover_100%!ch",
		Key:    "sk-recover",
		Status: common.ChannelStatusEnabled,
		Models: "recover_model_100%,other-model",
		Group:  "default",
	}
	require.NoError(t, ch.Insert())
	other := Channel{
		Name:   "recoverX1000Xch",
		Key:    "sk-other",
		Status: common.ChannelStatusEnabled,
		Models: "recoverXmodelX1000",
		Group:  "default",
	}
	require.NoError(t, other.Insert())
	InitChannelCache()

	// Auto-disable removes channel from group2model2channels.
	require.True(t, UpdateChannelStatus(ch.Id, "sk-recover", common.ChannelStatusAutoDisabled, "upstream 503"))
	cands, err := GetCandidateChannels("default", "recover_model_100%", 0, nil, nil)
	require.NoError(t, err)
	assert.Empty(t, cands)

	// Auto-recovery (Disabled -> Enabled with usingKey) immediately re-inserts into group2model2channels and bumps SyncTopicChannels.
	beforeRev := channelsRevision(t)
	require.True(t, UpdateChannelStatus(ch.Id, "sk-recover", common.ChannelStatusEnabled, "auto recovered"))
	assert.NotEqual(t, beforeRev, channelsRevision(t))

	cands, err = GetCandidateChannels("default", "recover_model_100%", 0, nil, nil)
	require.NoError(t, err)
	require.Len(t, cands, 1)
	assert.Equal(t, ch.Id, cands[0].Id)

	// P2-10: SearchChannels escapes !, %, and _ literally.
	found, err := SearchChannels("recover_100%!", "", "recover_model_100%", true)
	require.NoError(t, err)
	require.Len(t, found, 1)
	assert.Equal(t, ch.Id, found[0].Id)
}
