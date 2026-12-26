package setting

import (
	"fmt"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/QuantumNous/new-api/common"
)

const DefaultMaxTokenAutoGroups = 5

var (
	autoGroups = []string{
		"default",
	}
	autoGroupsMutex     sync.RWMutex
	defaultUseAutoGroup atomic.Bool
)

var maxTokenAutoGroups atomic.Int64

func init() {
	maxTokenAutoGroups.Store(DefaultMaxTokenAutoGroups)
}

func GetDefaultUseAutoGroup() bool {
	return defaultUseAutoGroup.Load()
}

func SetDefaultUseAutoGroup(enabled bool) {
	defaultUseAutoGroup.Store(enabled)
}

func ContainsAutoGroup(group string) bool {
	autoGroupsMutex.RLock()
	defer autoGroupsMutex.RUnlock()
	return slices.Contains(autoGroups, group)
}

func UpdateAutoGroupsByJsonString(jsonString string) error {
	var parsed []string
	if err := common.Unmarshal([]byte(jsonString), &parsed); err != nil {
		return err
	}
	if parsed == nil {
		parsed = make([]string, 0)
	}
	autoGroupsMutex.Lock()
	defer autoGroupsMutex.Unlock()
	autoGroups = parsed
	return nil
}

func AutoGroups2JsonString() string {
	autoGroupsMutex.RLock()
	snapshot := slices.Clone(autoGroups)
	autoGroupsMutex.RUnlock()

	jsonBytes, err := common.Marshal(snapshot)
	if err != nil {
		return "[]"
	}
	return string(jsonBytes)
}

func GetAutoGroups() []string {
	autoGroupsMutex.RLock()
	defer autoGroupsMutex.RUnlock()
	return slices.Clone(autoGroups)
}

func GetMaxTokenAutoGroups() int {
	return int(maxTokenAutoGroups.Load())
}

func ValidateMaxTokenAutoGroups(value string) error {
	maxCount, err := strconv.Atoi(value)
	if err != nil || maxCount <= 0 {
		return fmt.Errorf("MaxTokenAutoGroups must be a positive integer")
	}
	return nil
}

func UpdateMaxTokenAutoGroups(value string) error {
	if err := ValidateMaxTokenAutoGroups(value); err != nil {
		return err
	}
	maxCount, _ := strconv.Atoi(value)
	maxTokenAutoGroups.Store(int64(maxCount))
	return nil
}
