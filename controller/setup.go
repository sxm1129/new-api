package controller

import (
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

func isSystemSetup() bool {
	common.OptionMapRWMutex.RLock()
	defer common.OptionMapRWMutex.RUnlock()
	return constant.Setup
}

func markSystemSetup() {
	common.OptionMapRWMutex.Lock()
	constant.Setup = true
	common.OptionMapRWMutex.Unlock()
}

var errSetupAlreadyInitialized = errors.New("system is already initialized")

type setupRootCreateError struct {
	err error
}

func (e setupRootCreateError) Error() string { return e.err.Error() }
func (e setupRootCreateError) Unwrap() error { return e.err }

type Setup struct {
	Status       bool   `json:"status"`
	RootInit     bool   `json:"root_init"`
	DatabaseType string `json:"database_type"`
}

type SetupRequest struct {
	Username           string `json:"username"`
	Password           string `json:"password"`
	ConfirmPassword    string `json:"confirmPassword"`
	SelfUseModeEnabled bool   `json:"SelfUseModeEnabled"`
	DemoSiteEnabled    bool   `json:"DemoSiteEnabled"`
}

func GetSetup(c *gin.Context) {
	status := isSystemSetup()
	if !status && model.GetSetup() != nil {
		markSystemSetup()
		status = true
	}
	setup := Setup{
		Status: status,
	}
	if status {
		c.JSON(200, gin.H{
			"success": true,
			"data":    setup,
		})
		return
	}
	setup.RootInit = model.RootUserExists()
	setup.DatabaseType = string(common.MainDatabaseType())
	c.JSON(200, gin.H{
		"success": true,
		"data":    setup,
	})
}

func PostSetup(c *gin.Context) {
	// Fast path if this node already knows setup is completed.
	if isSystemSetup() {
		common.ApiErrorT(c, "The system is already initialized")
		return
	}
	// Multi-node deployments may have a stale in-memory flag on nodes that did
	// not handle the setup request; check the database before accepting input.
	if model.GetSetup() != nil {
		markSystemSetup()
		common.ApiErrorT(c, "The system is already initialized")
		return
	}

	var req SetupRequest
	err := c.ShouldBindJSON(&req)
	if err != nil {
		common.ApiErrorT(c, "Invalid parameters")
		return
	}

	// Check if root user already exists before hashing password.
	rootExists := model.RootUserExists()
	username := strings.TrimSpace(req.Username)
	var hashedPassword string

	// If root doesn't exist, validate and hash admin credentials before entering the DB transaction.
	if !rootExists {
		if username == "" {
			common.ApiErrorT(c, "Please enter an administrator username")
			return
		}
		// Validate username length: max 12 runes to align with model.User validation
		if utf8.RuneCountInString(username) > 12 {
			common.ApiErrorT(c, "Username must be {{max}} characters or fewer", map[string]any{"max": 12})
			return
		}
		// Validate password
		if req.Password != req.ConfirmPassword {
			common.ApiErrorT(c, "Passwords do not match")
			return
		}

		if err := common.ValidateNewAccountPassword(req.Password); err != nil {
			c.JSON(200, gin.H{
				"success": false,
				"message": err.Error(),
			})
			return
		}

		hashedPassword, err = common.HashAccountPassword(req.Password)
		if err != nil {
			common.ApiErrorT(c, "System error: {{error}}", map[string]any{"error": err.Error()})
			return
		}
	}

	err = model.DB.Transaction(func(tx *gorm.DB) error {
		var setupCount int64
		if err := tx.Model(&model.Setup{}).Count(&setupCount).Error; err != nil {
			return err
		}
		if setupCount > 0 {
			return errSetupAlreadyInitialized
		}

		var rootCount int64
		if err := tx.Model(&model.User{}).Where("role = ?", common.RoleRootUser).Count(&rootCount).Error; err != nil {
			return err
		}
		if rootCount == 0 {
			if username == "" || hashedPassword == "" {
				return setupRootCreateError{err: errors.New("administrator credentials are required")}
			}
			rootUser := model.User{
				Username:    username,
				Password:    hashedPassword,
				Role:        common.RoleRootUser,
				Status:      common.UserStatusEnabled,
				DisplayName: "Root User",
				AccessToken: nil,
				Quota:       100000000,
			}
			if err := tx.Create(&rootUser).Error; err != nil {
				return setupRootCreateError{err: err}
			}
		}

		// Explicit singleton ID closes concurrent setup races on an empty table
		// across SQLite, MySQL, and PostgreSQL.
		setup := model.Setup{
			ID:            1,
			Version:       common.Version,
			InitializedAt: time.Now().Unix(),
		}
		return tx.Create(&setup).Error
	})
	if err != nil {
		if errors.Is(err, errSetupAlreadyInitialized) || model.GetSetup() != nil {
			markSystemSetup()
			common.ApiErrorT(c, "The system is already initialized")
			return
		}
		var rootCreateErr setupRootCreateError
		if errors.As(err, &rootCreateErr) {
			common.ApiErrorT(c, "Failed to create the administrator account: {{error}}", map[string]any{"error": rootCreateErr.Error()})
			return
		}
		common.ApiErrorT(c, "Failed to initialize the system: {{error}}", map[string]any{"error": err.Error()})
		return
	}

	// Update setup status only after the database transaction commits.
	markSystemSetup()

	// Save operation modes to database for persistence (also updates in-memory flags under OptionMapRWMutex).
	// UpdateOption compares the previous self-use mode to refresh cached prices.
	err = model.UpdateOption("SelfUseModeEnabled", boolToString(req.SelfUseModeEnabled))
	if err != nil {
		common.ApiErrorT(c, "Failed to save the self-use mode setting: {{error}}", map[string]any{"error": err.Error()})
		return
	}

	err = model.UpdateOption("DemoSiteEnabled", boolToString(req.DemoSiteEnabled))
	if err != nil {
		common.ApiErrorT(c, "Failed to save the demo site mode setting: {{error}}", map[string]any{"error": err.Error()})
		return
	}

	common.ApiSuccessT(c, "System initialized successfully", nil)
}

func boolToString(b bool) string {
	if b {
		return "true"
	}
	return "false"
}
