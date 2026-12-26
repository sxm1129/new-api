package controller

import (
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

const (
	maxVolcAssetProxyBodyBytes  = 256 << 10 // 256KB
	maxVolcAssetAdminBodyBytes  = 64 << 10  // 64KB
	maxVolcAssetBaseURLLen      = 255
	maxVolcAssetAccessKeyIDLen  = 255
	maxVolcAssetProjectNameLen  = 128
	maxVolcAssetDefaultGroupLen = 128
)

// VolcAssetCredentialView is the admin API view for a channel's VolcAsset
// credential. It never exposes SecretKey in plaintext.
type VolcAssetCredentialView struct {
	Configured     bool   `json:"configured"`
	BaseURL        string `json:"base_url"`
	AccessKeyID    string `json:"access_key_id"`
	HasSecretKey   bool   `json:"has_secret_key"`
	ProjectName    string `json:"project_name"`
	DefaultGroup   string `json:"default_group"`
	ProviderFlavor string `json:"provider_flavor"`
	UpdatedTime    int64  `json:"updated_time"`
}

type channelVolcAssetRequest struct {
	BaseURL        string `json:"base_url"`
	AccessKeyID    string `json:"access_key_id"`
	SecretKey      string `json:"secret_key"`
	ProjectName    string `json:"project_name"`
	DefaultGroup   string `json:"default_group"`
	ProviderFlavor string `json:"provider_flavor"`
}

func toVolcAssetCredentialView(cred *model.VolcAssetCredential) VolcAssetCredentialView {
	if cred == nil {
		return VolcAssetCredentialView{Configured: false}
	}
	return VolcAssetCredentialView{
		Configured:     true,
		BaseURL:        cred.BaseURL,
		AccessKeyID:    cred.AccessKeyID,
		HasSecretKey:   strings.TrimSpace(cred.SecretKey) != "",
		ProjectName:    cred.ProjectName,
		DefaultGroup:   cred.DefaultGroup,
		ProviderFlavor: cred.ProviderFlavor,
		UpdatedTime:    cred.UpdatedTime,
	}
}

func respondVolcAssetProxyError(c *gin.Context, statusCode int, code, message string) {
	c.JSON(statusCode, gin.H{
		"error": gin.H{
			"message": common.MessageWithRequestId(message, c.GetString(common.RequestIdKey)),
			"type":    "volc_asset_error",
			"code":    code,
		},
	})
}

func readStringMapFieldFold(m map[string]any, targetKey string) string {
	for k, raw := range m {
		if !strings.EqualFold(strings.TrimSpace(k), targetKey) {
			continue
		}
		if s, ok := raw.(string); ok {
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}

// ProxyVolcAssetArk serves POST /v1/video/assets/ark for tenant-isolated Ark
// asset control-plane actions.
func ProxyVolcAssetArk(c *gin.Context) {
	var rawBody []byte
	if c.Request != nil && c.Request.Body != nil {
		if c.Request.ContentLength > maxVolcAssetProxyBodyBytes {
			respondVolcAssetProxyError(c, http.StatusRequestEntityTooLarge, "request_body_too_large", "request body exceeds 256KB limit")
			return
		}
		var err error
		rawBody, err = io.ReadAll(io.LimitReader(c.Request.Body, maxVolcAssetProxyBodyBytes+1))
		if err != nil {
			respondVolcAssetProxyError(c, http.StatusBadRequest, "read_body_failed", "failed to read request body")
			return
		}
		if len(rawBody) > maxVolcAssetProxyBodyBytes {
			respondVolcAssetProxyError(c, http.StatusRequestEntityTooLarge, "request_body_too_large", "request body exceeds 256KB limit")
			return
		}
	}

	bodyMap := make(map[string]any)
	trimmedBody := strings.TrimSpace(string(rawBody))
	if trimmedBody != "" {
		if trimmedBody[0] != '{' {
			respondVolcAssetProxyError(c, http.StatusBadRequest, "invalid_json", "request body must be a valid JSON object")
			return
		}
		if err := common.Unmarshal(rawBody, &bodyMap); err != nil || bodyMap == nil {
			respondVolcAssetProxyError(c, http.StatusBadRequest, "invalid_json", "request body must be a valid JSON object")
			return
		}
		if dupErr := service.ValidateVolcAssetBodyKeyUniqueness(bodyMap); dupErr != nil {
			respondVolcAssetProxyError(c, dupErr.StatusCode, dupErr.Code, dupErr.Message)
			return
		}
	}

	version := strings.TrimSpace(c.Query("Version"))
	if version == "" {
		version = readStringMapFieldFold(bodyMap, "version")
	}
	if version != service.VolcAssetAPIVersion {
		respondVolcAssetProxyError(c, http.StatusBadRequest, "invalid_version", "Version must be 2024-01-01")
		return
	}

	rawAction := strings.TrimSpace(c.Query("Action"))
	if rawAction == "" {
		rawAction = readStringMapFieldFold(bodyMap, "action")
	}
	action, allowed := service.NormalizeVolcAssetAction(rawAction)
	if !allowed {
		respondVolcAssetProxyError(c, http.StatusBadRequest, "unsupported_action", "unsupported Action parameter")
		return
	}

	modelName := strings.TrimSpace(c.Query("model"))
	if modelName == "" {
		modelName = readStringMapFieldFold(bodyMap, "model")
	}
	if common.GetContextKeyBool(c, constant.ContextKeyTokenModelLimitEnabled) {
		rawLimits, ok := common.GetContextKey(c, constant.ContextKeyTokenModelLimit)
		if !ok {
			respondVolcAssetProxyError(c, http.StatusForbidden, "token_model_forbidden", "token has no model access")
			return
		}
		tokenModelLimit, ok := rawLimits.(map[string]bool)
		if !ok || len(tokenModelLimit) == 0 {
			respondVolcAssetProxyError(c, http.StatusForbidden, "token_model_forbidden", "token has no model access")
			return
		}
		hasAnyAllowed := false
		for _, permitted := range tokenModelLimit {
			if permitted {
				hasAnyAllowed = true
				break
			}
		}
		if !hasAnyAllowed {
			respondVolcAssetProxyError(c, http.StatusForbidden, "token_model_forbidden", "token has no model access")
			return
		}
		if modelName != "" && !middleware.TokenModelLimitAllows(tokenModelLimit, modelName) {
			respondVolcAssetProxyError(c, http.StatusForbidden, "token_model_forbidden", "token has no access to the requested model")
			return
		}
	}

	respBytes, assetErr := service.ProxyVolcAssetArkAction(c, service.VolcAssetProxyRequest{
		Action:  action,
		Version: version,
		Model:   modelName,
		Body:    bodyMap,
	})
	if assetErr != nil {
		respondVolcAssetProxyError(c, assetErr.StatusCode, assetErr.Code, assetErr.Message)
		return
	}
	c.Data(http.StatusOK, "application/json; charset=utf-8", respBytes)
}

func parseVolcAssetChannelID(c *gin.Context) (int, bool) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		common.ApiErrorT(c, "Invalid parameters")
		return 0, false
	}
	if _, err := model.GetChannelById(id, false); err != nil {
		common.ApiErrorT(c, "Channel does not exist")
		return 0, false
	}
	return id, true
}

// GetChannelVolcAsset serves GET /api/channel/:id/volc-asset.
func GetChannelVolcAsset(c *gin.Context) {
	channelID, ok := parseVolcAssetChannelID(c)
	if !ok {
		return
	}
	cred, err := model.GetVolcAssetCredentialByChannelId(channelID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			common.ApiSuccess(c, VolcAssetCredentialView{Configured: false})
			return
		}
		common.SysError(common.LogText("failed to load volc asset credential for channel #%d: %v", channelID, err))
		common.ApiErrorT(c, "Failed to load VolcAsset configuration")
		return
	}
	common.ApiSuccess(c, toVolcAssetCredentialView(cred))
}

// UpsertChannelVolcAsset serves PUT /api/channel/:id/volc-asset.
func UpsertChannelVolcAsset(c *gin.Context) {
	channelID, ok := parseVolcAssetChannelID(c)
	if !ok {
		return
	}
	if c.Request == nil || c.Request.Body == nil {
		common.ApiErrorT(c, "Invalid parameters")
		return
	}
	raw, err := io.ReadAll(io.LimitReader(c.Request.Body, maxVolcAssetAdminBodyBytes+1))
	if err != nil {
		common.ApiErrorT(c, "Invalid parameters")
		return
	}
	if len(raw) > maxVolcAssetAdminBodyBytes {
		common.ApiErrorT(c, "Request body too large")
		return
	}
	var req channelVolcAssetRequest
	if err := common.Unmarshal(raw, &req); err != nil {
		common.ApiErrorT(c, "Invalid parameters")
		return
	}

	baseURL := strings.TrimSpace(req.BaseURL)
	accessKeyID := strings.TrimSpace(req.AccessKeyID)
	secretKey := strings.TrimSpace(req.SecretKey)
	projectName := strings.TrimSpace(req.ProjectName)
	defaultGroup := strings.TrimSpace(req.DefaultGroup)
	flavor := strings.ToLower(strings.TrimSpace(req.ProviderFlavor))

	if len(baseURL) > maxVolcAssetBaseURLLen {
		common.ApiErrorT(c, "Asset Base URL is invalid")
		return
	}
	if err := service.ValidateVolcAssetBaseURL(baseURL); err != nil {
		common.ApiErrorT(c, "Asset Base URL is invalid")
		return
	}
	if accessKeyID == "" {
		common.ApiErrorT(c, "Access Key ID is required")
		return
	}
	if len(accessKeyID) > maxVolcAssetAccessKeyIDLen ||
		utf8.RuneCountInString(projectName) > maxVolcAssetProjectNameLen ||
		utf8.RuneCountInString(defaultGroup) > maxVolcAssetDefaultGroupLen {
		common.ApiErrorT(c, "Invalid parameters")
		return
	}
	switch flavor {
	case "", model.VolcAssetProviderFlavorVolcengine, model.VolcAssetProviderFlavorShanhai:
	default:
		common.ApiErrorT(c, "Provider flavor is invalid")
		return
	}

	saved, err := model.UpsertVolcAssetCredential(&model.VolcAssetCredential{
		ChannelId:      channelID,
		BaseURL:        baseURL,
		AccessKeyID:    accessKeyID,
		SecretKey:      secretKey,
		ProjectName:    projectName,
		DefaultGroup:   defaultGroup,
		ProviderFlavor: flavor,
	})
	if err != nil {
		switch {
		case errors.Is(err, model.ErrVolcAssetSecretKeyMissing):
			common.ApiErrorT(c, "Secret Key is required")
		case errors.Is(err, model.ErrVolcAssetSecretRequiredOnChange):
			common.ApiErrorT(c, "Secret Key must be re-entered when changing Asset Base URL or Access Key ID")
		case errors.Is(err, model.ErrVolcAssetInvalidChannel):
			common.ApiErrorT(c, "Invalid parameters")
		default:
			common.SysError(common.LogText("failed to save volc asset credential for channel #%d: %v", channelID, err))
			common.ApiErrorT(c, "Failed to save VolcAsset configuration")
		}
		return
	}

	recordManageAudit(c, "channel.volc_asset.upsert", map[string]any{
		"channel_id":      channelID,
		"base_url":        saved.BaseURL,
		"provider_flavor": saved.ProviderFlavor,
		"secret_updated":  secretKey != "",
	})
	common.ApiSuccess(c, toVolcAssetCredentialView(saved))
}

// DeleteChannelVolcAsset serves DELETE /api/channel/:id/volc-asset.
func DeleteChannelVolcAsset(c *gin.Context) {
	channelID, ok := parseVolcAssetChannelID(c)
	if !ok {
		return
	}
	if err := model.DeleteVolcAssetCredentialByChannelId(channelID); err != nil {
		common.SysError(common.LogText("failed to delete volc asset credential for channel #%d: %v", channelID, err))
		common.ApiErrorT(c, "Failed to delete VolcAsset configuration")
		return
	}
	recordManageAudit(c, "channel.volc_asset.delete", map[string]any{
		"channel_id": channelID,
	})
	common.ApiSuccess(c, gin.H{"deleted": true, "bindings_retained": true, "remote_assets_deleted": false})
}

// TestChannelVolcAsset serves POST /api/channel/:id/volc-asset/test.
func TestChannelVolcAsset(c *gin.Context) {
	channelID, ok := parseVolcAssetChannelID(c)
	if !ok {
		return
	}
	var override *service.VolcAssetCredentialTestOverride
	if c.Request != nil && c.Request.Body != nil {
		raw, err := io.ReadAll(io.LimitReader(c.Request.Body, maxVolcAssetAdminBodyBytes+1))
		if err != nil {
			common.ApiErrorT(c, "Invalid parameters")
			return
		}
		if len(raw) > maxVolcAssetAdminBodyBytes {
			common.ApiErrorT(c, "Request body too large")
			return
		}
		if len(strings.TrimSpace(string(raw))) > 0 {
			var req channelVolcAssetRequest
			if err := common.Unmarshal(raw, &req); err != nil {
				common.ApiErrorT(c, "Invalid parameters")
				return
			}
			override = &service.VolcAssetCredentialTestOverride{
				BaseURL:        req.BaseURL,
				AccessKeyID:    req.AccessKeyID,
				SecretKey:      req.SecretKey,
				ProjectName:    req.ProjectName,
				DefaultGroup:   req.DefaultGroup,
				ProviderFlavor: req.ProviderFlavor,
			}
		}
	}

	result, err := service.TestVolcAssetCredential(c.Request.Context(), channelID, override)
	if err != nil {
		switch {
		case errors.Is(err, service.ErrVolcAssetNotConfigured):
			common.ApiErrorT(c, "VolcAsset credential is not configured")
		case errors.Is(err, service.ErrVolcAssetInvalidBaseURL):
			common.ApiErrorT(c, "Asset Base URL is invalid")
		case errors.Is(err, service.ErrVolcAssetAccessKeyRequired):
			common.ApiErrorT(c, "Access Key ID is required")
		case errors.Is(err, service.ErrVolcAssetInvalidProviderFlavor):
			common.ApiErrorT(c, "Provider flavor is invalid")
		case errors.Is(err, service.ErrVolcAssetInvalidParameters):
			common.ApiErrorT(c, "Invalid parameters")
		case errors.Is(err, model.ErrVolcAssetSecretKeyMissing):
			common.ApiErrorT(c, "Secret Key is required")
		case errors.Is(err, model.ErrVolcAssetSecretRequiredOnChange):
			common.ApiErrorT(c, "Secret Key must be re-entered when changing Asset Base URL or Access Key ID")
		default:
			common.SysError(common.LogText("failed to test volc asset credential for channel #%d: %v", channelID, err))
			common.ApiErrorT(c, "Failed to test VolcAsset connection")
		}
		return
	}
	common.ApiSuccess(c, result)
}
