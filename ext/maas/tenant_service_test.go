package maas

import (
	"context"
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

func TestTenantAddOrganizationMemberHostUserValidation(t *testing.T) {
	db := openTestDB(t)
	require.NoError(t, MigrateMaaS(db))
	svc := NewTenantService(db)
	ctx := t.Context()

	org, err := svc.CreateOrganization(ctx, 100, CreateOrganizationInput{Name: "HostCheck Org"})
	require.NoError(t, err)

	prevChecker := DefaultHostUserExistsChecker()
	t.Cleanup(func() {
		SetDefaultHostUserExistsChecker(prevChecker)
	})

	var checkedIDs []int
	SetDefaultHostUserExistsChecker(func(_ context.Context, userID int) (bool, error) {
		checkedIDs = append(checkedIDs, userID)
		return userID == 200, nil
	})

	// Non-existent host user is rejected with sanitized ErrInvalidInput (no user ID / not-found oracle) and no ghost row is created.
	_, err = svc.AddOrganizationMember(ctx, 100, org.Organization.PublicID, AddOrganizationMemberInput{
		UserID: 999999,
		Role:   OrgRoleMember,
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrInvalidInput)
	assert.Contains(t, err.Error(), "unable to add member")
	assert.NotContains(t, err.Error(), "999999")
	assert.NotContains(t, err.Error(), "not found")
	assert.Equal(t, []int{999999}, checkedIDs)

	var count int64
	require.NoError(t, db.Model(&OrganizationMember{}).Where("organization_id = ? AND user_id = ?", org.Organization.ID, 999999).Count(&count).Error)
	assert.Zero(t, count)

	// Existing host user succeeds.
	member, err := svc.AddOrganizationMember(ctx, 100, org.Organization.PublicID, AddOrganizationMemberInput{
		UserID: 200,
		Role:   OrgRoleMember,
	})
	require.NoError(t, err)
	assert.Equal(t, 200, member.UserID)
	assert.Equal(t, OrgRoleMember, member.Role)

	// Non-admin caller gets ErrForbidden BEFORE invoking the host user checker (anti-enumeration).
	checkedIDs = nil
	_, err = svc.AddOrganizationMember(ctx, 200, org.Organization.PublicID, AddOrganizationMemberInput{
		UserID: 888888,
		Role:   OrgRoleMember,
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrForbidden)
	assert.Empty(t, checkedIDs)

	// Self-leave: non-owner member can remove themselves (cascading project memberships), cannot remove others,
	// owner cannot self-leave, and outsiders get ErrNotFound.
	proj, err := svc.CreateProject(ctx, 100, org.Organization.PublicID, CreateProjectInput{Name: "SelfLeave Proj"})
	require.NoError(t, err)
	_, err = svc.AddProjectMember(ctx, 100, proj.Project.PublicID, AddProjectMemberInput{
		UserID: 200,
		Role:   ProjectRoleDeveloper,
	})
	require.NoError(t, err)

	_, err = svc.RemoveOrganizationMember(ctx, 200, org.Organization.PublicID, 100)
	require.ErrorIs(t, err, ErrForbidden)

	_, err = svc.RemoveOrganizationMember(ctx, 100, org.Organization.PublicID, 100)
	require.ErrorIs(t, err, ErrForbidden)

	_, err = svc.RemoveOrganizationMember(ctx, 300, org.Organization.PublicID, 300)
	require.ErrorIs(t, err, ErrNotFound)

	left, err := svc.RemoveOrganizationMember(ctx, 200, org.Organization.PublicID, 200)
	require.NoError(t, err)
	assert.Equal(t, StatusRevoked, left.Status)

	var activeProjMembers int64
	require.NoError(t, db.Model(&ProjectMember{}).
		Where("organization_id = ? AND user_id = ? AND status = ?", org.Organization.ID, 200, StatusActive).
		Count(&activeProjMembers).Error)
	assert.Zero(t, activeProjMembers)
}

func TestTenantAdminRenameWithUnchangedStatus(t *testing.T) {
	db := openTestDB(t)
	require.NoError(t, MigrateMaaS(db))
	svc := NewTenantService(db)
	ctx := t.Context()

	prevChecker := DefaultHostUserExistsChecker()
	t.Cleanup(func() {
		SetDefaultHostUserExistsChecker(prevChecker)
	})
	SetDefaultHostUserExistsChecker(func(_ context.Context, _ int) (bool, error) {
		return true, nil
	})

	created, err := svc.CreateOrganization(ctx, 100, CreateOrganizationInput{Name: "Original Org Name"})
	require.NoError(t, err)

	_, err = svc.AddOrganizationMember(ctx, 100, created.Organization.PublicID, AddOrganizationMemberInput{
		UserID: 201,
		Role:   OrgRoleAdmin,
	})
	require.NoError(t, err)

	// Org admin can rename when sending unchanged status ("active").
	renamed1 := "Admin Renamed With Unchanged Status"
	unchangedStatus := StatusActive
	updated, err := svc.UpdateOrganization(ctx, 201, created.Organization.PublicID, UpdateOrganizationInput{
		Name:            &renamed1,
		Status:          &unchangedStatus,
		ExpectedVersion: created.Organization.Version,
	})
	require.NoError(t, err)
	assert.Equal(t, renamed1, updated.Organization.Name)
	assert.Equal(t, StatusActive, updated.Organization.Status)

	// Org admin can also rename when omitting status.
	renamed2 := "Admin Renamed Without Status"
	updated, err = svc.UpdateOrganization(ctx, 201, created.Organization.PublicID, UpdateOrganizationInput{
		Name:            &renamed2,
		ExpectedVersion: updated.Organization.Version,
	})
	require.NoError(t, err)
	assert.Equal(t, renamed2, updated.Organization.Name)

	// Org admin attempting to change status to suspended is strictly rejected with ErrForbidden.
	suspendedStatus := StatusSuspended
	_, err = svc.UpdateOrganization(ctx, 201, created.Organization.PublicID, UpdateOrganizationInput{
		Name:            &renamed1,
		Status:          &suspendedStatus,
		ExpectedVersion: updated.Organization.Version,
	})
	require.ErrorIs(t, err, ErrForbidden)

	// Owner can suspend the organization; afterwards org admin can still rename with unchanged "suspended",
	// and cannot reactivate back to "active".
	ownerSuspended, err := svc.UpdateOrganization(ctx, 100, created.Organization.PublicID, UpdateOrganizationInput{
		Status:          &suspendedStatus,
		ExpectedVersion: updated.Organization.Version,
	})
	require.NoError(t, err)
	assert.Equal(t, StatusSuspended, ownerSuspended.Organization.Status)

	renamed3 := "Admin Renamed While Suspended"
	updatedSuspended, err := svc.UpdateOrganization(ctx, 201, created.Organization.PublicID, UpdateOrganizationInput{
		Name:            &renamed3,
		Status:          &suspendedStatus,
		ExpectedVersion: ownerSuspended.Organization.Version,
	})
	require.NoError(t, err)
	assert.Equal(t, renamed3, updatedSuspended.Organization.Name)

	_, err = svc.UpdateOrganization(ctx, 201, created.Organization.PublicID, UpdateOrganizationInput{
		Status:          &unchangedStatus,
		ExpectedVersion: updatedSuspended.Organization.Version,
	})
	require.ErrorIs(t, err, ErrForbidden)
}
