package model

import (
	"bytes"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/glebarez/sqlite"
	sqlmysql "github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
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
				{Name: "enabled", Status: common.ChannelStatusEnabled, Key: "private-marker%_!"},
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
			t.Run("private search", func(t *testing.T) {
				var logs bytes.Buffer
				DB = db.Session(&gorm.Session{Logger: logger.New(log.New(&logs, "", 0), logger.Config{LogLevel: logger.Info})})
				t.Cleanup(func() { DB = db })
				found, err := SearchChannels(channels[0].Key, "default", "model-a", true)
				require.NoError(t, err)
				assert.Empty(t, found, "ordinary search must not match a credential")
				found, err = SearchChannels(channels[0].Name, "default", "model-a", true)
				require.NoError(t, err)
				require.Len(t, found, 1)
				assert.Equal(t, channels[0].Id, found[0].Id)
				assert.Empty(t, found[0].Key)
				assert.NotContains(t, logs.String(), "private-marker")
			})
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
			t.Run("blank tag models do not replace channel models", func(t *testing.T) {
				tag := "blank-models"
				short := &Channel{Name: "short", Tag: &tag, Status: common.ChannelStatusEnabled, Key: "k", Models: "short", Group: "default"}
				longer := &Channel{Name: "longer", Tag: &tag, Status: common.ChannelStatusEnabled, Key: "k2", Models: "short,extra", Group: "default"}
				require.NoError(t, DB.Create(short).Error)
				require.NoError(t, short.AddAbilities(DB))
				require.NoError(t, DB.Create(longer).Error)
				require.NoError(t, longer.AddAbilities(DB))
				blank := "   "
				require.NoError(t, EditChannelByTag(tag, nil, nil, &blank, nil, nil, nil, nil, nil))
				renamed := "renamed-blank"
				require.NoError(t, EditChannelByTag(tag, &renamed, nil, nil, nil, nil, nil, nil, nil))
				var stored []Channel
				require.NoError(t, DB.Where("id IN ?", []int{short.Id, longer.Id}).Order("id").Find(&stored).Error)
				require.Len(t, stored, 2)
				assert.Equal(t, "short", stored[0].Models)
				assert.Equal(t, "short,extra", stored[1].Models)
				assert.Equal(t, renamed, *stored[0].Tag)
				var routes []Ability
				require.NoError(t, DB.Where("channel_id = ?", short.Id).Find(&routes).Error)
				require.NotEmpty(t, routes)
				for _, route := range routes {
					assert.Equal(t, "short", route.Model)
					assert.Equal(t, renamed, *route.Tag)
				}
			})
			t.Run("empty other is written and a stale model edit conflicts", func(t *testing.T) {
				channel := &Channel{Name: "other", Status: common.ChannelStatusEnabled, Key: "k", Models: "m", Group: "default", Other: "east"}
				require.NoError(t, DB.Create(channel).Error)
				edit := *channel
				edit.Name = "renamed"
				edit.Other = ""
				require.NoError(t, edit.Update())
				var stored Channel
				require.NoError(t, DB.First(&stored, channel.Id).Error)
				assert.Equal(t, "east", stored.Other)
				assert.Equal(t, "renamed", stored.Name)

				stale := "old"
				edit = stored
				edit.Models = "changed"
				edit.FieldBaseline = &ChannelFieldBaseline{Models: &stale}
				err := edit.Update()
				var conflict *ChannelFieldConflict
				require.ErrorAs(t, err, &conflict)
				assert.Equal(t, []string{"models"}, conflict.Fields)
				require.NoError(t, DB.First(&stored, channel.Id).Error)
				assert.Equal(t, "m", stored.Models)
				assert.Equal(t, "renamed", stored.Name)

				edit = stored
				edit.ClearOther = true
				edit.Other = ""
				edit.FieldBaseline = nil
				require.NoError(t, edit.Update())
				require.NoError(t, DB.First(&stored, channel.Id).Error)
				assert.Empty(t, stored.Other)

				edit = stored
				edit.Other = "west"
				edit.ClearOther = false
				require.NoError(t, edit.Update())
				require.NoError(t, DB.First(&stored, channel.Id).Error)
				assert.Equal(t, "west", stored.Other)
			})
			t.Run("edit by tag", testEditChannelByTag)
		})
	}
}

// Exercise the same tagged channels through both in-place edits and route rebuilds.
func testEditChannelByTag(t *testing.T) {
	tag, destination := "source", "destination"
	weight, priority := uint(100), int64(12)
	channels := []Channel{
		{Name: "active", Tag: &tag, Status: common.ChannelStatusEnabled},
		{Name: "inactive", Tag: &tag, Status: common.ChannelStatusManuallyDisabled},
		{Name: "other", Tag: &destination, Status: common.ChannelStatusEnabled},
	}
	for i := range channels {
		ch := &channels[i]
		ch.Group, ch.Models, ch.Weight, ch.Priority = "a,b", "one", &weight, &priority
		require.NoError(t, DB.Create(ch).Error)
		require.NoError(t, ch.AddAbilities(DB))
	}
	// A pre-existing route override must survive a rename into its tag.
	require.NoError(t, DB.Model(&Ability{}).Where("channel_id = ?", channels[2].Id).Update("enabled", false).Error)
	checkRoutes := func(t *testing.T, idx int, wantTag, model string, wantWeight uint, wantPriority int64, enabled bool) {
		t.Helper()
		var stored Channel
		require.NoError(t, DB.First(&stored, channels[idx].Id).Error)
		assert.Equal(t, &wantTag, stored.Tag)
		assert.Equal(t, model, stored.Models)
		assert.Equal(t, &wantWeight, stored.Weight)
		assert.Equal(t, &wantPriority, stored.Priority)
		var routes []Ability
		require.NoError(t, DB.Where("channel_id = ?", stored.Id).Find(&routes).Error)
		require.Len(t, routes, 2)
		assert.ElementsMatch(t, []string{"a", "b"}, []string{routes[0].Group, routes[1].Group})
		for _, route := range routes {
			assert.Equal(t, &wantTag, route.Tag)
			assert.Equal(t, model, route.Model)
			assert.Equal(t, wantWeight, route.Weight)
			assert.Equal(t, &wantPriority, route.Priority)
			assert.Equal(t, enabled, route.Enabled)
		}
	}

	revision := channelsRevision(t)
	t.Run("failed weight update", func(t *testing.T) {
		fail := errors.New("ability update failed")
		require.NoError(t, DB.Callback().Update().Before("gorm:update").Register("fail_tag_update", func(tx *gorm.DB) {
			if tx.Statement.Schema.Name == "Ability" {
				tx.AddError(fail)
			}
		}))
		t.Cleanup(func() { require.NoError(t, DB.Callback().Update().Remove("fail_tag_update")) })
		err := EditChannelByTag(tag, nil, nil, nil, nil, nil, new(uint(44)), nil, nil)
		assert.ErrorIs(t, err, fail)
		assert.Equal(t, revision, channelsRevision(t))
		for i := range 2 {
			checkRoutes(t, i, tag, "one", weight, priority, i == 0)
		}
	})

	require.NoError(t, EditChannelByTag(tag, nil, nil, nil, nil, nil, new(uint(0)), nil, nil))
	assert.Greater(t, channelsRevision(t), revision)
	for i := range 2 {
		checkRoutes(t, i, tag, "one", 0, priority, i == 0)
	}
	revision = channelsRevision(t)
	t.Run("failed second rebuild", func(t *testing.T) {
		fail := errors.New("ability insert failed")
		inserts := 0
		require.NoError(t, DB.Callback().Create().Before("gorm:create").Register("fail_tag_rebuild", func(tx *gorm.DB) {
			if tx.Statement.Schema.Name == "Ability" {
				inserts++
				if inserts == 2 {
					tx.AddError(fail)
				}
			}
		}))
		t.Cleanup(func() { require.NoError(t, DB.Callback().Create().Remove("fail_tag_rebuild")) })
		err := EditChannelByTag(tag, &destination, nil, new("two"), nil, new(int64(0)), nil, nil, nil)
		assert.ErrorIs(t, err, fail)
		assert.Equal(t, revision, channelsRevision(t))
		for i := range 2 {
			checkRoutes(t, i, tag, "one", 0, priority, i == 0)
		}
	})
	require.NoError(t, EditChannelByTag(tag, &destination, nil, new("two"), nil, new(int64(0)), nil, nil, nil))
	assert.Greater(t, channelsRevision(t), revision)
	for i := range 2 {
		checkRoutes(t, i, destination, "two", 0, 0, i == 0)
	}
	checkRoutes(t, 2, destination, "one", weight, priority, false)

	revision = channelsRevision(t)
	require.NoError(t, EditChannelByTag(tag, nil, nil, nil, nil, nil, new(uint(55)), nil, nil))
	assert.Equal(t, revision, channelsRevision(t), "the source tag no longer has any members")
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

func TestChannelCacheReloadPreservesLastGoodRoutes(t *testing.T) {
	useScheduledChannelDatabase(t)
	ch := Channel{Name: "cached", Models: "chat", Group: "default", Key: "first", Status: common.ChannelStatusEnabled}
	require.NoError(t, ch.Insert())
	require.NoError(t, ReloadChannelCache())
	require.True(t, IsChannelEnabledForGroupModel("default", "chat", ch.Id))
	require.NoError(t, DB.Model(&ch).Update("name", "pending").Error)

	for _, table := range []string{"channels", "abilities"} {
		t.Run(table, func(t *testing.T) {
			require.NoError(t, DB.Callback().Query().Before("gorm:query").Register("test:reload_failure", func(tx *gorm.DB) {
				if strings.HasSuffix(tx.Statement.Table, table) {
					tx.AddError(errors.New("unavailable"))
				}
			}))
			t.Cleanup(func() { require.NoError(t, DB.Callback().Query().Remove("test:reload_failure")) })
			require.ErrorContains(t, ReloadChannelCache(), "unavailable")
			cached, err := CacheGetChannel(ch.Id)
			require.NoError(t, err)
			assert.Equal(t, "cached", cached.Name)
			assert.True(t, IsChannelEnabledForGroupModel("default", "chat", ch.Id))
		})
	}
	t.Run("unexpected error", func(t *testing.T) {
		require.NoError(t, DB.Callback().Query().Before("gorm:query").Register("test:reload_panic", func(tx *gorm.DB) {
			panic("private cause")
		}))
		t.Cleanup(func() { require.NoError(t, DB.Callback().Query().Remove("test:reload_panic")) })
		err := ReloadChannelCache()
		require.ErrorContains(t, err, "panicked")
		assert.NotContains(t, err.Error(), "private cause")
		assert.True(t, IsChannelEnabledForGroupModel("default", "chat", ch.Id))
	})

	require.NoError(t, DB.Model(&ch).Update("models", "chat,missing").Error)
	require.NoError(t, ReloadChannelCache())
	assert.True(t, IsChannelEnabledForGroupModel("default", "missing", ch.Id))
	require.NoError(t, ch.DeleteAbilities())
	require.ErrorContains(t, ReloadChannelCache(), "missing ability group")
	assert.True(t, IsChannelEnabledForGroupModel("default", "chat", ch.Id))
	require.NoError(t, DB.Delete(&ch).Error)
	require.NoError(t, ReloadChannelCache())
	assert.False(t, IsChannelEnabledForGroupModel("default", "chat", ch.Id))
	_, err := CacheGetChannel(ch.Id)
	assert.Error(t, err)
}

func TestChannelCacheRevocationsSurviveFailedReload(t *testing.T) {
	useScheduledChannelDatabase(t)
	tag := "disabled"
	channels := []Channel{{Name: "removed"}, {Name: "disabled", Tag: &tag}, {Name: "active"},
		{Name: "managed"}, {Name: "plugin", Type: constant.ChannelTypeTaskPlugin}}
	for i := range channels {
		ch := &channels[i]
		ch.Models, ch.Group, ch.Key, ch.Status = "chat", "default", ch.Name, common.ChannelStatusEnabled
		require.NoError(t, ch.Insert())
	}
	require.NoError(t, ReloadChannelCache())
	require.NoError(t, channels[0].Delete())
	require.NoError(t, DisableChannelByTag(tag))
	_, err := UpdateChannelLocked(channels[3].Id, func(row *Channel) error {
		row.Status = common.ChannelStatusManuallyDisabled
		return nil
	})
	require.NoError(t, err)
	require.NoError(t, UpdateTaskPluginChannelLocked(channels[4].Id, func(row *Channel, _ []*Channel) error {
		row.Key = "rotated"
		row.Status = common.ChannelStatusManuallyDisabled
		return nil
	}))
	require.NoError(t, DB.Where("channel_id > ?", 0).Delete(&Ability{}).Error)
	require.Error(t, ReloadChannelCache())

	_, err = CacheGetChannel(channels[0].Id)
	assert.Error(t, err)
	disabled, err := CacheGetChannel(channels[1].Id)
	require.NoError(t, err)
	assert.Equal(t, common.ChannelStatusManuallyDisabled, disabled.Status)
	plugin, err := CacheGetChannel(channels[4].Id)
	require.NoError(t, err)
	assert.Equal(t, "rotated", plugin.Key)
	candidates, err := GetCandidateChannels("default", "chat", 0, nil, nil)
	require.NoError(t, err)
	require.Len(t, candidates, 1)
	assert.Equal(t, channels[2].Id, candidates[0].Id)
}

func TestChannelForTaskPolling(t *testing.T) {
	useScheduledChannelDatabase(t)
	require.NoError(t, ReloadChannelCache())
	channel := Channel{Name: "gateway", Type: constant.ChannelTypeNewAPI, Models: "chat", Group: "default", Key: "first\nsecond",
		ChannelInfo: ChannelInfo{IsMultiKey: true, MultiKeySize: 2}}
	require.NoError(t, channel.Insert())

	// A primary lookup on a cache miss may diagnose the row, never supply a key.
	got, err := ChannelForTaskPolling(channel.Id)
	require.ErrorIs(t, err, ErrPollingChannelUnavailable)
	assert.Nil(t, got)
	require.NoError(t, DB.Model(&channel).Update("status", common.ChannelStatusManuallyDisabled).Error)
	_, err = ChannelForTaskPolling(channel.Id)
	assert.ErrorIs(t, err, ErrPollingChannelDisabled)
	require.NoError(t, DB.Model(&channel).Update("status", common.ChannelStatusEnabled).Error)
	require.NoError(t, ReloadChannelCache())

	task := &Task{ChannelId: channel.Id, PrivateData: TaskPrivateData{Key: "second"}}
	got, err = ChannelForTaskPolling(channel.Id)
	require.NoError(t, err)
	key, err := got.TaskPollingKey(task)
	require.NoError(t, err)
	assert.Equal(t, "second", key)
	require.True(t, UpdateChannelStatus(channel.Id, "second", common.ChannelStatusAutoDisabled, "disabled"))
	_, err = got.TaskPollingKey(task)
	assert.ErrorIs(t, err, ErrPollingKeyRevoked, "a long-running poll cannot keep using its original snapshot")
	got, err = ChannelForTaskPolling(channel.Id)
	require.NoError(t, err)
	key, err = got.TaskPollingKey(task)
	assert.ErrorIs(t, err, ErrPollingKeyRevoked)
	assert.Empty(t, key)
	task.PrivateData.Key = "first"
	key, err = got.TaskPollingKey(task)
	require.NoError(t, err)
	assert.Equal(t, "first", key)

	// A failed routing reload must not prolong a revoked channel credential.
	require.NoError(t, channel.DeleteAbilities())
	require.Error(t, ReloadChannelCache())
	_, err = ChannelForTaskPolling(channel.Id)
	require.NoError(t, err, "an unchanged credential is still usable")
	t.Run("authorization cannot be verified", func(t *testing.T) {
		require.NoError(t, DB.Callback().Query().Before("gorm:query").Register("test:poll_read_error", func(tx *gorm.DB) {
			tx.AddError(errors.New("unavailable"))
		}))
		t.Cleanup(func() { require.NoError(t, DB.Callback().Query().Remove("test:poll_read_error")) })
		ch, err := ChannelForTaskPolling(channel.Id)
		require.ErrorIs(t, err, ErrPollingChannelUnavailable)
		assert.Nil(t, ch)
	})
	require.NoError(t, DB.Model(&channel).Update("key", "changed").Error)
	require.Error(t, ReloadChannelCache())
	got, err = ChannelForTaskPolling(channel.Id)
	require.ErrorIs(t, err, ErrPollingKeyRevoked)
	assert.Nil(t, got)
	require.NoError(t, DB.Model(&channel).Update("status", common.ChannelStatusAutoDisabled).Error)
	for _, enabled := range []bool{true, false} {
		common.MemoryCacheEnabled = enabled
		_, err = ChannelForTaskPolling(channel.Id)
		assert.ErrorIs(t, err, ErrPollingChannelDisabled)
		_, err = ChannelForTaskPolling(channel.Id + 1)
		assert.ErrorIs(t, err, ErrPollingChannelMissing)
	}
}

func TestTaskPollingKeyPreservesSubmittingIdentity(t *testing.T) {
	previous := common.MemoryCacheEnabled
	common.MemoryCacheEnabled = false
	t.Cleanup(func() { common.MemoryCacheEnabled = previous })
	for _, tc := range []struct {
		name    string
		channel Channel
		stored  string
		want    string
	}{
		{"single key", Channel{Type: constant.ChannelTypeGemini, Key: "current"}, "current", "current"},
		{"rotated", Channel{Type: constant.ChannelTypeGemini, Key: "current"}, "expired", ""},
		{"legacy gateway token", Channel{Type: constant.ChannelTypeNewAPI, Key: "token"}, "", "token"},
		{"legacy gateway token list", Channel{Type: constant.ChannelTypeNewAPI, Key: "one\ntwo", ChannelInfo: ChannelInfo{IsMultiKey: true}}, "", ""},
		{"legacy gateway disabled token", Channel{Type: constant.ChannelTypeNewAPI, Key: "one", ChannelInfo: ChannelInfo{IsMultiKey: true, MultiKeyStatusList: map[int]int{0: common.ChannelStatusAutoDisabled}}}, "", ""},
		{"legacy gateway unmarked token list", Channel{Type: constant.ChannelTypeNewAPI, Key: "one\ntwo"}, "", ""},
		{"legacy gateway array", Channel{Type: constant.ChannelTypeNewAPI, Key: `["one","two"]`}, "", ""},
		{"legacy gateway missing token", Channel{Type: constant.ChannelTypeNewAPI}, "", ""},
		{"vertex account", Channel{Type: constant.ChannelTypeVertexAi, Key: `[{"id":1},{"id":2}]`, ChannelInfo: ChannelInfo{IsMultiKey: true}}, `{"id":2}`, `{"id":2}`},
		{"plugin selects its account", Channel{Type: constant.ChannelTypeTaskPlugin, Key: "accounts"}, "", "accounts"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.channel.Status = common.ChannelStatusEnabled
			got, err := tc.channel.TaskPollingKey(&Task{PrivateData: TaskPrivateData{Key: tc.stored}})
			if tc.want == "" {
				require.ErrorIs(t, err, ErrPollingKeyRevoked)
				if tc.stored != "" {
					assert.NotContains(t, err.Error(), tc.stored)
				}
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.want, got)
		})
	}
	t.Run("plugin account status", func(t *testing.T) {
		first, err := (jsplugin.Credential{Plugin: "vendor", AccountID: "a"}).Line()
		require.NoError(t, err)
		second, err := (jsplugin.Credential{Plugin: "vendor", AccountID: "b"}).Line()
		require.NoError(t, err)
		channel := Channel{Type: constant.ChannelTypeTaskPlugin, Status: common.ChannelStatusEnabled, Key: first + "\n" + second,
			ChannelInfo: ChannelInfo{IsMultiKey: true, MultiKeySize: 2, MultiKeyStatusList: map[int]int{0: common.ChannelStatusManuallyDisabled}}}
		channel.SetSetting(dto.ChannelSettings{TaskPluginKey: "vendor"})
		for _, account := range []string{"", "a", "missing"} {
			key, err := channel.TaskPollingKey(&Task{PrivateData: TaskPrivateData{CredentialAccount: account}})
			assert.ErrorIs(t, err, ErrPollingKeyRevoked)
			assert.Empty(t, key)
		}
		task := &Task{PrivateData: TaskPrivateData{CredentialAccount: "b"}}
		key, err := channel.TaskPollingKey(task)
		require.NoError(t, err)
		assert.Equal(t, channel.Key, key)
		channel.Key = "replacement-static"
		key, err = channel.TaskPollingKey(task)
		assert.ErrorIs(t, err, ErrPollingKeyRevoked)
		assert.Empty(t, key)
		channel.Type = constant.ChannelTypeNewAPI
		key, err = channel.TaskPollingKey(task)
		assert.ErrorIs(t, err, ErrPollingKeyRevoked)
		assert.Empty(t, key)
	})
}

func TestChannelCacheReloadRacesWithDisableAndRotation(t *testing.T) {
	useScheduledChannelDatabase(t)
	single := Channel{Name: "single", Models: "chat", Group: "default", Key: "first", Status: common.ChannelStatusEnabled}
	multi := Channel{Name: "multi", Models: "chat", Group: "default", Key: "a\nb", Status: common.ChannelStatusEnabled,
		ChannelInfo: ChannelInfo{IsMultiKey: true, MultiKeySize: 2, MultiKeyMode: constant.MultiKeyModePolling}}
	rotated := Channel{Name: "rotated", Models: "chat", Group: "default", Key: "old", Status: common.ChannelStatusEnabled}
	require.NoError(t, single.Insert())
	require.NoError(t, multi.Insert())
	require.NoError(t, rotated.Insert())
	require.NoError(t, ReloadChannelCache())

	// The reload has read all rows. Commit the changes before letting it publish.
	var disabled atomic.Bool
	require.NoError(t, DB.Callback().Query().After("gorm:query").Register("test:disable_during_reload", func(tx *gorm.DB) {
		if !strings.HasSuffix(tx.Statement.Table, "channels") || !disabled.CompareAndSwap(false, true) {
			return
		}
		require.True(t, UpdateChannelStatus(single.Id, single.Key, common.ChannelStatusAutoDisabled, "disabled"))
		require.True(t, UpdateChannelStatus(multi.Id, "a", common.ChannelStatusAutoDisabled, "disabled"))
		require.NoError(t, DB.Model(&rotated).Update("key", "new").Error)
		CacheUpdateChannelKey(rotated.Id, "new")
	}))
	t.Cleanup(func() { require.NoError(t, DB.Callback().Query().Remove("test:disable_during_reload")) })
	require.NoError(t, ReloadChannelCache())
	require.True(t, disabled.Load())
	assert.False(t, IsChannelEnabledForGroupModel("default", "chat", single.Id))
	cached, err := CacheGetChannel(multi.Id)
	require.NoError(t, err)
	key, _, keyErr := cached.GetNextEnabledKey()
	require.Nil(t, keyErr)
	assert.Equal(t, "b", key)
	cached, err = CacheGetChannel(rotated.Id)
	require.NoError(t, err)
	assert.Equal(t, "new", cached.Key)
}

func TestUpdateChannelStatusRollsBackAbilityFailure(t *testing.T) {
	useScheduledChannelDatabase(t)
	channel := Channel{Name: "single", Models: "chat", Group: "default", Key: "first", Status: common.ChannelStatusEnabled}
	require.NoError(t, channel.Insert())
	require.NoError(t, ReloadChannelCache())
	before := channelsRevision(t)
	require.NoError(t, DB.Callback().Update().Before("gorm:update").Register("test:reject_ability", func(tx *gorm.DB) {
		if strings.HasSuffix(tx.Statement.Table, "abilities") {
			tx.AddError(gorm.ErrInvalidTransaction)
		}
	}))
	t.Cleanup(func() { require.NoError(t, DB.Callback().Update().Remove("test:reject_ability")) })
	assert.False(t, UpdateChannelStatus(channel.Id, channel.Key, common.ChannelStatusAutoDisabled, "failure"))
	assert.Equal(t, before, channelsRevision(t))
	var stored Channel
	require.NoError(t, DB.First(&stored, channel.Id).Error)
	assert.Equal(t, common.ChannelStatusEnabled, stored.Status)
	assert.True(t, IsChannelEnabledForGroupModel("default", "chat", channel.Id))
}

func TestChannelCacheRejectsFailedStatusCommit(t *testing.T) {
	useScheduledChannelDatabase(t)
	ch := Channel{Name: "multi", Models: "chat", Group: "default", Key: "a\nb", Status: common.ChannelStatusEnabled,
		ChannelInfo: ChannelInfo{IsMultiKey: true, MultiKeySize: 2, MultiKeyMode: constant.MultiKeyModePolling}}
	require.NoError(t, ch.Insert())
	require.NoError(t, ReloadChannelCache())
	before := channelsRevision(t)
	// Roll back the transaction after UPDATE succeeds so the subsequent commit fails.
	require.NoError(t, DB.Callback().Update().After("gorm:update").Register("test:rollback_before_commit", func(tx *gorm.DB) {
		if strings.HasSuffix(tx.Statement.Table, "abilities") {
			require.NoError(t, tx.Statement.ConnPool.(gorm.TxCommitter).Rollback())
		}
	}))
	t.Cleanup(func() { require.NoError(t, DB.Callback().Update().Remove("test:rollback_before_commit")) })
	assert.False(t, UpdateChannelStatus(ch.Id, "", common.ChannelStatusManuallyDisabled, "manual"))
	assert.Equal(t, before, channelsRevision(t))
	assert.True(t, IsChannelEnabledForGroupModel("default", "chat", ch.Id))
	var ability Ability
	require.NoError(t, DB.Where("channel_id = ?", ch.Id).First(&ability).Error)
	assert.True(t, ability.Enabled)
}

func TestChannelCachePollingDuringReload(t *testing.T) {
	useScheduledChannelDatabase(t)
	ch := Channel{Name: "polling", Models: "chat", Group: "default", Key: "a\nb", Status: common.ChannelStatusEnabled,
		ChannelInfo: ChannelInfo{IsMultiKey: true, MultiKeySize: 2, MultiKeyMode: constant.MultiKeyModePolling}}
	require.NoError(t, ch.Insert())
	require.NoError(t, ReloadChannelCache())
	require.NoError(t, DB.Model(&ch).Update("name", "new").Error)
	require.NoError(t, DB.Callback().Query().After("gorm:query").Register("test:poll_during_reload", func(tx *gorm.DB) {
		if !strings.HasSuffix(tx.Statement.Table, "abilities") {
			return
		}
		cached, err := CacheGetChannel(ch.Id)
		require.NoError(t, err)
		key, _, keyErr := cached.GetNextEnabledKey()
		require.Nil(t, keyErr)
		assert.Equal(t, "a", key)
	}))
	t.Cleanup(func() { require.NoError(t, DB.Callback().Query().Remove("test:poll_during_reload")) })
	require.NoError(t, ReloadChannelCache())
	cached, err := CacheGetChannel(ch.Id)
	require.NoError(t, err)
	assert.Equal(t, "new", cached.Name)
	key, _, keyErr := cached.GetNextEnabledKey()
	require.Nil(t, keyErr)
	assert.Equal(t, "b", key)
}

func TestChannelCacheRepeatedCredentialChanges(t *testing.T) {
	useScheduledChannelDatabase(t)
	ch := Channel{Name: "rotating", Models: "chat", Group: "default", Key: "old", Status: common.ChannelStatusEnabled}
	require.NoError(t, ch.Insert())
	require.NoError(t, ReloadChannelCache())
	keys := []string{"first", "second"}
	require.NoError(t, DB.Callback().Query().After("gorm:query").Register("test:rotate_during_reload", func(tx *gorm.DB) {
		if !strings.HasSuffix(tx.Statement.Table, "abilities") || len(keys) == 0 {
			return
		}
		require.NoError(t, DB.Model(&ch).Update("key", keys[0]).Error)
		CacheUpdateChannelKey(ch.Id, keys[0])
		keys = keys[1:]
	}))
	t.Cleanup(func() { require.NoError(t, DB.Callback().Query().Remove("test:rotate_during_reload")) })
	require.Error(t, ReloadChannelCache())
	cached, err := CacheGetChannel(ch.Id)
	require.NoError(t, err)
	assert.Equal(t, "second", cached.Key)
	require.NoError(t, ReloadChannelCache())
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
func TestUpdateChannelStatusNotifiesWholeChannelChanges(t *testing.T) {
	for _, cacheEnabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("cache=%t", cacheEnabled), func(t *testing.T) {
			useScheduledChannelDatabase(t)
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
				{name: "last key disables the channel", id: multi.Id, usingKey: "key-b", status: common.ChannelStatusAutoDisabled, bump: true},
				{name: "a request disables a single-key channel", id: single.Id, usingKey: "key-a", status: common.ChannelStatusAutoDisabled, bump: true},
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
			channel := Channel{Type: constant.ChannelTypeTaskPlugin, Name: t.Name(), Key: "key-a\nkey-b", Status: common.ChannelStatusEnabled, Models: "status-model", Group: "default",
				ChannelInfo: ChannelInfo{IsMultiKey: true, MultiKeySize: 2}}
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
	useScheduledChannelDatabase(t)

	ch := Channel{
		Name:   "recover_100%!ch",
		Key:    "sk-recover",
		Status: common.ChannelStatusEnabled,
		Models: "recover_model_100%,other-model,gpt-4o,a%_!",
		Group:  "default",
	}
	require.NoError(t, ch.Insert())
	other := Channel{
		Name:   "recoverX1000Xch",
		Key:    "sk-other",
		Status: common.ChannelStatusEnabled,
		Models: "recoverXmodelX1000,aXYZ!",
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
	for _, term := range []string{"gpt", "gpt-4o", "a%_!", "other-model"} {
		found, err := SearchChannels("", "default", term, true)
		require.NoError(t, err)
		require.Len(t, found, 1, term)
		assert.Equal(t, ch.Id, found[0].Id)
	}
}

func TestChannelSelectionAfterRevocation(t *testing.T) {
	useScheduledChannelDatabase(t)
	for _, cache := range []bool{false, true} {
		for _, mode := range []constant.MultiKeyMode{constant.MultiKeyModePolling, constant.MultiKeyModeRandom} {
			t.Run(fmt.Sprintf("cache=%t/mode=%s", cache, mode), func(t *testing.T) {
				common.MemoryCacheEnabled = cache
				ch := Channel{Key: "a\nb\nc", Name: "multi", Models: "chat", Group: "default",
					ChannelInfo: ChannelInfo{IsMultiKey: true, MultiKeySize: 3, MultiKeyMode: mode,
						MultiKeyStatusList: map[int]int{2: common.ChannelStatusManuallyDisabled}}}
				require.NoError(t, ch.Insert())
				require.NoError(t, ReloadChannelCache())
				old, err := CacheGetChannel(ch.Id)
				require.NoError(t, err)
				require.True(t, UpdateChannelStatus(ch.Id, "a", common.ChannelStatusAutoDisabled, "revoked"))
				key, index, keyErr := old.GetNextEnabledKey()
				require.Nil(t, keyErr)
				assert.Equal(t, "b", key)
				assert.Equal(t, 1, index)
				stored, err := GetChannelById(ch.Id, true)
				require.NoError(t, err)
				assert.Equal(t, common.ChannelStatusAutoDisabled, stored.ChannelInfo.MultiKeyStatusList[0])
				assert.Equal(t, "revoked", stored.ChannelInfo.MultiKeyDisabledReason[0])
				live, err := CacheGetChannel(ch.Id)
				require.NoError(t, err)
				if mode == constant.MultiKeyModePolling {
					assert.Equal(t, 2, live.ChannelInfo.MultiKeyPollingIndex)
				}
				require.True(t, UpdateChannelStatus(ch.Id, "b", common.ChannelStatusAutoDisabled, "revoked"))
				key, _, keyErr = old.GetNextEnabledKey()
				require.NotNil(t, keyErr)
				assert.Empty(t, key)
			})
		}
	}
}

func TestChannelCacheFailedReloadRejectsRemoteRevocations(t *testing.T) {
	useScheduledChannelDatabase(t)
	ch := Channel{Name: "channel", Key: "first", Models: "chat", Group: "default"}
	require.NoError(t, ch.Insert())
	require.NoError(t, ReloadChannelCache())
	old, err := CacheGetChannel(ch.Id)
	require.NoError(t, err)
	var fail bool
	require.NoError(t, DB.Callback().Query().Before("gorm:query").Register("test:remote_failure", func(tx *gorm.DB) {
		if fail || strings.HasSuffix(tx.Statement.Table, "abilities") {
			tx.AddError(errors.New("unavailable"))
		}
	}))
	require.NoError(t, DB.Model(&ch).Update("key", "second").Error)
	require.Error(t, ReloadChannelCache())
	for _, mode := range []string{"rotated", "disabled", "deleted", "unavailable"} {
		t.Run(mode, func(t *testing.T) {
			switch mode {
			case "disabled":
				require.NoError(t, DB.Model(&ch).Updates(map[string]any{"key": "first", "status": common.ChannelStatusManuallyDisabled}).Error)
			case "deleted":
				require.NoError(t, DB.Delete(&ch).Error)
			case "unavailable":
				fail = true
			}
			candidates, err := GetCandidateChannels("default", "chat", 0, nil, nil)
			if fail {
				assert.Error(t, err)
			}
			assert.Empty(t, candidates)
			key, _, keyErr := old.GetNextEnabledKey()
			assert.NotNil(t, keyErr)
			assert.Empty(t, key)
		})
	}
	fail = false
	require.NoError(t, DB.Callback().Query().Remove("test:remote_failure"))
	ch.Key, ch.Status = "restored", common.ChannelStatusEnabled
	require.NoError(t, DB.Create(&ch).Error)
	require.NoError(t, ReloadChannelCache())
	current, err := GetRandomSatisfiedChannel("default", "chat", 0, nil)
	require.NoError(t, err)
	require.NotNil(t, current)
	key, _, keyErr := current.GetNextEnabledKey()
	require.Nil(t, keyErr)
	assert.Equal(t, "restored", key)
	key, _, keyErr = old.GetNextEnabledKey()
	assert.NotNil(t, keyErr)
	assert.Empty(t, key)
}

func TestChannelStatusWritesRollBackOnAbilityFailure(t *testing.T) {
	useScheduledChannelDatabase(t)
	for _, kind := range []string{"managed", "login", "scheduled", "tag-disable", "tag-enable"} {
		t.Run(kind, func(t *testing.T) {
			tag := "test-" + kind
			ch := Channel{Type: constant.ChannelTypeTaskPlugin, Name: kind, Key: "before", Group: "default", Models: kind, Tag: &tag, Status: common.ChannelStatusEnabled}
			if kind == "tag-enable" {
				ch.Status = common.ChannelStatusManuallyDisabled
			}
			require.NoError(t, ch.Insert())
			require.NoError(t, ReloadChannelCache())
			before := channelsRevision(t)
			fail := true
			require.NoError(t, DB.Callback().Update().Before("gorm:update").Register("test:reject_status", func(tx *gorm.DB) {
				if fail && strings.HasSuffix(tx.Statement.Table, "abilities") {
					tx.AddError(gorm.ErrInvalidTransaction)
				}
			}))
			t.Cleanup(func() { require.NoError(t, DB.Callback().Update().Remove("test:reject_status")) })
			change := func(stored *Channel) error {
				stored.Status = common.ChannelStatusManuallyDisabled
				stored.Key = "after"
				return nil
			}
			write := func() error {
				switch kind {
				case "tag-disable":
					return DisableChannelByTag(tag)
				case "tag-enable":
					return EnableChannelByTag(tag)
				case "login":
					return UpdateTaskPluginChannelLocked(ch.Id, func(row *Channel, _ []*Channel) error { return change(row) })
				case "scheduled":
					_, err := UpdateScheduledChannelLocked(t.Context(), ch.Id, change)
					return err
				default:
					_, err := UpdateChannelLocked(ch.Id, change)
					return err
				}
			}
			require.ErrorIs(t, write(), gorm.ErrInvalidTransaction)
			assert.Equal(t, before, channelsRevision(t))
			stored, err := GetChannelById(ch.Id, true)
			require.NoError(t, err)
			assert.Equal(t, ch.Status, stored.Status)
			assert.Equal(t, ch.Key, stored.Key)
			cached, err := CacheGetChannel(ch.Id)
			require.NoError(t, err)
			assert.Equal(t, ch.Status, cached.Status)
			assert.Equal(t, ch.Key, cached.Key)
			fail = false
			require.NoError(t, write())
			var ability Ability
			require.NoError(t, DB.Where("channel_id = ?", ch.Id).First(&ability).Error)
			assert.Equal(t, kind == "tag-enable", ability.Enabled)
			assert.NotEqual(t, before, channelsRevision(t))
		})
	}
}

func TestChannelRoutingListsTrimSpacesForSelection(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "channel-trim.db")), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	previousDB, previousType, previousCache := DB, common.MainDatabaseType(), common.MemoryCacheEnabled
	DB = db
	common.SetMainDatabaseType(common.DatabaseTypeSQLite)
	common.MemoryCacheEnabled = true
	initCol()
	t.Cleanup(func() {
		DB = previousDB
		common.SetMainDatabaseType(previousType)
		common.MemoryCacheEnabled = previousCache
		initCol()
		require.NoError(t, sqlDB.Close())
	})
	require.NoError(t, db.AutoMigrate(&Channel{}, &Ability{}, &SystemTask{}))

	channel := &Channel{
		Name: "trim-channel", Status: common.ChannelStatusEnabled, Key: "sk-trim",
		Models: "gpt-4o, gpt-4.1", Group: "default, vip",
	}
	require.NoError(t, channel.Insert())
	require.Equal(t, "gpt-4o,gpt-4.1", channel.Models)
	require.Equal(t, "default,vip", channel.Group)

	var abilities []Ability
	require.NoError(t, db.Where("channel_id = ?", channel.Id).Find(&abilities).Error)
	require.NotEmpty(t, abilities)
	for _, ability := range abilities {
		assert.Equal(t, strings.TrimSpace(ability.Group), ability.Group)
		assert.Equal(t, strings.TrimSpace(ability.Model), ability.Model)
	}

	require.NoError(t, ReloadChannelCache())
	candidates, err := GetCandidateChannels("vip", "gpt-4.1", 0, nil, nil)
	require.NoError(t, err)
	require.Len(t, candidates, 1)
	assert.Equal(t, channel.Id, candidates[0].Id)
}

func TestOverlappingChannelsAndGroupsShareTheSameModel(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "channel-overlap.db")), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	previousDB, previousType, previousCache := DB, common.MainDatabaseType(), common.MemoryCacheEnabled
	DB = db
	common.SetMainDatabaseType(common.DatabaseTypeSQLite)
	common.MemoryCacheEnabled = true
	initCol()
	t.Cleanup(func() {
		DB = previousDB
		common.SetMainDatabaseType(previousType)
		common.MemoryCacheEnabled = previousCache
		initCol()
		require.NoError(t, sqlDB.Close())
	})
	require.NoError(t, db.AutoMigrate(&Channel{}, &Ability{}, &SystemTask{}))

	first := &Channel{
		Name: "overlap-a", Status: common.ChannelStatusEnabled, Key: "sk-a",
		Models: "gpt-4o", Group: "default,vip",
	}
	second := &Channel{
		Name: "overlap-b", Status: common.ChannelStatusEnabled, Key: "sk-b",
		Models: "gpt-4o", Group: "vip,svip",
	}
	require.NoError(t, first.Insert())
	require.NoError(t, second.Insert())
	require.NoError(t, ReloadChannelCache())

	defaultCandidates, err := GetCandidateChannels("default", "gpt-4o", 0, nil, nil)
	require.NoError(t, err)
	require.Len(t, defaultCandidates, 1)
	assert.Equal(t, first.Id, defaultCandidates[0].Id)

	vipCandidates, err := GetCandidateChannels("vip", "gpt-4o", 0, nil, nil)
	require.NoError(t, err)
	require.Len(t, vipCandidates, 2)
	assert.ElementsMatch(t, []int{first.Id, second.Id}, []int{vipCandidates[0].Id, vipCandidates[1].Id})

	svipCandidates, err := GetCandidateChannels("svip", "gpt-4o", 0, nil, nil)
	require.NoError(t, err)
	require.Len(t, svipCandidates, 1)
	assert.Equal(t, second.Id, svipCandidates[0].Id)
}

func TestIsChannelEnabledForGroupModelMatchesASCIICase(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "channel-case.db")), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	previousDB, previousType, previousCache := DB, common.MainDatabaseType(), common.MemoryCacheEnabled
	DB = db
	common.SetMainDatabaseType(common.DatabaseTypeSQLite)
	initCol()
	t.Cleanup(func() {
		DB = previousDB
		common.SetMainDatabaseType(previousType)
		common.MemoryCacheEnabled = previousCache
		initCol()
		require.NoError(t, sqlDB.Close())
	})
	require.NoError(t, db.AutoMigrate(&Channel{}, &Ability{}, &SystemTask{}))

	channel := &Channel{
		Name: "case-channel", Status: common.ChannelStatusEnabled, Key: "sk-case",
		Models: "GPT-4o", Group: "default",
	}
	require.NoError(t, channel.Insert())

	common.MemoryCacheEnabled = false
	assert.True(t, IsChannelEnabledForGroupModel("default", "gpt-4o", channel.Id))
	assert.True(t, IsChannelEnabledForGroupModel("default", "GPT-4o", channel.Id))

	common.MemoryCacheEnabled = true
	require.NoError(t, ReloadChannelCache())
	assert.True(t, IsChannelEnabledForGroupModel("default", "gpt-4o", channel.Id))
	assert.True(t, IsChannelEnabledForGroupModel("default", "GPT-4o", channel.Id))
}

func TestCachedChannelCandidatesMatchFoldedThinkingSuffix(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "channel-cache-fold.db")), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	previousDB, previousType, previousCache := DB, common.MainDatabaseType(), common.MemoryCacheEnabled
	DB = db
	common.SetMainDatabaseType(common.DatabaseTypeSQLite)
	common.MemoryCacheEnabled = true
	initCol()
	t.Cleanup(func() {
		DB = previousDB
		common.SetMainDatabaseType(previousType)
		common.MemoryCacheEnabled = previousCache
		initCol()
		require.NoError(t, sqlDB.Close())
	})
	require.NoError(t, db.AutoMigrate(&Channel{}, &Ability{}, &SystemTask{}))

	channel := &Channel{
		Name: "cache-fold", Status: common.ChannelStatusEnabled, Key: "sk-fold",
		Models: "gpt-4o", Group: "default",
	}
	require.NoError(t, channel.Insert())
	require.NoError(t, ReloadChannelCache())

	candidates, err := GetCandidateChannels("default", "GPT-4o@thinking:on", 0, nil, nil)
	require.NoError(t, err)
	require.Len(t, candidates, 1)
	assert.Equal(t, channel.Id, candidates[0].Id)
}

func TestFastGPTRetiredDefaultBaseURLRewritesToCurrentCloudAPI(t *testing.T) {
	retired := "https://fastgpt.run/api/openapi"
	channel := Channel{Type: constant.ChannelTypeFastGPT, BaseURL: &retired}
	assert.Equal(t, "https://cloud.fastgpt.io/api", channel.GetBaseURL())

	custom := "https://fastgpt.example/api"
	channel.BaseURL = &custom
	assert.Equal(t, custom, channel.GetBaseURL())
}

func TestNilOrEmptyBaseURLUsesBuiltInDefault(t *testing.T) {
	nilChannel := Channel{Type: constant.ChannelTypeOpenAI}
	assert.Equal(t, "https://api.openai.com", nilChannel.GetBaseURL())

	empty := ""
	emptyChannel := Channel{Type: constant.ChannelTypeOpenAI, BaseURL: &empty}
	assert.Equal(t, "https://api.openai.com", emptyChannel.GetBaseURL())
}

func TestInsertNilBaseURLReadsBuiltInDefault(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "channel-nil-base.db")), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	previousDB, previousType := DB, common.MainDatabaseType()
	DB = db
	common.SetMainDatabaseType(common.DatabaseTypeSQLite)
	initCol()
	t.Cleanup(func() {
		DB = previousDB
		common.SetMainDatabaseType(previousType)
		initCol()
		require.NoError(t, sqlDB.Close())
	})
	require.NoError(t, db.AutoMigrate(&Channel{}, &Ability{}, &SystemTask{}))

	channel := &Channel{
		Name: "nil-base", Status: common.ChannelStatusEnabled, Key: "sk-nil",
		Models: "gpt-4o", Group: "default", Type: constant.ChannelTypeOpenAI,
	}
	require.NoError(t, channel.Insert())

	var stored Channel
	require.NoError(t, db.First(&stored, channel.Id).Error)
	assert.Equal(t, "https://api.openai.com", stored.GetBaseURL())
}

func TestRepairChannelRoutingListsRebuildsMissingGroupAbilities(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			var driver gorm.Dialector
			dbType := common.DatabaseTypeSQLite
			switch dialect {
			case "sqlite":
				driver = sqlite.Open(filepath.Join(t.TempDir(), "channel-repair-abilities.db"))
			case "mysql":
				adminDSN := strings.TrimSpace(os.Getenv("TEST_MYSQL_DSN"))
				if adminDSN == "" {
					t.Skip("TEST_MYSQL_DSN is not configured")
				}
				admin, err := gorm.Open(mysql.Open(adminDSN), &gorm.Config{})
				require.NoError(t, err)
				adminSQL, err := admin.DB()
				require.NoError(t, err)
				dbName := fmt.Sprintf("newapi_repair_abilities_%d", time.Now().UnixNano())
				require.NoError(t, admin.Exec("CREATE DATABASE `"+dbName+"` CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci").Error)
				t.Cleanup(func() {
					_ = admin.Exec("DROP DATABASE IF EXISTS `" + dbName + "`").Error
					require.NoError(t, adminSQL.Close())
				})
				config, err := sqlmysql.ParseDSN(adminDSN)
				require.NoError(t, err)
				config.DBName = dbName
				driver = mysql.Open(config.FormatDSN())
				dbType = common.DatabaseTypeMySQL
			case "postgres":
				adminDSN := strings.TrimSpace(os.Getenv("TEST_POSTGRES_DSN"))
				if adminDSN == "" {
					t.Skip("TEST_POSTGRES_DSN is not configured")
				}
				admin, err := gorm.Open(postgres.Open(adminDSN), &gorm.Config{})
				require.NoError(t, err)
				adminSQL, err := admin.DB()
				require.NoError(t, err)
				dbName := fmt.Sprintf("newapi_repair_abilities_%d", time.Now().UnixNano())
				require.NoError(t, admin.Exec("CREATE DATABASE "+dbName).Error)
				t.Cleanup(func() {
					_ = admin.Exec("DROP DATABASE IF EXISTS " + dbName + " WITH (FORCE)").Error
					require.NoError(t, adminSQL.Close())
				})
				driver = postgres.Open(strings.Replace(adminDSN, "/postgres?", "/"+dbName+"?", 1))
				dbType = common.DatabaseTypePostgreSQL
			}
			db, err := gorm.Open(driver, &gorm.Config{})
			require.NoError(t, err)
			sqlDB, err := db.DB()
			require.NoError(t, err)
			previousDB, previousType := DB, common.MainDatabaseType()
			DB = db
			common.SetMainDatabaseType(dbType)
			initCol()
			t.Cleanup(func() {
				DB = previousDB
				common.SetMainDatabaseType(previousType)
				initCol()
				require.NoError(t, sqlDB.Close())
			})
			require.NoError(t, db.AutoMigrate(&Channel{}, &Ability{}))

			channel := Channel{
				Name: "shared", Status: common.ChannelStatusEnabled, Key: "sk-shared",
				Models: "gpt-4o", Group: "default,vip", Type: constant.ChannelTypeOpenAI,
			}
			require.NoError(t, db.Create(&channel).Error)
			require.NoError(t, db.Create(&Ability{
				Group: "default", Model: "gpt-4o", ChannelId: channel.Id, Enabled: true,
			}).Error)

			require.NoError(t, repairChannelRoutingLists())

			var groups []string
			require.NoError(t, db.Model(&Ability{}).Where("channel_id = ?", channel.Id).Order(commonGroupCol).Pluck(commonGroupCol, &groups).Error)
			assert.Equal(t, []string{"default", "vip"}, groups)
		})
	}
}

func TestUpdateChannelOmittingGroupKeepsStoredGroups(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "channel-omit-group.db")), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	previousDB, previousType := DB, common.MainDatabaseType()
	DB = db
	common.SetMainDatabaseType(common.DatabaseTypeSQLite)
	initCol()
	t.Cleanup(func() {
		DB = previousDB
		common.SetMainDatabaseType(previousType)
		initCol()
		require.NoError(t, sqlDB.Close())
	})
	require.NoError(t, db.AutoMigrate(&Channel{}, &Ability{}, &SystemTask{}))

	channel := &Channel{
		Name: "vip-only", Status: common.ChannelStatusEnabled, Key: "sk-vip",
		Models: "gpt-4o", Group: "vip", Type: constant.ChannelTypeOpenAI,
	}
	require.NoError(t, channel.Insert())

	patch := Channel{Id: channel.Id, Name: "renamed", Key: channel.Key, Type: channel.Type}
	require.NoError(t, patch.Update())

	var stored Channel
	require.NoError(t, db.First(&stored, channel.Id).Error)
	assert.Equal(t, "renamed", stored.Name)
	assert.Equal(t, "vip", stored.Group)
	assert.Equal(t, "gpt-4o", stored.Models)
}

func TestMigrateChannelGroupListToTextSQLiteFreshAndIdempotent(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "channel-group-fresh.db")), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	previousDB, previousType := DB, common.MainDatabaseType()
	DB = db
	common.SetMainDatabaseType(common.DatabaseTypeSQLite)
	initCol()
	t.Cleanup(func() {
		DB = previousDB
		common.SetMainDatabaseType(previousType)
		initCol()
		require.NoError(t, sqlDB.Close())
	})
	require.NoError(t, db.AutoMigrate(&Channel{}, &Ability{}, &SystemTask{}))
	require.NoError(t, migrateChannelGroupListToText())
	require.NoError(t, db.AutoMigrate(&Channel{}, &Ability{}, &SystemTask{}))
	require.NoError(t, migrateChannelGroupListToText())

	longGroups := "default,vip,svip,enterprise,education,research,internal,partner,ops"
	require.Greater(t, len(longGroups), 64)
	channel := Channel{Name: "fresh-groups", Status: common.ChannelStatusEnabled, Key: "sk-fresh", Models: "gpt-4o", Group: longGroups}
	require.NoError(t, channel.Insert())
	var stored Channel
	require.NoError(t, db.First(&stored, channel.Id).Error)
	assert.Equal(t, longGroups, stored.Group)
}

func TestMigrateChannelGroupListToTextPostgres(t *testing.T) {
	adminDSN := strings.TrimSpace(os.Getenv("TEST_POSTGRES_DSN"))
	if adminDSN == "" {
		t.Skip("TEST_POSTGRES_DSN is not configured")
	}
	admin, err := gorm.Open(postgres.Open(adminDSN), &gorm.Config{})
	require.NoError(t, err)
	adminSQL, err := admin.DB()
	require.NoError(t, err)
	dbName := fmt.Sprintf("newapi_group_migrate_%d", time.Now().UnixNano())
	require.NoError(t, admin.Exec("CREATE DATABASE "+dbName).Error)
	t.Cleanup(func() {
		_ = admin.Exec("DROP DATABASE IF EXISTS " + dbName + " WITH (FORCE)").Error
		require.NoError(t, adminSQL.Close())
	})

	dsn := strings.Replace(adminDSN, "/postgres?", "/"+dbName+"?", 1)
	if dsn == adminDSN {
		dsn = strings.TrimSuffix(adminDSN, "/postgres") + "/" + dbName
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	previousDB, previousType := DB, common.MainDatabaseType()
	DB = db
	common.SetMainDatabaseType(common.DatabaseTypePostgreSQL)
	initCol()
	t.Cleanup(func() {
		DB = previousDB
		common.SetMainDatabaseType(previousType)
		initCol()
		require.NoError(t, sqlDB.Close())
	})

	require.NoError(t, db.AutoMigrate(&Channel{}, &Ability{}))
	require.NoError(t, db.Exec(`ALTER TABLE channels ALTER COLUMN "group" TYPE varchar(64)`).Error)
	channel := Channel{Name: "legacy-groups", Status: common.ChannelStatusEnabled, Key: "sk-legacy", Models: "gpt-4o", Group: "default,vip"}
	require.NoError(t, db.Create(&channel).Error)

	for range 2 {
		require.NoError(t, migrateChannelGroupListToText())
	}

	var dataType string
	require.NoError(t, db.Raw(`SELECT data_type FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = 'channels' AND column_name = 'group'`).Scan(&dataType).Error)
	assert.Equal(t, "text", dataType)

	longGroups := "default,vip,svip,enterprise,education,research,internal,partner,ops"
	require.Greater(t, len(longGroups), 64)
	require.NoError(t, db.Model(&Channel{}).Where("id = ?", channel.Id).Update("group", longGroups).Error)
	var stored Channel
	require.NoError(t, db.First(&stored, channel.Id).Error)
	assert.Equal(t, longGroups, stored.Group)
	assert.Equal(t, "default,vip", channel.Group)
}

func TestMigrateChannelGroupListToTextMySQL(t *testing.T) {
	adminDSN := strings.TrimSpace(os.Getenv("TEST_MYSQL_DSN"))
	if adminDSN == "" {
		t.Skip("TEST_MYSQL_DSN is not configured")
	}
	admin, err := gorm.Open(mysql.Open(adminDSN), &gorm.Config{})
	require.NoError(t, err)
	adminSQL, err := admin.DB()
	require.NoError(t, err)
	dbName := fmt.Sprintf("newapi_group_migrate_%d", time.Now().UnixNano())
	require.NoError(t, admin.Exec("CREATE DATABASE `"+dbName+"` CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci").Error)
	t.Cleanup(func() {
		_ = admin.Exec("DROP DATABASE IF EXISTS `" + dbName + "`").Error
		require.NoError(t, adminSQL.Close())
	})

	config, err := sqlmysql.ParseDSN(adminDSN)
	require.NoError(t, err)
	config.DBName = dbName
	dsn := config.FormatDSN()
	db, err := gorm.Open(mysql.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	previousDB, previousType := DB, common.MainDatabaseType()
	DB = db
	common.SetMainDatabaseType(common.DatabaseTypeMySQL)
	initCol()
	t.Cleanup(func() {
		DB = previousDB
		common.SetMainDatabaseType(previousType)
		initCol()
		require.NoError(t, sqlDB.Close())
	})

	require.NoError(t, db.AutoMigrate(&Channel{}, &Ability{}))
	require.NoError(t, db.Exec("ALTER TABLE channels MODIFY COLUMN `group` varchar(64)").Error)
	channel := Channel{Name: "legacy-groups", Status: common.ChannelStatusEnabled, Key: "sk-legacy", Models: "gpt-4o", Group: "default,vip"}
	require.NoError(t, db.Create(&channel).Error)

	var version string
	require.NoError(t, db.Raw("SELECT VERSION()").Scan(&version).Error)
	t.Logf("database=mysql version=%s", version)

	for range 2 {
		require.NoError(t, migrateChannelGroupListToText())
	}

	var columnType string
	require.NoError(t, db.Raw(`SELECT COLUMN_TYPE FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = 'channels' AND column_name = 'group'`).Scan(&columnType).Error)
	assert.Equal(t, "text", strings.ToLower(columnType))

	longGroups := "default,vip,svip,enterprise,education,research,internal,partner,ops"
	require.Greater(t, len(longGroups), 64)
	require.NoError(t, db.Model(&Channel{}).Where("id = ?", channel.Id).Update("group", longGroups).Error)
	var stored Channel
	require.NoError(t, db.First(&stored, channel.Id).Error)
	assert.Equal(t, longGroups, stored.Group)
	assert.Equal(t, "default,vip", channel.Group)
}

func TestMigrateChannelBaseURLToTextSQLiteStoresLongAzureURL(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "channel-baseurl-fresh.db")), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	previousDB, previousType := DB, common.MainDatabaseType()
	DB = db
	common.SetMainDatabaseType(common.DatabaseTypeSQLite)
	initCol()
	t.Cleanup(func() {
		DB = previousDB
		common.SetMainDatabaseType(previousType)
		initCol()
		require.NoError(t, sqlDB.Close())
	})
	require.NoError(t, db.AutoMigrate(&Channel{}, &Ability{}))
	require.NoError(t, migrateChannelBaseURLToText())
	require.NoError(t, db.AutoMigrate(&Channel{}, &Ability{}))
	require.NoError(t, migrateChannelBaseURLToText())

	resource := strings.Repeat("a", 64)
	deployment := strings.Repeat("d", 64)
	longURL := "https://" + resource + ".openai.azure.com/openai/deployments/" + deployment + "/chat/completions?api-version=2024-10-21"
	require.Greater(t, len(longURL), 191)
	channel := Channel{Name: "azure-long-url", Status: common.ChannelStatusEnabled, Key: "sk-azure", Models: "gpt-4o", Group: "default", BaseURL: &longURL}
	require.NoError(t, channel.Insert())
	var stored Channel
	require.NoError(t, db.First(&stored, channel.Id).Error)
	require.NotNil(t, stored.BaseURL)
	assert.Equal(t, longURL, *stored.BaseURL)
}

func TestMigrateChannelBaseURLToTextPostgres(t *testing.T) {
	adminDSN := strings.TrimSpace(os.Getenv("TEST_POSTGRES_DSN"))
	if adminDSN == "" {
		t.Skip("TEST_POSTGRES_DSN is not configured")
	}
	admin, err := gorm.Open(postgres.Open(adminDSN), &gorm.Config{})
	require.NoError(t, err)
	adminSQL, err := admin.DB()
	require.NoError(t, err)
	dbName := fmt.Sprintf("newapi_baseurl_migrate_%d", time.Now().UnixNano())
	require.NoError(t, admin.Exec("CREATE DATABASE "+dbName).Error)
	t.Cleanup(func() {
		_ = admin.Exec("DROP DATABASE IF EXISTS " + dbName + " WITH (FORCE)").Error
		require.NoError(t, adminSQL.Close())
	})

	dsn := strings.Replace(adminDSN, "/postgres?", "/"+dbName+"?", 1)
	if dsn == adminDSN {
		dsn = strings.TrimSuffix(adminDSN, "/postgres") + "/" + dbName
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	previousDB, previousType := DB, common.MainDatabaseType()
	DB = db
	common.SetMainDatabaseType(common.DatabaseTypePostgreSQL)
	initCol()
	t.Cleanup(func() {
		DB = previousDB
		common.SetMainDatabaseType(previousType)
		initCol()
		require.NoError(t, sqlDB.Close())
	})

	require.NoError(t, db.AutoMigrate(&Channel{}, &Ability{}))
	require.NoError(t, db.Exec(`ALTER TABLE channels ALTER COLUMN "base_url" TYPE varchar(191)`).Error)

	resource := strings.Repeat("a", 64)
	deployment := strings.Repeat("d", 64)
	longURL := "https://" + resource + ".openai.azure.com/openai/deployments/" + deployment + "/chat/completions?api-version=2024-10-21"
	require.Greater(t, len(longURL), 191)

	for range 2 {
		require.NoError(t, migrateChannelBaseURLToText())
	}

	var dataType string
	require.NoError(t, db.Raw(`SELECT data_type FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = 'channels' AND column_name = 'base_url'`).Scan(&dataType).Error)
	assert.Equal(t, "text", dataType)

	channel := Channel{Name: "azure-long-url", Status: common.ChannelStatusEnabled, Key: "sk-azure", Models: "gpt-4o", Group: "default", BaseURL: &longURL}
	require.NoError(t, channel.Insert())
	var stored Channel
	require.NoError(t, db.First(&stored, channel.Id).Error)
	require.NotNil(t, stored.BaseURL)
	assert.Equal(t, longURL, *stored.BaseURL)
}

func TestMigrateChannelBaseURLToTextMySQLStoresLongAzureURL(t *testing.T) {
	adminDSN := strings.TrimSpace(os.Getenv("TEST_MYSQL_DSN"))
	if adminDSN == "" {
		t.Skip("TEST_MYSQL_DSN is not configured")
	}
	admin, err := gorm.Open(mysql.Open(adminDSN), &gorm.Config{})
	require.NoError(t, err)
	adminSQL, err := admin.DB()
	require.NoError(t, err)
	dbName := fmt.Sprintf("newapi_baseurl_migrate_%d", time.Now().UnixNano())
	require.NoError(t, admin.Exec("CREATE DATABASE `"+dbName+"` CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci").Error)
	t.Cleanup(func() {
		_ = admin.Exec("DROP DATABASE IF EXISTS `" + dbName + "`").Error
		require.NoError(t, adminSQL.Close())
	})

	config, err := sqlmysql.ParseDSN(adminDSN)
	require.NoError(t, err)
	config.DBName = dbName
	db, err := gorm.Open(mysql.Open(config.FormatDSN()), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	previousDB, previousType := DB, common.MainDatabaseType()
	DB = db
	common.SetMainDatabaseType(common.DatabaseTypeMySQL)
	initCol()
	t.Cleanup(func() {
		DB = previousDB
		common.SetMainDatabaseType(previousType)
		initCol()
		require.NoError(t, sqlDB.Close())
	})

	require.NoError(t, db.AutoMigrate(&Channel{}, &Ability{}))
	require.NoError(t, db.Exec("ALTER TABLE channels MODIFY COLUMN `base_url` varchar(191) DEFAULT ''").Error)

	resource := strings.Repeat("a", 64)
	deployment := strings.Repeat("d", 64)
	longURL := "https://" + resource + ".openai.azure.com/openai/deployments/" + deployment + "/chat/completions?api-version=2024-10-21"
	require.Greater(t, len(longURL), 191)

	for range 2 {
		require.NoError(t, migrateChannelBaseURLToText())
	}

	var columnType string
	require.NoError(t, db.Raw(`SELECT COLUMN_TYPE FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = 'channels' AND column_name = 'base_url'`).Scan(&columnType).Error)
	assert.Equal(t, "text", strings.ToLower(columnType))

	channel := Channel{Name: "azure-long-url", Status: common.ChannelStatusEnabled, Key: "sk-azure", Models: "gpt-4o", Group: "default", BaseURL: &longURL}
	require.NoError(t, channel.Insert())
	var stored Channel
	require.NoError(t, db.First(&stored, channel.Id).Error)
	require.NotNil(t, stored.BaseURL)
	assert.Equal(t, longURL, *stored.BaseURL)
}

func TestGetCandidateChannelsDBMatchesModelNameCaseInsensitively(t *testing.T) {
	setupChannelStatusTest(t)
	channel := Channel{Name: "case-fold", Status: common.ChannelStatusEnabled, Key: "sk-case", Models: "GPT-4o", Group: "default"}
	require.NoError(t, channel.Insert())
	candidates, err := GetCandidateChannels("default", "gpt-4o", 0, nil, nil)
	require.NoError(t, err)
	require.Len(t, candidates, 1)
	assert.Equal(t, channel.Id, candidates[0].Id)
}

func TestInsertChannelRollsBackWhenAbilitiesCannotBeWritten(t *testing.T) {
	setupChannelStatusTest(t)
	require.NoError(t, DB.Migrator().DropTable(&Ability{}))
	t.Cleanup(func() {
		require.NoError(t, DB.AutoMigrate(&Ability{}))
	})
	channel := Channel{Name: "orphan", Status: common.ChannelStatusEnabled, Key: "sk-orphan", Models: "gpt-4o", Group: "default"}
	require.Error(t, channel.Insert())
	var count int64
	require.NoError(t, DB.Model(&Channel{}).Where("name = ?", "orphan").Count(&count).Error)
	assert.Zero(t, count)
}

func TestGetBaseURLStripsDuplicatedProviderPathSuffixes(t *testing.T) {
	cases := []struct {
		name        string
		channelType int
		baseURL     string
		want        string
	}{
		{name: "openai v1", channelType: constant.ChannelTypeOpenAI, baseURL: "https://api.openai.com/v1/", want: "https://api.openai.com"},
		{name: "openai chat completions url", channelType: constant.ChannelTypeOpenAI, baseURL: "https://api.openai.com/v1/chat/completions", want: "https://api.openai.com"},
		{name: "anthropic v1", channelType: constant.ChannelTypeAnthropic, baseURL: "https://api.anthropic.com/v1", want: "https://api.anthropic.com"},
		{name: "anthropic messages url", channelType: constant.ChannelTypeAnthropic, baseURL: "https://api.anthropic.com/v1/messages", want: "https://api.anthropic.com"},
		{name: "minimax chat completions url", channelType: constant.ChannelTypeMiniMax, baseURL: "https://api.minimax.io/v1/text/chatcompletion_v2", want: "https://api.minimax.io"},
		{name: "ali compatible mode", channelType: constant.ChannelTypeAli, baseURL: "https://dashscope.aliyuncs.com/compatible-mode/v1", want: "https://dashscope.aliyuncs.com"},
		{name: "ali compatible chat completions url", channelType: constant.ChannelTypeAli, baseURL: "https://dashscope.aliyuncs.com/compatible-mode/v1/chat/completions", want: "https://dashscope.aliyuncs.com"},
		{name: "ali compatible embeddings url", channelType: constant.ChannelTypeAli, baseURL: "https://dashscope.aliyuncs.com/compatible-mode/v1/embeddings", want: "https://dashscope.aliyuncs.com"},
		{name: "zhipu paas v4", channelType: constant.ChannelTypeZhipu_v4, baseURL: "https://open.bigmodel.cn/api/paas/v4", want: "https://open.bigmodel.cn"},
		{name: "zhipu paas v4 chat completions url", channelType: constant.ChannelTypeZhipu_v4, baseURL: "https://open.bigmodel.cn/api/paas/v4/chat/completions", want: "https://open.bigmodel.cn"},
		{name: "volc api v3", channelType: constant.ChannelTypeVolcEngine, baseURL: "https://ark.cn-beijing.volces.com/api/v3", want: "https://ark.cn-beijing.volces.com"},
		{name: "volc chat completions url", channelType: constant.ChannelTypeVolcEngine, baseURL: "https://ark.cn-beijing.volces.com/api/v3/chat/completions", want: "https://ark.cn-beijing.volces.com"},
		{name: "baidu v2", channelType: constant.ChannelTypeBaiduV2, baseURL: "https://qianfan.baidubce.com/v2", want: "https://qianfan.baidubce.com"},
		{name: "baidu v2 chat completions url", channelType: constant.ChannelTypeBaiduV2, baseURL: "https://qianfan.baidubce.com/v2/chat/completions", want: "https://qianfan.baidubce.com"},
		{name: "cohere v2 chat url", channelType: constant.ChannelTypeCohere, baseURL: "https://api.cohere.com/v2/chat", want: "https://api.cohere.com"},
		{name: "coze v3 chat url", channelType: constant.ChannelTypeCoze, baseURL: "https://api.coze.cn/v3/chat", want: "https://api.coze.cn"},
		{name: "gemini generateContent docs url", channelType: constant.ChannelTypeGemini, baseURL: "https://generativelanguage.googleapis.com/v1beta/models/gemini-2.5-flash:generateContent", want: "https://generativelanguage.googleapis.com"},
		{name: "openai rerank url", channelType: constant.ChannelTypeOpenAI, baseURL: "https://api.openai.com/v1/rerank", want: "https://api.openai.com"},
		{name: "deepseek chat completions url", channelType: constant.ChannelTypeDeepSeek, baseURL: "https://api.deepseek.com/v1/chat/completions", want: "https://api.deepseek.com"},
		{name: "moonshot chat completions url", channelType: constant.ChannelTypeMoonshot, baseURL: "https://api.moonshot.cn/v1/chat/completions", want: "https://api.moonshot.cn"},
		{name: "moonshot rerank url", channelType: constant.ChannelTypeMoonshot, baseURL: "https://api.moonshot.cn/v1/rerank", want: "https://api.moonshot.cn"},
		{name: "minimax image generation url", channelType: constant.ChannelTypeMiniMax, baseURL: "https://api.minimax.io/v1/image_generation", want: "https://api.minimax.io"},
		{name: "ollama chat url", channelType: constant.ChannelTypeOllama, baseURL: "http://localhost:11434/api/chat", want: "http://localhost:11434"},
		{name: "ollama tags url", channelType: constant.ChannelTypeOllama, baseURL: "http://localhost:11434/api/tags", want: "http://localhost:11434"},
		{name: "dify chat messages url", channelType: constant.ChannelTypeDify, baseURL: "https://api.dify.ai/v1/chat-messages", want: "https://api.dify.ai"},
		{name: "dify file upload url", channelType: constant.ChannelTypeDify, baseURL: "https://api.dify.ai/v1/files/upload", want: "https://api.dify.ai"},
		{name: "ali rerank docs url", channelType: constant.ChannelTypeAli, baseURL: "https://dashscope.aliyuncs.com/api/v1/services/rerank/text-rerank/text-rerank", want: "https://dashscope.aliyuncs.com"},
		{name: "volc audio speech url", channelType: constant.ChannelTypeVolcEngine, baseURL: "https://ark.example/v1/audio/speech", want: "https://ark.example"},
		{name: "gemini v1beta", channelType: constant.ChannelTypeGemini, baseURL: "https://generativelanguage.googleapis.com/v1beta", want: "https://generativelanguage.googleapis.com"},
		{name: "cohere v2", channelType: constant.ChannelTypeCohere, baseURL: "https://api.cohere.com/v2", want: "https://api.cohere.com"},
		{name: "cohere v1", channelType: constant.ChannelTypeCohere, baseURL: "https://api.cohere.com/v1", want: "https://api.cohere.com"},
		{name: "cloudflare openai compat", channelType: constant.ChannelCloudflare, baseURL: "https://api.cloudflare.com/client/v4/accounts/acct/ai/v1", want: "https://api.cloudflare.com"},
		{name: "coze v3", channelType: constant.ChannelTypeCoze, baseURL: "https://api.coze.cn/v3", want: "https://api.coze.cn"},
		{name: "gemini openai compat", channelType: constant.ChannelTypeGemini, baseURL: "https://generativelanguage.googleapis.com/v1beta/openai", want: "https://generativelanguage.googleapis.com"},
		{name: "ali dashscope api v1", channelType: constant.ChannelTypeAli, baseURL: "https://dashscope.aliyuncs.com/api/v1", want: "https://dashscope.aliyuncs.com"},
		{name: "openrouter site root", channelType: constant.ChannelTypeOpenRouter, baseURL: "https://openrouter.ai", want: "https://openrouter.ai/api"},
		{name: "volc coding plan url", channelType: constant.ChannelTypeVolcEngine, baseURL: "https://ark.cn-beijing.volces.com/api/coding/v3", want: "doubao-coding-plan"},
		{name: "zhipu coding plan url", channelType: constant.ChannelTypeZhipu_v4, baseURL: "https://open.bigmodel.cn/api/coding/paas/v4", want: "glm-coding-plan"},
		{name: "zhipu anthropic docs url stays pay as you go", channelType: constant.ChannelTypeZhipu_v4, baseURL: "https://open.bigmodel.cn/api/anthropic", want: "https://open.bigmodel.cn"},
		{name: "zhipu international anthropic docs url", channelType: constant.ChannelTypeZhipu_v4, baseURL: "https://api.z.ai/api/anthropic", want: "https://api.z.ai"},
		{name: "zhipu legacy paas v3", channelType: constant.ChannelTypeZhipu, baseURL: "https://open.bigmodel.cn/api/paas/v3", want: "https://open.bigmodel.cn"},
		{name: "fastgpt api v2", channelType: constant.ChannelTypeFastGPT, baseURL: "https://cloud.fastgpt.io/api/v2", want: "https://cloud.fastgpt.io/api"},
		{name: "minimax anthropic docs url", channelType: constant.ChannelTypeMiniMax, baseURL: "https://api.minimax.io/anthropic", want: "https://api.minimax.io"},
		{name: "minimax anthropic v1 docs url", channelType: constant.ChannelTypeMiniMax, baseURL: "https://api.minimax.io/anthropic/v1", want: "https://api.minimax.io"},
		{name: "deepseek anthropic docs url", channelType: constant.ChannelTypeDeepSeek, baseURL: "https://api.deepseek.com/anthropic", want: "https://api.deepseek.com"},
		{name: "deepseek anthropic v1 docs url", channelType: constant.ChannelTypeDeepSeek, baseURL: "https://api.deepseek.com/anthropic/v1", want: "https://api.deepseek.com"},
		{name: "deepseek beta docs url", channelType: constant.ChannelTypeDeepSeek, baseURL: "https://api.deepseek.com/beta", want: "https://api.deepseek.com"},
		{name: "moonshot anthropic docs url", channelType: constant.ChannelTypeMoonshot, baseURL: "https://api.moonshot.cn/anthropic", want: "https://api.moonshot.cn"},
		{name: "moonshot anthropic v1 docs url", channelType: constant.ChannelTypeMoonshot, baseURL: "https://api.moonshot.cn/anthropic/v1", want: "https://api.moonshot.cn"},
		{name: "zhipu anthropic v1 docs url", channelType: constant.ChannelTypeZhipu_v4, baseURL: "https://open.bigmodel.cn/api/anthropic/v1", want: "https://open.bigmodel.cn"},
		{name: "ali anthropic docs url", channelType: constant.ChannelTypeAli, baseURL: "https://dashscope.aliyuncs.com/apps/anthropic", want: "https://dashscope.aliyuncs.com"},
		{name: "ali anthropic messages docs url", channelType: constant.ChannelTypeAli, baseURL: "https://dashscope.aliyuncs.com/apps/anthropic/v1/messages", want: "https://dashscope.aliyuncs.com"},
		{name: "ali coding plan anthropic messages url", channelType: constant.ChannelTypeAli, baseURL: "https://coding.dashscope.aliyuncs.com/apps/anthropic/v1/messages", want: "ali-coding-plan"},
		{name: "gemini models list docs url", channelType: constant.ChannelTypeGemini, baseURL: "https://generativelanguage.googleapis.com/v1beta/models", want: "https://generativelanguage.googleapis.com"},
		{name: "ali coding plan openai url", channelType: constant.ChannelTypeAli, baseURL: "https://coding.dashscope.aliyuncs.com/v1", want: "ali-coding-plan"},
		{name: "ali coding plan anthropic url", channelType: constant.ChannelTypeAli, baseURL: "https://coding.dashscope.aliyuncs.com/apps/anthropic", want: "ali-coding-plan"},
		{name: "ali coding plan anthropic v1 url", channelType: constant.ChannelTypeAli, baseURL: "https://coding.dashscope.aliyuncs.com/apps/anthropic/v1", want: "ali-coding-plan"},
		{name: "ali coding plan host", channelType: constant.ChannelTypeAli, baseURL: "https://coding.dashscope.aliyuncs.com", want: "ali-coding-plan"},
		{name: "ali coding plan international", channelType: constant.ChannelTypeAli, baseURL: "https://coding-intl.dashscope.aliyuncs.com/v1", want: "ali-coding-plan-international"},
		{name: "kimi coding plan china", channelType: constant.ChannelTypeMoonshot, baseURL: "https://api.kimi.com/coding/v1", want: "kimi-coding-plan"},
		{name: "kimi coding plan international", channelType: constant.ChannelTypeMoonshot, baseURL: "https://api.kimi.ai/coding/v1", want: "kimi-coding-plan-international"},
		{name: "kimi coding plan international claude", channelType: constant.ChannelTypeMoonshot, baseURL: "https://api.kimi.ai/coding", want: "kimi-coding-plan-international"},
		{name: "baidu wenxin rpc path", channelType: constant.ChannelTypeBaidu, baseURL: "https://aip.baidubce.com/rpc/2.0/ai_custom/v1/wenxinworkshop/chat/completions", want: "https://aip.baidubce.com"},
		{name: "custom keeps full url", channelType: constant.ChannelTypeCustom, baseURL: "https://proxy.example/v1/chat/completions", want: "https://proxy.example/v1/chat/completions"},
		{name: "vllm strips pasted v1", channelType: constant.ChannelTypeVLLM, baseURL: "http://127.0.0.1:8000/v1", want: "http://127.0.0.1:8000"},
		{name: "vllm strips pasted chat completions url", channelType: constant.ChannelTypeVLLM, baseURL: "http://127.0.0.1:8000/v1/chat/completions", want: "http://127.0.0.1:8000"},
		{name: "sglang strips pasted v1", channelType: constant.ChannelTypeSGLang, baseURL: "http://127.0.0.1:30000/v1", want: "http://127.0.0.1:30000"},
		{name: "codex strips pasted responses url", channelType: constant.ChannelTypeCodex, baseURL: "https://chatgpt.com/backend-api/codex/responses", want: "https://chatgpt.com"},
		{name: "replicate strips pasted predictions url", channelType: constant.ChannelTypeReplicate, baseURL: "https://api.replicate.com/v1/models/black-forest-labs/flux-1.1-pro/predictions", want: "https://api.replicate.com"},
		{name: "azure strips openai v1 suffix", channelType: constant.ChannelTypeAzure, baseURL: "https://example.openai.azure.com/openai/v1", want: "https://example.openai.azure.com"},
		{name: "azure strips pasted deployments url", channelType: constant.ChannelTypeAzure, baseURL: "https://example.openai.azure.com/openai/deployments/gpt-4o/chat/completions", want: "https://example.openai.azure.com"},
		{name: "fastgpt strips pasted chat completions url", channelType: constant.ChannelTypeFastGPT, baseURL: "https://cloud.fastgpt.io/api/v1/chat/completions", want: "https://cloud.fastgpt.io/api"},
		{name: "fastgpt keeps api prefix for pasted api v1", channelType: constant.ChannelTypeFastGPT, baseURL: "https://cloud.fastgpt.io/api/v1", want: "https://cloud.fastgpt.io/api"},
		{name: "vertex strips pasted publishers generate url", channelType: constant.ChannelTypeVertexAi, baseURL: "https://aiplatform.googleapis.com/v1/publishers/google/models/gemini-2.5-flash:generateContent", want: "https://aiplatform.googleapis.com"},
		{name: "ali coding plan pasted chat completions url", channelType: constant.ChannelTypeAli, baseURL: "https://coding.dashscope.aliyuncs.com/v1/chat/completions", want: "ali-coding-plan"},
		{name: "zhipu coding plan pasted chat completions url", channelType: constant.ChannelTypeZhipu_v4, baseURL: "https://open.bigmodel.cn/api/coding/paas/v4/chat/completions", want: "glm-coding-plan"},
		{name: "volc coding plan pasted chat completions url", channelType: constant.ChannelTypeVolcEngine, baseURL: "https://ark.cn-beijing.volces.com/api/coding/v3/chat/completions", want: "doubao-coding-plan"},
		{name: "kimi coding plan pasted chat completions url", channelType: constant.ChannelTypeMoonshot, baseURL: "https://api.kimi.com/coding/v1/chat/completions", want: "kimi-coding-plan"},
		{name: "zhipu pay as you go chat completions stays host", channelType: constant.ChannelTypeZhipu_v4, baseURL: "https://open.bigmodel.cn/api/paas/v4/chat/completions", want: "https://open.bigmodel.cn"},
		{name: "openrouter strips pasted chat completions url", channelType: constant.ChannelTypeOpenRouter, baseURL: "https://openrouter.ai/api/v1/chat/completions", want: "https://openrouter.ai/api"},
		{name: "openai strips responses compact url", channelType: constant.ChannelTypeOpenAI, baseURL: "https://api.openai.com/v1/responses/compact", want: "https://api.openai.com"},
		{name: "ali strips pasted video synthesis url", channelType: constant.ChannelTypeAli, baseURL: "https://dashscope.aliyuncs.com/api/v1/services/aigc/video-generation/video-synthesis", want: "https://dashscope.aliyuncs.com"},
		{name: "volc strips pasted task url", channelType: constant.ChannelTypeVolcEngine, baseURL: "https://ark.cn-beijing.volces.com/api/v3/contents/generations/tasks", want: "https://ark.cn-beijing.volces.com"},
		{name: "minimax strips pasted video generation url", channelType: constant.ChannelTypeMiniMax, baseURL: "https://api.minimax.io/v1/video_generation", want: "https://api.minimax.io"},
		{name: "minimax strips pasted file retrieve url", channelType: constant.ChannelTypeMiniMax, baseURL: "https://api.minimax.io/v1/files/retrieve", want: "https://api.minimax.io"},
		{name: "task plugin strips pasted vidu url", channelType: constant.ChannelTypeTaskPlugin, baseURL: "https://api.vidu.cn/ent/v2/text2video", want: "https://api.vidu.cn"},
		{name: "replicate strips official predictions url", channelType: constant.ChannelTypeReplicate, baseURL: "https://api.replicate.com/v1/predictions", want: "https://api.replicate.com"},
		{name: "kling strips pasted text2video url", channelType: constant.ChannelTypeKling, baseURL: "https://api.klingai.com/v1/videos/text2video", want: "https://api.klingai.com"},
		{name: "advanced custom strips pasted chat completions url", channelType: constant.ChannelTypeAdvancedCustom, baseURL: "https://proxy.example/v1/chat/completions", want: "https://proxy.example"},
		{name: "minimax strips pasted h3 video generation url", channelType: constant.ChannelTypeMiniMax, baseURL: "https://api.minimax.io/v2/video_generation", want: "https://api.minimax.io"},
		{name: "ali strips pasted models url", channelType: constant.ChannelTypeAli, baseURL: "https://dashscope.aliyuncs.com/compatible-mode/v1/models", want: "https://dashscope.aliyuncs.com"},
		{name: "zhipu strips pasted models url", channelType: constant.ChannelTypeZhipu_v4, baseURL: "https://open.bigmodel.cn/api/paas/v4/models", want: "https://open.bigmodel.cn"},
		{name: "volc strips pasted models url", channelType: constant.ChannelTypeVolcEngine, baseURL: "https://ark.cn-beijing.volces.com/api/v3/models", want: "https://ark.cn-beijing.volces.com"},
		{name: "baidu v2 strips pasted models url", channelType: constant.ChannelTypeBaiduV2, baseURL: "https://qianfan.baidubce.com/v2/models", want: "https://qianfan.baidubce.com"},
		{name: "minimax strips pasted models url", channelType: constant.ChannelTypeMiniMax, baseURL: "https://api.minimax.io/v1/models", want: "https://api.minimax.io"},
		{name: "deepseek strips pasted models url", channelType: constant.ChannelTypeDeepSeek, baseURL: "https://api.deepseek.com/v1/models", want: "https://api.deepseek.com"},
		{name: "moonshot strips pasted models url", channelType: constant.ChannelTypeMoonshot, baseURL: "https://api.moonshot.cn/v1/models", want: "https://api.moonshot.cn"},
		{name: "cohere strips pasted models url", channelType: constant.ChannelTypeCohere, baseURL: "https://api.cohere.com/v1/models", want: "https://api.cohere.com"},
		{name: "kling strips pasted 4.0 text-to-video url", channelType: constant.ChannelTypeKling, baseURL: "https://api.klingai.com/text-to-video/kling-4.0", want: "https://api.klingai.com"},
		{name: "kling strips pasted 4.0 image-to-video url", channelType: constant.ChannelTypeKling, baseURL: "https://api.klingai.com/image-to-video/kling-4.0", want: "https://api.klingai.com"},
		{name: "kling strips pasted 4.0 omni-video url", channelType: constant.ChannelTypeKling, baseURL: "https://api.klingai.com/omni-video/kling-4.0", want: "https://api.klingai.com"},
		{name: "advanced custom strips pasted models url", channelType: constant.ChannelTypeAdvancedCustom, baseURL: "https://proxy.example/v1/models", want: "https://proxy.example"},
		{name: "kling strips gateway prefix after video path", channelType: constant.ChannelTypeKling, baseURL: "https://gw.example/kling/v1/videos/text2video", want: "https://gw.example"},
		{name: "advanced custom strips pasted images generations url", channelType: constant.ChannelTypeAdvancedCustom, baseURL: "https://proxy.example/v1/images/generations", want: "https://proxy.example"},
		{name: "advanced custom strips pasted embeddings url", channelType: constant.ChannelTypeAdvancedCustom, baseURL: "https://proxy.example/v1/embeddings", want: "https://proxy.example"},
		{name: "advanced custom strips pasted messages url", channelType: constant.ChannelTypeAdvancedCustom, baseURL: "https://proxy.example/v1/messages", want: "https://proxy.example"},
		{name: "task plugin strips pasted linkmodel images url", channelType: constant.ChannelTypeTaskPlugin, baseURL: "https://api.linkmodel.ai/v1/images/generations", want: "https://api.linkmodel.ai"},
		{name: "task plugin strips pasted visionular image generation url", channelType: constant.ChannelTypeTaskPlugin, baseURL: "https://api-auroraai.visionular.cn/v1/image-generation", want: "https://api-auroraai.visionular.cn"},
		{name: "task plugin strips pasted h100 jobs url", channelType: constant.ChannelTypeTaskPlugin, baseURL: "https://h100.example/v1/jobs/json", want: "https://h100.example"},
		{name: "task plugin strips pasted dashscope tts url", channelType: constant.ChannelTypeTaskPlugin, baseURL: "https://dashscope.aliyuncs.com/api/v1/services/audio/tts/SpeechSynthesizer", want: "https://dashscope.aliyuncs.com"},
		{name: "task plugin keeps shanhai open v1", channelType: constant.ChannelTypeTaskPlugin, baseURL: "https://nova.shanhaix.com/open/v1", want: "https://nova.shanhaix.com/open/v1"},
		{name: "task plugin keeps shanhai pasted generations url", channelType: constant.ChannelTypeTaskPlugin, baseURL: "https://nova.shanhaix.com/open/v1/videos/generations", want: "https://nova.shanhaix.com/open/v1"},
		{name: "task plugin keeps shanhai pasted query url", channelType: constant.ChannelTypeTaskPlugin, baseURL: "https://nova.shanhaix.com/open/v1/videos/generations/sh_vid_42", want: "https://nova.shanhaix.com/open/v1"},
		{name: "task plugin strips pasted hailuo h3 query url", channelType: constant.ChannelTypeTaskPlugin, baseURL: "https://api.minimax.io/v2/query/video_generation/tid", want: "https://api.minimax.io"},
		{name: "new api strips pasted hailuo h3 query url", channelType: constant.ChannelTypeNewAPI, baseURL: "https://api.minimax.io/v2/query/video_generation/tid", want: "https://api.minimax.io"},
		{name: "task plugin strips pasted hailuo h3 url", channelType: constant.ChannelTypeTaskPlugin, baseURL: "https://api.minimax.io/v2/video_generation", want: "https://api.minimax.io"},
		{name: "task plugin strips pasted vertex predict url", channelType: constant.ChannelTypeTaskPlugin, baseURL: "https://us-central1-aiplatform.googleapis.com/v1/projects/p/locations/us-central1/publishers/google/models/veo-3.1-generate-preview:predictLongRunning", want: "https://us-central1-aiplatform.googleapis.com"},
		{name: "task plugin strips pasted vertex publishers url", channelType: constant.ChannelTypeTaskPlugin, baseURL: "https://aiplatform.googleapis.com/v1/publishers/google/models/veo-3.1-generate-preview:predictLongRunning", want: "https://aiplatform.googleapis.com"},
		{name: "task plugin strips pasted jimeng action query", channelType: constant.ChannelTypeTaskPlugin, baseURL: "https://visual.volcengineapi.com/?Action=CVSync2AsyncSubmitTask&Version=2022-08-31", want: "https://visual.volcengineapi.com"},
		{name: "task plugin strips pasted h100 extract url", channelType: constant.ChannelTypeTaskPlugin, baseURL: "https://h100.example/v1/extract/html", want: "https://h100.example"},
		{name: "task plugin strips pasted dashscope 3d generations url", channelType: constant.ChannelTypeTaskPlugin, baseURL: "https://dashscope.aliyuncs.com/v1/3d/generations", want: "https://dashscope.aliyuncs.com"},
		{name: "new api strips pasted vertex predict url", channelType: constant.ChannelTypeNewAPI, baseURL: "https://us-central1-aiplatform.googleapis.com/v1/projects/p/locations/us-central1/publishers/google/models/veo-3.1-generate-preview:predictLongRunning", want: "https://us-central1-aiplatform.googleapis.com"},
		{name: "new api strips pasted vertex publishers url", channelType: constant.ChannelTypeNewAPI, baseURL: "https://aiplatform.googleapis.com/v1/publishers/google/models/veo-3.1-generate-preview:predictLongRunning", want: "https://aiplatform.googleapis.com"},
		{name: "new api strips pasted gemini veo url", channelType: constant.ChannelTypeNewAPI, baseURL: "https://generativelanguage.googleapis.com/v1beta/models/veo-3.1-generate-preview:predictLongRunning", want: "https://generativelanguage.googleapis.com"},
		{name: "task plugin strips pasted hailuo query url", channelType: constant.ChannelTypeTaskPlugin, baseURL: "https://api.minimax.io/v1/query/video_generation?task_id=1", want: "https://api.minimax.io"},
		{name: "task plugin strips pasted hailuo file retrieve url", channelType: constant.ChannelTypeTaskPlugin, baseURL: "https://api.minimax.io/v1/files/retrieve", want: "https://api.minimax.io"},
		{name: "task plugin strips pasted visionular query url", channelType: constant.ChannelTypeTaskPlugin, baseURL: "https://api-auroraai.visionular.cn/v1/query/image-generation", want: "https://api-auroraai.visionular.cn"},
		{name: "task plugin strips pasted linkmodel query url", channelType: constant.ChannelTypeTaskPlugin, baseURL: "https://api.linkmodel.ai/v1/images/generations/task-1", want: "https://api.linkmodel.ai"},
		{name: "new api strips pasted hailuo query url", channelType: constant.ChannelTypeNewAPI, baseURL: "https://api.minimax.io/v1/query/video_generation", want: "https://api.minimax.io"},
		{name: "new api strips pasted alpha search url", channelType: constant.ChannelTypeNewAPI, baseURL: "https://gateway.example/v1/alpha/search", want: "https://gateway.example"},
		{name: "new api strips kling gateway prefix", channelType: constant.ChannelTypeNewAPI, baseURL: "https://gw.example/kling/v1/videos/text2video", want: "https://gw.example"},
		{name: "new api strips jimeng gateway prefix", channelType: constant.ChannelTypeNewAPI, baseURL: "https://gateway.example/jimeng/api/common/v3/submit_task_v2", want: "https://gateway.example"},
		{name: "new api strips doubao gateway prefix", channelType: constant.ChannelTypeNewAPI, baseURL: "https://gw.example/doubao/api/v3/contents/generations/tasks", want: "https://gw.example"},
		{name: "new api strips vidu gateway prefix", channelType: constant.ChannelTypeNewAPI, baseURL: "https://gw.example/vidu/ent/v2/text2video", want: "https://gw.example"},
		{name: "new api strips hailuo gateway prefix", channelType: constant.ChannelTypeNewAPI, baseURL: "https://gw.example/hailuo/v2/video_generation", want: "https://gw.example"},
		{name: "new api strips ali gateway prefix", channelType: constant.ChannelTypeNewAPI, baseURL: "https://gw.example/ali/api/v1/services/aigc/video-generation/video-synthesis", want: "https://gw.example"},
		{name: "new api strips google gateway prefix", channelType: constant.ChannelTypeNewAPI, baseURL: "https://gw.example/google/v1beta/models/veo:predictLongRunning", want: "https://gw.example"},
		{name: "new api strips xai gateway prefix", channelType: constant.ChannelTypeNewAPI, baseURL: "https://gw.example/xai/v1/videos/generations", want: "https://gw.example"},
		{name: "new api strips vertex gateway prefix", channelType: constant.ChannelTypeNewAPI, baseURL: "https://gw.example/vertex-ai/v1/projects/p/locations/us/publishers/google/models/veo:predictLongRunning", want: "https://gw.example"},
		{name: "jimeng strips gateway submit url", channelType: constant.ChannelTypeJimeng, baseURL: "https://gateway.example/jimeng/api/common/v3/submit_task_v2", want: "https://gateway.example"},
		{name: "ollama strips pasted claude messages url", channelType: constant.ChannelTypeOllama, baseURL: "http://localhost:11434/v1/messages", want: "http://localhost:11434"},
		{name: "special plan key", channelType: constant.ChannelTypeZhipu_v4, baseURL: "glm-coding-plan", want: "glm-coding-plan"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			baseURL := tc.baseURL
			channel := Channel{Type: tc.channelType, BaseURL: &baseURL}
			assert.Equal(t, tc.want, channel.GetBaseURL())
		})
	}
}
