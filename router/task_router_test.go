/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.

For commercial licensing, please contact support@quantumnous.com
*/
package router

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Gin panics at registration time when routes sharing a path position use
// different wildcard names, which unit tests that build their own routers
// never catch. Registering against a real engine is the only guard.
func TestSetTaskRouterRegistersWithoutConflict(t *testing.T) {
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	require.NotPanics(t, func() { SetTaskRouter(engine) })

	routes := engine.Routes()
	require.Len(t, routes, 5)
	actual := make(map[string]struct{}, len(routes))
	for _, route := range routes {
		actual[route.Method+" "+route.Path] = struct{}{}
	}
	assert.Contains(t, actual, http.MethodPost+" /v1/tasks/:key")
	assert.Contains(t, actual, http.MethodGet+" /v1/tasks/:key")
	assert.Contains(t, actual, http.MethodGet+" /v1/tasks/:key/artifacts")
	assert.Contains(t, actual, http.MethodGet+" /v1/tasks/:key/artifacts/:artifact_key/content")
	assert.Contains(t, actual, http.MethodHead+" /v1/tasks/:key/artifacts/:artifact_key/content")
	for route := range actual {
		assert.NotContains(t, route, "/native/")
	}
}

var taskRateLimitTestUserSeq atomic.Int64

func TestTaskSubmitRouteEnforcesModelRequestRateLimit(t *testing.T) {
	setupRelayRouterTestDB(t)
	require.NoError(t, i18n.Init())

	origEnabled := setting.ModelRequestRateLimitEnabled
	origCount := setting.ModelRequestRateLimitCount
	origSuccessCount := setting.ModelRequestRateLimitSuccessCount
	origDuration := setting.ModelRequestRateLimitDurationMinutes
	origGroupLimits := setting.ModelRequestRateLimitGroup2JSONString()
	setting.ModelRequestRateLimitEnabled = true
	setting.ModelRequestRateLimitCount = 1
	setting.ModelRequestRateLimitSuccessCount = 100
	setting.ModelRequestRateLimitDurationMinutes = 1
	require.NoError(t, setting.UpdateModelRequestRateLimitGroupByJSONString(`{}`))
	t.Cleanup(func() {
		setting.ModelRequestRateLimitEnabled = origEnabled
		setting.ModelRequestRateLimitCount = origCount
		setting.ModelRequestRateLimitSuccessCount = origSuccessCount
		setting.ModelRequestRateLimitDurationMinutes = origDuration
		require.NoError(t, setting.UpdateModelRequestRateLimitGroupByJSONString(origGroupLimits))
	})

	user := model.User{
		Id:       int(9100000 + taskRateLimitTestUserSeq.Add(1)),
		Username: "task-ratelimit-user",
		Status:   common.UserStatusEnabled,
		Group:    "default",
		Quota:    100,
	}
	require.NoError(t, model.DB.Create(&user).Error)
	require.NoError(t, model.DB.Create(&model.Token{
		UserId:         user.Id,
		Key:            "taskratelimitkey",
		Status:         common.TokenStatusEnabled,
		ExpiredTime:    -1,
		UnlimitedQuota: true,
	}).Error)

	engine := gin.New()
	SetTaskRouter(engine)

	send := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/tasks/nonexistent-plugin", strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer taskratelimitkey")
		req.Header.Set("Content-Type", "application/json")
		engine.ServeHTTP(rec, req)
		return rec
	}

	first := send()
	assert.NotEqual(t, http.StatusTooManyRequests, first.Code)

	second := send()
	assert.Equal(t, http.StatusTooManyRequests, second.Code)
}
