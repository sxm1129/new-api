package model

import (
	"errors"
	"math"
	"strconv"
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

func TestUserCheckinRejectsInvalidQuotaRanges(t *testing.T) {
	tests := []struct {
		name     string
		minQuota int
		maxQuota int
	}{
		{name: "negative range", minQuota: -1000, maxQuota: -500},
		{name: "negative min", minQuota: -1, maxQuota: 100},
		{name: "inverted range", minQuota: 1000, maxQuota: 500},
		{name: "max exceeds wallet limit", minQuota: 0, maxQuota: common.MaxWalletQuota + 1},
		{name: "max int overflow", minQuota: 0, maxQuota: math.MaxInt},
		{name: "min int underflow", minQuota: math.MinInt, maxQuota: 0},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			user := setupCheckinTest(t, 50, 0)
			setting := operation_setting.GetCheckinSetting()
			setting.MinQuota = tc.minQuota
			setting.MaxQuota = tc.maxQuota

			require.NotPanics(t, func() {
				checkin, err := UserCheckin(user.Id)
				require.Error(t, err)
				assert.Nil(t, checkin)
			})
			assert.Equal(t, 50, storedQuota(t, user.Id))
			assert.Equal(t, int64(0), checkinCount(t, user.Id))
		})
	}
}

func TestCheckinOptionValidation(t *testing.T) {
	require.NoError(t, DB.AutoMigrate(&Option{}, &SystemTask{}))
	require.NoError(t, DB.Exec("DELETE FROM options").Error)
	common.OptionMapRWMutex.Lock()
	previousOptions := common.OptionMap
	common.OptionMap = make(map[string]string)
	common.OptionMapRWMutex.Unlock()
	setting := operation_setting.GetCheckinSetting()
	previous := *setting
	setting.MinQuota = 1000
	setting.MaxQuota = 10000
	t.Cleanup(func() {
		*setting = previous
		common.OptionMapRWMutex.Lock()
		common.OptionMap = previousOptions
		common.OptionMapRWMutex.Unlock()
		DB.Exec("DELETE FROM options")
	})

	for _, tc := range []struct {
		name, key, value string
		wantErr          bool
	}{
		{name: "zero min", key: operation_setting.CheckinMinQuotaOptionKey, value: "0"},
		{name: "max wallet quota", key: operation_setting.CheckinMaxQuotaOptionKey, value: strconv.Itoa(common.MaxWalletQuota)},
		{name: "negative min", key: operation_setting.CheckinMinQuotaOptionKey, value: "-1", wantErr: true},
		{name: "negative max", key: operation_setting.CheckinMaxQuotaOptionKey, value: "-500", wantErr: true},
		{name: "above wallet limit", key: operation_setting.CheckinMaxQuotaOptionKey, value: strconv.Itoa(common.MaxWalletQuota + 1), wantErr: true},
		{name: "non integer", key: operation_setting.CheckinMinQuotaOptionKey, value: "12.5", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := UpdateOption(tc.key, tc.value)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
		})
	}

	// Sequential saves can raise min_quota before max_quota without being rejected.
	setting.MinQuota = 1000
	setting.MaxQuota = 10000
	require.NoError(t, UpdateOption(operation_setting.CheckinMinQuotaOptionKey, "20000"))
	require.NoError(t, UpdateOption(operation_setting.CheckinMaxQuotaOptionKey, "50000"))
	assert.Equal(t, 20000, setting.MinQuota)
	assert.Equal(t, 50000, setting.MaxQuota)

	// Bulk saves containing both keys reject inverted ranges atomically.
	err := UpdateOptionsBulk(map[string]string{
		operation_setting.CheckinMinQuotaOptionKey: "60000",
		operation_setting.CheckinMaxQuotaOptionKey: "50000",
	})
	require.Error(t, err)
	assert.Equal(t, 20000, setting.MinQuota)
	assert.Equal(t, 50000, setting.MaxQuota)
}
