package model

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func setupCheckinTest(t *testing.T, quota int, award int) *User {
	t.Helper()
	require.NoError(t, DB.AutoMigrate(&Checkin{}))
	require.NoError(t, DB.Exec("DELETE FROM checkins").Error)
	require.NoError(t, DB.Exec("DELETE FROM users").Error)
	t.Cleanup(func() {
		DB.Exec("DELETE FROM checkins")
		DB.Exec("DELETE FROM users")
	})

	setting := operation_setting.GetCheckinSetting()
	previous := *setting
	setting.Enabled = true
	setting.MinQuota = award
	setting.MaxQuota = award
	t.Cleanup(func() { *setting = previous })

	previousRedis := common.RedisEnabled
	common.RedisEnabled = false
	t.Cleanup(func() { common.RedisEnabled = previousRedis })

	user := &User{
		Username: "checkin-user",
		Password: "password",
		Status:   common.UserStatusEnabled,
		Quota:    quota,
		AffCode:  "checkin-aff",
	}
	require.NoError(t, DB.Create(user).Error)
	return user
}

func checkinCount(t *testing.T, userID int) int64 {
	t.Helper()
	var count int64
	require.NoError(t, DB.Model(&Checkin{}).Where("user_id = ?", userID).Count(&count).Error)
	return count
}

func storedQuota(t *testing.T, userID int) int {
	t.Helper()
	var user User
	require.NoError(t, DB.First(&user, userID).Error)
	return user.Quota
}

func TestUserCheckinAwardsQuotaOnce(t *testing.T) {
	const award = 1000
	user := setupCheckinTest(t, 50, award)

	checkin, err := UserCheckin(user.Id)
	require.NoError(t, err)
	require.NotNil(t, checkin)
	assert.Equal(t, award, checkin.QuotaAwarded)
	assert.Equal(t, time.Now().Format("2006-01-02"), checkin.CheckinDate)
	assert.Equal(t, 50+award, storedQuota(t, user.Id))
	assert.Equal(t, int64(1), checkinCount(t, user.Id))

	_, err = UserCheckin(user.Id)
	require.Error(t, err)
	assert.Equal(t, "Already checked in today", err.Error())
	assert.Equal(t, 50+award, storedQuota(t, user.Id))
	assert.Equal(t, int64(1), checkinCount(t, user.Id))

	duplicate := &Checkin{
		UserId:       user.Id,
		CheckinDate:  checkin.CheckinDate,
		QuotaAwarded: award,
		CreatedAt:    time.Now().Unix(),
	}
	require.Error(t, DB.Create(duplicate).Error)
	assert.Equal(t, 50+award, storedQuota(t, user.Id))
}

func TestUserCheckinDuplicateAwardIsBlockedByUniqueIndex(t *testing.T) {
	const award = 1000
	const attempts = 8
	user := setupCheckinTest(t, 50, award)

	var wg sync.WaitGroup
	errs := make([]error, attempts)
	wg.Add(attempts)
	for i := range attempts {
		go func() {
			defer wg.Done()
			_, errs[i] = UserCheckin(user.Id)
		}()
	}
	wg.Wait()

	successes := 0
	for _, err := range errs {
		if err == nil {
			successes++
		}
	}
	assert.Equal(t, 1, successes)
	assert.Equal(t, 50+award, storedQuota(t, user.Id))
	assert.Equal(t, int64(1), checkinCount(t, user.Id))
}

func TestUserCheckinZeroAwardStillRecordsTheDay(t *testing.T) {
	user := setupCheckinTest(t, 50, 0)

	checkin, err := UserCheckin(user.Id)
	require.NoError(t, err)
	require.NotNil(t, checkin)
	assert.Equal(t, 0, checkin.QuotaAwarded)
	assert.Equal(t, 50, storedQuota(t, user.Id))
	assert.Equal(t, int64(1), checkinCount(t, user.Id))

	_, err = UserCheckin(user.Id)
	require.Error(t, err)
	assert.Equal(t, "Already checked in today", err.Error())
	assert.Equal(t, 50, storedQuota(t, user.Id))
}

func TestUserCheckinEnforcesWalletQuotaLimit(t *testing.T) {
	const award = 1_000_000
	tests := []struct {
		name      string
		quota     int
		wantErr   bool
		wantQuota int
	}{
		{
			name:      "allows award that lands on the wallet limit",
			quota:     common.MaxWalletQuota - award,
			wantQuota: common.MaxWalletQuota,
		},
		{
			name:      "rejects award that would pass the wallet limit",
			quota:     common.MaxWalletQuota - award + 1,
			wantErr:   true,
			wantQuota: common.MaxWalletQuota - award + 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			user := setupCheckinTest(t, tc.quota, award)

			checkin, err := UserCheckin(user.Id)
			if tc.wantErr {
				require.ErrorIs(t, err, ErrWalletQuotaLimitExceeded)
				assert.Nil(t, checkin)
				assert.Equal(t, tc.wantQuota, storedQuota(t, user.Id))
				assert.Equal(t, int64(0), checkinCount(t, user.Id))

				require.NoError(t, DB.Model(&User{}).Where("id = ?", user.Id).Update("quota", 0).Error)
				checkin, err = UserCheckin(user.Id)
				require.NoError(t, err)
				assert.Equal(t, award, checkin.QuotaAwarded)
				assert.Equal(t, award, storedQuota(t, user.Id))
				assert.Equal(t, int64(1), checkinCount(t, user.Id))
				return
			}

			require.NoError(t, err)
			require.NotNil(t, checkin)
			assert.Equal(t, award, checkin.QuotaAwarded)
			assert.Equal(t, tc.wantQuota, storedQuota(t, user.Id))
			assert.Equal(t, int64(1), checkinCount(t, user.Id))
		})
	}
}

func TestUserCheckinRollsBackRecordWhenQuotaUpdateFails(t *testing.T) {
	const award = 1000
	user := setupCheckinTest(t, 50, award)
	updateErr := errors.New("quota update failed")
	deleteErr := errors.New("check-in delete failed")

	require.NoError(t, DB.Callback().Update().Before("gorm:update").Register("checkin_test:fail_quota_update", func(tx *gorm.DB) {
		if tx.Statement != nil && tx.Statement.Table == "users" {
			tx.AddError(updateErr)
		}
	}))
	require.NoError(t, DB.Callback().Delete().Before("gorm:delete").Register("checkin_test:fail_checkin_delete", func(tx *gorm.DB) {
		if tx.Statement != nil && tx.Statement.Table == "checkins" {
			tx.AddError(deleteErr)
		}
	}))
	t.Cleanup(func() {
		require.NoError(t, DB.Callback().Update().Remove("checkin_test:fail_quota_update"))
		require.NoError(t, DB.Callback().Delete().Remove("checkin_test:fail_checkin_delete"))
	})

	checkin, err := UserCheckin(user.Id)
	require.Error(t, err)
	assert.Nil(t, checkin)
	assert.Equal(t, 50, storedQuota(t, user.Id))
	assert.Equal(t, int64(0), checkinCount(t, user.Id))
}
