package setting

import (
	"fmt"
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
