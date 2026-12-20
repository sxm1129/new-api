package oauth

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOIDCProvider_GetName(t *testing.T) {
	settings := system_setting.GetOIDCSettings()
	originalDisplayName := settings.DisplayName
	defer func() { settings.DisplayName = originalDisplayName }()

	p := &OIDCProvider{}

	settings.DisplayName = ""
	assert.Equal(t, "OIDC", p.GetName())

	settings.DisplayName = "  Acme SSO  "
	assert.Equal(t, "Acme SSO", p.GetName())
}

func TestLinuxDOExchangeTokenRedirectURIUsesConfiguredServerAddress(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const serverAddress = "https://gateway.example.com"
	previousAddress := system_setting.ServerAddress
	previousClientID := common.LinuxDOClientId
	previousClientSecret := common.LinuxDOClientSecret
	system_setting.ServerAddress = serverAddress
	common.LinuxDOClientId = "linuxdo-client"
	common.LinuxDOClientSecret = "linuxdo-secret"
	t.Cleanup(func() {
		system_setting.ServerAddress = previousAddress
		common.LinuxDOClientId = previousClientID
		common.LinuxDOClientSecret = previousClientSecret
	})

	var posted url.Values
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "unreadable body", http.StatusBadRequest)
			return
		}
		posted, err = url.ParseQuery(string(body))
		if err != nil {
			http.Error(w, "unreadable form", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"upstream-access-token"}`))
	}))
	t.Cleanup(upstream.Close)
	t.Setenv("LINUX_DO_TOKEN_ENDPOINT", upstream.URL)

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	request := httptest.NewRequest(http.MethodGet, "http://internal.proxy/api/oauth/linuxdo", nil)
	request.Host = "internal.proxy"
	request.Header.Set("X-Forwarded-Proto", "http")
	ctx.Request = request

	token, err := (&LinuxDOProvider{}).ExchangeToken(context.Background(), "test-auth-code", ctx)
	require.NoError(t, err)
	require.NotNil(t, token)
	require.NotNil(t, posted)

	redirectURI := posted.Get("redirect_uri")
	assert.Equal(t, serverAddress+"/oauth/linuxdo", redirectURI)
	assert.NotContains(t, redirectURI, "/api/oauth/linuxdo")
	assert.NotContains(t, redirectURI, "internal.proxy")
}

func TestLinuxDOExchangeTokenUsesRequestHostWhenServerAddressIsEmpty(t *testing.T) {
	gin.SetMode(gin.TestMode)
	previousAddress := system_setting.ServerAddress
	previousClientID := common.LinuxDOClientId
	previousClientSecret := common.LinuxDOClientSecret
	system_setting.ServerAddress = ""
	common.LinuxDOClientId = "linuxdo-client"
	common.LinuxDOClientSecret = "linuxdo-secret"
	t.Cleanup(func() {
		system_setting.ServerAddress = previousAddress
		common.LinuxDOClientId = previousClientID
		common.LinuxDOClientSecret = previousClientSecret
	})

	var posted url.Values
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "unreadable body", http.StatusBadRequest)
			return
		}
		posted, err = url.ParseQuery(string(body))
		if err != nil {
			http.Error(w, "unreadable form", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"upstream-access-token"}`))
	}))
	t.Cleanup(upstream.Close)
	t.Setenv("LINUX_DO_TOKEN_ENDPOINT", upstream.URL)

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	request := httptest.NewRequest(http.MethodGet, "https://gateway.example.com/api/oauth/linuxdo", nil)
	request.Host = "gateway.example.com"
	request.Header.Set("X-Forwarded-Proto", "https")
	ctx.Request = request

	token, err := (&LinuxDOProvider{}).ExchangeToken(context.Background(), "test-auth-code", ctx)
	require.NoError(t, err)
	require.NotNil(t, token)
	require.NotNil(t, posted)
	assert.Equal(t, "https://gateway.example.com/oauth/linuxdo", posted.Get("redirect_uri"))
}

func TestLinuxDODecodeJsonRejectsMalformedResponses(t *testing.T) {
	gin.SetMode(gin.TestMode)
	previousAddress := system_setting.ServerAddress
	previousClientID := common.LinuxDOClientId
	previousClientSecret := common.LinuxDOClientSecret
	system_setting.ServerAddress = "https://gateway.example.com"
	common.LinuxDOClientId = "linuxdo-client"
	common.LinuxDOClientSecret = "linuxdo-secret"
	t.Cleanup(func() {
		system_setting.ServerAddress = previousAddress
		common.LinuxDOClientId = previousClientID
		common.LinuxDOClientSecret = previousClientSecret
	})

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{invalid`))
	}))
	t.Cleanup(upstream.Close)
	t.Setenv("LINUX_DO_TOKEN_ENDPOINT", upstream.URL+"/token")
	t.Setenv("LINUX_DO_USER_ENDPOINT", upstream.URL+"/user")

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodGet, "https://gateway.example.com/api/oauth/linuxdo", nil)

	token, err := (&LinuxDOProvider{}).ExchangeToken(context.Background(), "test-auth-code", ctx)
	assert.Nil(t, token)
	require.Error(t, err)

	user, err := (&LinuxDOProvider{}).GetUserInfo(context.Background(), &OAuthToken{AccessToken: "token"})
	assert.Nil(t, user)
	require.Error(t, err)
}
