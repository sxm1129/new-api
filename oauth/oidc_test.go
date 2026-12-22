package oauth

import (
	"context"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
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

func TestGenericOAuthAccessPolicyRejectsNonFiniteAndNilComparisons(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		cond accessCondition
		want bool
	}{
		{"NaN string rejected by gte", `{"level":"NaN"}`, accessCondition{Field: "level", Op: "gte", Value: 10}, false},
		{"NaN string rejected by eq", `{"level":"NaN"}`, accessCondition{Field: "level", Op: "eq", Value: 10}, false},
		{"NaN string rejected by ne", `{"level":"NaN"}`, accessCondition{Field: "level", Op: "ne", Value: 10}, false},
		{"Inf string rejected by gt", `{"level":"+Inf"}`, accessCondition{Field: "level", Op: "gt", Value: 10}, false},
		{"overflow 1e309 rejected by gte", `{"level":"1e309"}`, accessCondition{Field: "level", Op: "gte", Value: 10}, false},
		{"overflow -1e309 rejected by lte", `{"level":"-1e309"}`, accessCondition{Field: "level", Op: "lte", Value: 10}, false},
		{"NaN string rejected by not_in", `{"level":"NaN"}`, accessCondition{Field: "level", Op: "not_in", Value: []any{"NaN"}}, false},
		{"NaN array rejected by not_contains", `{"scores":["NaN"]}`, accessCondition{Field: "scores", Op: "not_contains", Value: "NaN"}, false},
		{"nil not equal literal string", `{"role":null}`, accessCondition{Field: "role", Op: "eq", Value: "<nil>"}, false},
		{"nil equals nil", `{"role":null}`, accessCondition{Field: "role", Op: "eq", Value: nil}, true},
		{"nil rejected by gte", `{"level":null}`, accessCondition{Field: "level", Op: "gte", Value: 0}, false},
		{"valid numeric gte passes", `{"level":12}`, accessCondition{Field: "level", Op: "gte", Value: 10}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := evaluateAccessCondition(tc.body, tc.cond)
			assert.Equal(t, tc.want, got)
		})
	}
	_, ok := compareAny(math.NaN(), 1)
	assert.False(t, ok)
	_, ok = compareAny(math.Inf(1), 1)
	assert.False(t, ok)
}

func TestOAuthHardeningRejectsInvalidProtoAndNonOKStatus(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prevAddr := system_setting.ServerAddress
	system_setting.ServerAddress = ""
	t.Cleanup(func() { system_setting.ServerAddress = prevAddr })

	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	req := httptest.NewRequest(http.MethodGet, "http://gateway.example.com/oauth/linuxdo", nil)
	req.Header.Set("X-Forwarded-Proto", "javascript")
	c.Request = req
	assert.Equal(t, "http://gateway.example.com/oauth/linuxdo", linuxDORedirectURI(c))

	req2 := httptest.NewRequest(http.MethodGet, "http://gateway.example.com/oauth/linuxdo", nil)
	req2.Header.Set("X-Forwarded-Proto", "https, http")
	c.Request = req2
	assert.Equal(t, "https://gateway.example.com/oauth/linuxdo", linuxDORedirectURI(c))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"access_token":"should-not-accept","id":42}`))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("LINUX_DO_TOKEN_ENDPOINT", srv.URL+"/token")
	t.Setenv("LINUX_DO_USER_ENDPOINT", srv.URL+"/user")
	system_setting.ServerAddress = "https://gateway.example.com"

	linuxdo := &LinuxDOProvider{}
	_, err := linuxdo.ExchangeToken(context.Background(), "code1", c)
	require.Error(t, err)
	_, err = linuxdo.GetUserInfo(context.Background(), &OAuthToken{AccessToken: "tok"})
	require.Error(t, err)

	generic := NewGenericOAuthProvider(&model.CustomOAuthProvider{Name: "Test", Slug: "test", TokenEndpoint: srv.URL + "/token"})
	_, err = generic.ExchangeToken(context.Background(), "code1", c)
	require.Error(t, err)

	oversized := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"sub":"u1","pad":"`))
		buf := make([]byte, (1<<20)+64)
		for i := range buf {
			buf[i] = 'a'
		}
		_, _ = w.Write(buf)
		_, _ = w.Write([]byte(`","banned":true}`))
	}))
	t.Cleanup(oversized.Close)
	genericBig := NewGenericOAuthProvider(&model.CustomOAuthProvider{
		Name:             "Test",
		Slug:             "test",
		TokenEndpoint:    oversized.URL + "/token",
		UserInfoEndpoint: oversized.URL + "/userinfo",
		UserIdField:      "sub",
		AccessPolicy:     `{"logic":"and","conditions":[{"field":"banned","op":"ne","value":true}]}`,
	})
	_, err = genericBig.ExchangeToken(context.Background(), "code1", c)
	require.Error(t, err)
	_, err = genericBig.GetUserInfo(context.Background(), &OAuthToken{AccessToken: "tok", TokenType: "Bearer"})
	require.Error(t, err)
}
