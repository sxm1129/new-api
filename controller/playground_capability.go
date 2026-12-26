package controller

import (
	"net/http"
	"slices"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/service"

	"github.com/gin-gonic/gin"
)

func GetPlaygroundCapabilities(c *gin.Context) {
	group := c.Query("group")
	if group == "" {
		group = c.GetString("group")
	}
	user, err := model.GetUserCache(c.GetInt("id"))
	if err != nil {
		logger.LogError(c, common.LogText("failed to load user cache for playground capabilities: %s", err.Error()))
		common.ApiErrorStatus(c, http.StatusInternalServerError, model.ErrDatabase)
		return
	}
	usable := service.GetUserUsableGroups(user.Group)
	if _, allowed := usable[group]; !allowed || group == "" {
		c.JSON(http.StatusOK, gin.H{"success": true, "data": gin.H{"revision": pluginRevision(), "models": []service.GroupModelCapability{}}})
		return
	}
	var capabilities []service.GroupModelCapability
	if group == "auto" {
		autoGroups := service.GetUserAutoGroup(user.Group)
		if len(autoGroups) == 0 {
			c.JSON(http.StatusOK, gin.H{"success": true, "data": gin.H{"revision": pluginRevision(), "models": []service.GroupModelCapability{}}})
			return
		}
		byModel := make(map[string]*service.GroupModelCapability)
		for _, autoGroup := range autoGroups {
			groupCaps, groupErr := service.GroupModelCapabilities(autoGroup)
			if groupErr != nil {
				logger.LogError(c, common.LogText("failed to load playground capabilities for group %s: %s", autoGroup, groupErr.Error()))
				common.ApiErrorStatus(c, http.StatusInternalServerError, model.ErrDatabase)
				return
			}
			for _, cap := range groupCaps {
				key := jsplugin.ASCIIFold(cap.Model)
				merged := byModel[key]
				if merged == nil {
					merged = &service.GroupModelCapability{Model: cap.Model}
					byModel[key] = merged
				}
				for _, op := range cap.Operations {
					if !slices.Contains(merged.Operations, op) {
						merged.Operations = append(merged.Operations, op)
					}
				}
			}
		}
		capabilities = make([]service.GroupModelCapability, 0, len(byModel))
		for _, merged := range byModel {
			slices.Sort(merged.Operations)
			merged.Available = len(merged.Operations) > 0
			if !merged.Available {
				merged.ReasonCode = "no_supported_operation"
			}
			capabilities = append(capabilities, *merged)
		}
		slices.SortFunc(capabilities, func(a, b service.GroupModelCapability) int {
			return strings.Compare(a.Model, b.Model)
		})
	} else {
		capabilities, err = service.GroupModelCapabilities(group)
		if err != nil {
			logger.LogError(c, common.LogText("failed to load playground capabilities for group %s: %s", group, err.Error()))
			common.ApiErrorStatus(c, http.StatusInternalServerError, model.ErrDatabase)
			return
		}
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "data": gin.H{"revision": pluginRevision(), "models": capabilities}})
}

func pluginRevision() uint64 {
	generation := jsplugin.DefaultRegistry.Generation()
	if generation == nil {
		return 0
	}
	return generation.Number
}
