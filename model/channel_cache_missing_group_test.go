package model

import (
	"errors"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func registerQueryHook(t *testing.T, name string, hook func(db *gorm.DB)) {
	t.Helper()
	require.NoError(t, DB.Callback().Query().After("gorm:query").Register(name, hook))
	t.Cleanup(func() { require.NoError(t, DB.Callback().Query().Remove(name)) })
}

// An enabled channel lists a group with no abilities rows, as after a failed
// abilities write or a direct table edit.
// refact_main's ReloadChannelCache fails closed on missing ability groups so the
// last good cache is preserved (see model/channel_status_test.go).
func TestInitChannelCacheRoutesGroupMissingFromAbilities(t *testing.T) {
	resetPricingEndpointTestTables(t)
	good := &Channel{
		Id: 1, Key: "k", Status: common.ChannelStatusEnabled,
		Name: "c1", Group: "default", Models: "m",
	}
	require.NoError(t, good.Insert())
	require.NoError(t, ReloadChannelCache())
	require.True(t, IsChannelEnabledForGroupModel("default", "m", 1))

	// Corrupt channel group to add an unindexed "extra" group without updating abilities.
	require.NoError(t, DB.Model(&Channel{}).Where("id = ?", 1).Update(commonGroupCol, "default,extra").Error)

	err := ReloadChannelCache()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "missing ability group")
	assert.True(t, IsChannelEnabledForGroupModel("default", "m", 1))
	assert.False(t, IsChannelEnabledForGroupModel("extra", "m", 1))
}

// Channel 1 is the only channel of group "solo". Moving its group between the
// channels and abilities reads makes "solo" missing from the abilities slice;
// update the DB directly (avoiding Channel.Update's synchronous ReloadChannelCache
// re-entry on channelCacheReloadLock) and confirm ReloadChannelCache fails closed
// without panicking, then converges on the next clean reload.
func TestInitChannelCacheGroupMovedBetweenReads(t *testing.T) {
	resetPricingEndpointTestTables(t)
	ch := &Channel{Id: 1, Key: "k", Status: common.ChannelStatusEnabled, Name: "c1", Group: "solo", Models: "m"}
	require.NoError(t, ch.Insert())
	require.NoError(t, ReloadChannelCache())
	require.True(t, IsChannelEnabledForGroupModel("solo", "m", 1))

	moved := false
	registerQueryHook(t, "test:move_between_reads", func(db *gorm.DB) {
		if _, ok := db.Statement.Dest.(*[]*Channel); ok && !moved {
			moved = true
			require.NoError(t, DB.Model(&Channel{}).Where("id = ?", 1).Update(commonGroupCol, "default").Error)
			require.NoError(t, DB.Model(&Ability{}).Where("channel_id = ?", 1).Update(commonGroupCol, "default").Error)
		}
	})

	require.NotPanics(t, func() {
		err := ReloadChannelCache()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "missing ability group")
	})
	require.True(t, moved)
	// Preserves the last good snapshot until the next consistent reload.
	assert.True(t, IsChannelEnabledForGroupModel("solo", "m", 1))

	require.NoError(t, ReloadChannelCache())
	assert.False(t, IsChannelEnabledForGroupModel("solo", "m", 1))
	assert.True(t, IsChannelEnabledForGroupModel("default", "m", 1))
}

func TestInitChannelCacheRoutesWhenAbilitiesQueryFails(t *testing.T) {
	resetPricingEndpointTestTables(t)
	ch := &Channel{Id: 1, Key: "k", Status: common.ChannelStatusEnabled, Name: "c1", Group: "default", Models: "m"}
	require.NoError(t, ch.Insert())
	require.NoError(t, ReloadChannelCache())
	require.True(t, IsChannelEnabledForGroupModel("default", "m", 1))

	failed := false
	require.NoError(t, DB.Callback().Query().Before("gorm:query").Register("test:fail_abilities", func(db *gorm.DB) {
		if _, ok := db.Statement.Dest.(*[]Ability); ok {
			failed = true
			_ = db.AddError(errors.New("abilities read failed"))
		}
	}))
	t.Cleanup(func() { require.NoError(t, DB.Callback().Query().Remove("test:fail_abilities")) })

	require.NotPanics(t, func() {
		err := ReloadChannelCache()
		require.Error(t, err)
	})
	require.True(t, failed)
	assert.True(t, IsChannelEnabledForGroupModel("default", "m", 1))
}

func TestInitChannelCacheKeepsCacheWhenChannelsQueryFails(t *testing.T) {
	resetPricingEndpointTestTables(t)
	ch := &Channel{Id: 1, Key: "k", Status: common.ChannelStatusEnabled, Name: "c1", Group: "default", Models: "m"}
	require.NoError(t, ch.Insert())
	InitChannelCache()
	require.True(t, IsChannelEnabledForGroupModel("default", "m", 1))

	failed := false
	require.NoError(t, DB.Callback().Query().Before("gorm:query").Register("test:fail_channels", func(db *gorm.DB) {
		if _, ok := db.Statement.Dest.(*[]*Channel); ok {
			failed = true
			_ = db.AddError(errors.New("channels read failed"))
		}
	}))
	t.Cleanup(func() { require.NoError(t, DB.Callback().Query().Remove("test:fail_channels")) })

	require.NotPanics(t, InitChannelCache)
	require.True(t, failed)
	assert.True(t, IsChannelEnabledForGroupModel("default", "m", 1))
}
