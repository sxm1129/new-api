package setting

import (
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUpdateMaxTokenAutoGroupsAcceptsAnyPositiveInteger(t *testing.T) {
	original := GetMaxTokenAutoGroups()
	t.Cleanup(func() {
		require.NoError(t, UpdateMaxTokenAutoGroups(fmt.Sprintf("%d", original)))
	})

	require.NoError(t, UpdateMaxTokenAutoGroups("123456"))
	assert.Equal(t, 123456, GetMaxTokenAutoGroups())
}

func TestUpdateUserUsableGroupsRejectsCommaInGroupName(t *testing.T) {
	original := UserUsableGroups2JSONString()
	t.Cleanup(func() {
		require.NoError(t, UpdateUserUsableGroupsByJSONString(original))
	})
	err := UpdateUserUsableGroupsByJSONString(`{"vip,svip":"bad"}`)
	require.Error(t, err)
	assert.Equal(t, "group name cannot contain a comma", err.Error())
	assert.Equal(t, original, UserUsableGroups2JSONString())
}

func TestUpdateMaxTokenAutoGroupsRejectsInvalidValuesWithoutChangingState(t *testing.T) {
	original := GetMaxTokenAutoGroups()
	for _, value := range []string{"", "0", "-1", "1.5", "not-a-number"} {
		t.Run(value, func(t *testing.T) {
			assert.Error(t, UpdateMaxTokenAutoGroups(value))
			assert.Equal(t, original, GetMaxTokenAutoGroups())
		})
	}
}

func TestUpdateModelRequestRateLimitGroupConcurrentReadWriteAndInvalidJSON(t *testing.T) {
	original := ModelRequestRateLimitGroup2JSONString()
	t.Cleanup(func() {
		require.NoError(t, UpdateModelRequestRateLimitGroupByJSONString(original))
	})

	require.NoError(t, UpdateModelRequestRateLimitGroupByJSONString(`{"default":[10,5]}`))
	require.Error(t, UpdateModelRequestRateLimitGroupByJSONString(`not-json`))
	total, success, found := GetGroupRateLimit("default")
	require.True(t, found)
	assert.Equal(t, 10, total)
	assert.Equal(t, 5, success)

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			for j := range 50 {
				if i%2 == 0 {
					_ = UpdateModelRequestRateLimitGroupByJSONString(fmt.Sprintf(`{"default":[%d,%d]}`, j+1, j+1))
				} else {
					_, _, _ = GetGroupRateLimit("default")
					_ = ModelRequestRateLimitGroup2JSONString()
				}
			}
		})
	}
	wg.Wait()
}

func TestUpdateAutoGroupsConcurrentReadWriteAndInvalidJSON(t *testing.T) {
	original := AutoGroups2JsonString()
	t.Cleanup(func() {
		require.NoError(t, UpdateAutoGroupsByJsonString(original))
	})

	require.NoError(t, UpdateAutoGroupsByJsonString(`["default","vip"]`))
	require.Error(t, UpdateAutoGroupsByJsonString(`not-json`))
	assert.Equal(t, []string{"default", "vip"}, GetAutoGroups())

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			for range 50 {
				if i%2 == 0 {
					_ = UpdateAutoGroupsByJsonString(`["vip","default"]`)
				} else {
					_ = ContainsAutoGroup("vip")
					_ = GetAutoGroups()
					_ = AutoGroups2JsonString()
				}
			}
		})
	}
	wg.Wait()
}
