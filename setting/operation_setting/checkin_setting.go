package operation_setting

import (
	"fmt"
	"strconv"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/config"
)

const (
	CheckinMinQuotaOptionKey = "checkin_setting.min_quota"
	CheckinMaxQuotaOptionKey = "checkin_setting.max_quota"
)

// CheckinSetting 签到功能配置
type CheckinSetting struct {
	Enabled  bool `json:"enabled"`   // 是否启用签到功能
	MinQuota int  `json:"min_quota"` // 签到最小额度奖励
	MaxQuota int  `json:"max_quota"` // 签到最大额度奖励
}

// 默认配置
var checkinSetting = CheckinSetting{
	Enabled:  false, // 默认关闭
	MinQuota: 1000,  // 默认最小额度 1000 (约 0.002 USD)
	MaxQuota: 10000, // 默认最大额度 10000 (约 0.02 USD)
}

func init() {
	// 注册到全局配置管理器
	config.GlobalConfig.Register("checkin_setting", &checkinSetting)
}

// GetCheckinSetting 获取签到配置
func GetCheckinSetting() *CheckinSetting {
	return &checkinSetting
}

// IsCheckinEnabled 是否启用签到功能
func IsCheckinEnabled() bool {
	return checkinSetting.Enabled
}

// GetCheckinQuotaRange 获取签到额度范围
func GetCheckinQuotaRange() (min, max int) {
	return checkinSetting.MinQuota, checkinSetting.MaxQuota
}

// ValidateCheckinOption validates a single check-in quota option before saving.
// Cross-field ordering is checked in ValidateCheckinQuotaRange so callers
// updating min_quota and max_quota sequentially can raise both bounds.
func ValidateCheckinOption(key, value string) error {
	if key != CheckinMinQuotaOptionKey && key != CheckinMaxQuotaOptionKey {
		return nil
	}
	quota, err := strconv.Atoi(value)
	if err != nil || quota < 0 {
		return fmt.Errorf("%s must be a non-negative integer", key)
	}
	if err := common.ValidateWalletQuota(quota); err != nil {
		return fmt.Errorf("%s: %w", key, err)
	}
	return nil
}

// ValidateCheckinQuotaRange enforces 0 <= minQuota <= maxQuota <= common.MaxWalletQuota.
func ValidateCheckinQuotaRange(minQuota, maxQuota int) error {
	if minQuota < 0 || maxQuota < 0 {
		return fmt.Errorf("check-in quota must be non-negative")
	}
	if err := common.ValidateWalletQuota(minQuota); err != nil {
		return fmt.Errorf("check-in min quota: %w", err)
	}
	if err := common.ValidateWalletQuota(maxQuota); err != nil {
		return fmt.Errorf("check-in max quota: %w", err)
	}
	if minQuota > maxQuota {
		return fmt.Errorf("check-in min quota must not exceed max quota")
	}
	return nil
}
