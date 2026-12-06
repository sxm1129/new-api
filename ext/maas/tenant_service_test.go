package maas

import (
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTenantValidateBudgetConfig(t *testing.T) {
	t.Run("rejects invalid cap types, negative values, and soft > hard", func(t *testing.T) {
		cases := []struct {
			name string
			raw  string
		}{
			{name: "string hard cap", raw: `{"hard_cap_quota":"1000"}`},
			{name: "float hard cap", raw: `{"hard_cap_quota":10.5}`},
			{name: "negative hard cap", raw: `{"hard_cap_quota":-1}`},
			{name: "boolean soft cap", raw: `{"soft_cap_quota":true}`},
			{name: "array monthly cap", raw: `{"monthly_cap_quota":[100]}`},
			{name: "object hard cap", raw: `{"hard_cap_quota":{"limit":100}}`},
			{name: "null hard cap", raw: `{"hard_cap_quota":null}`},
			{name: "soft exceeds hard cap", raw: `{"soft_cap_quota":500,"hard_cap_quota":100}`},
			{name: "soft exceeds effective monthly cap", raw: `{"soft_cap_quota":500,"hard_cap_quota":1000,"monthly_cap_quota":400}`},
			{name: "non-object JSON", raw: `[1,2,3]`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := validateBudgetConfig(tc.raw)
				require.Error(t, err)
				assert.ErrorIs(t, err, ErrInvalidInput)
			})
		}
	})

	t.Run("accepts valid non-negative integers and preserves arbitrary extra keys", func(t *testing.T) {
		normalized, err := validateBudgetConfig(`{"soft_cap_quota":200,"hard_cap_quota":1000,"monthly_cap_quota":800,"alert_email":"ops@example.com","tags":["prod"]}`)
		require.NoError(t, err)

		var parsed map[string]any
		require.NoError(t, common.UnmarshalJsonStr(normalized, &parsed))
		assert.Equal(t, "ops@example.com", parsed["alert_email"])
		assert.Equal(t, []any{"prod"}, parsed["tags"])
		assert.EqualValues(t, 200, parsed["soft_cap_quota"])
		assert.EqualValues(t, 1000, parsed["hard_cap_quota"])
		assert.EqualValues(t, 800, parsed["monthly_cap_quota"])

		empty, err := validateBudgetConfig("   ")
		require.NoError(t, err)
		assert.Equal(t, "", empty)
	})
}
