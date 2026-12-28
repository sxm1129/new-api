package controller

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/oauth"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestGetStatusReturnsEffectiveOIDCDisplayName(t *testing.T) {
	settings := system_setting.GetOIDCSettings()
	originalDisplayName := settings.DisplayName
	originalOptionMap := common.OptionMap
	t.Cleanup(func() {
		settings.DisplayName = originalDisplayName
		common.OptionMap = originalOptionMap
	})
	common.OptionMap = map[string]string{}

	tests := []struct {
		name        string
		displayName string
		want        string
	}{
		{
			name:        "custom name is trimmed",
			displayName: "  Acme SSO  ",
			want:        "Acme SSO",
		},
		{
			name:        "whitespace-only name falls back",
			displayName: "   ",
			want:        "OIDC",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			settings.DisplayName = tt.displayName
			response := httptest.NewRecorder()
			context, _ := gin.CreateTestContext(response)
			context.Request = httptest.NewRequest(http.MethodGet, "/api/status", nil)

			GetStatus(context)

			var payload struct {
				Success bool           `json:"success"`
				Data    map[string]any `json:"data"`
			}
			require.NoError(t, common.Unmarshal(response.Body.Bytes(), &payload))
			require.True(t, payload.Success)
			assert.Equal(t, tt.want, payload.Data["oidc_display_name"])
		})
	}
}

func useVerificationRedis(t *testing.T) *miniredis.Miniredis {
	t.Helper()
	previousEnabled := common.RedisEnabled
	previousClient := common.RDB
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	require.NoError(t, client.Ping(context.Background()).Err())
	common.RedisEnabled = true
	common.RDB = client
	t.Cleanup(func() {
		_ = client.Close()
		common.RedisEnabled = previousEnabled
		common.RDB = previousClient
	})
	return server
}

func TestVerificationCodeSingleUseUnderConcurrency(t *testing.T) {
	useVerificationRedis(t)
	const email = "concurrent@example.com"
	const code = "concurrent-code"
	require.NoError(t, common.RegisterVerificationCodeWithKey(email, code, common.PasswordResetPurpose))

	var wg sync.WaitGroup
	var successes atomic.Int32
	for range 8 {
		wg.Go(func() {
			if common.VerifyCodeWithKey(email, code, common.PasswordResetPurpose) {
				successes.Add(1)
			}
		})
	}
	wg.Wait()

	assert.Equal(t, int32(1), successes.Load())
	assert.False(t, common.VerifyCodeWithKey(email, code, common.PasswordResetPurpose))
}

func TestVerificationCodeRejectsReuse(t *testing.T) {
	server := useVerificationRedis(t)
	const email = "reuse@example.com"
	const code = "123456"
	require.NoError(t, common.RegisterVerificationCodeWithKey(email, code, common.EmailVerificationPurpose))
	keys := server.Keys()
	require.Len(t, keys, 1)
	assert.InDelta(t, float64(time.Duration(common.VerificationValidMinutes)*time.Minute), float64(server.TTL(keys[0])), float64(5*time.Second))

	assert.False(t, common.VerifyCodeWithKey(email, "123457", common.EmailVerificationPurpose))
	assert.True(t, common.VerifyCodeWithKey(email, code, common.EmailVerificationPurpose))
	assert.False(t, common.VerifyCodeWithKey(email, code, common.EmailVerificationPurpose))
}

func TestVerificationCodeRejectsExpiredCode(t *testing.T) {
	server := useVerificationRedis(t)
	const email = "expired@example.com"
	const code = "expired-code"
	require.NoError(t, common.RegisterVerificationCodeWithKey(email, code, common.PasswordResetPurpose))

	server.FastForward(time.Duration(common.VerificationValidMinutes)*time.Minute + time.Second)

	assert.False(t, common.VerifyCodeWithKey(email, code, common.PasswordResetPurpose))
}

func TestVerificationCodeDoesNotFallBackToMemoryWhenRedisUnavailable(t *testing.T) {
	server := useVerificationRedis(t)
	client := common.RDB
	const email = "stored@example.com"
	const code = "stored-code"
	require.NoError(t, common.RegisterVerificationCodeWithKey(email, code, common.EmailVerificationPurpose))

	common.RedisEnabled = false
	common.RDB = nil
	logs := captureServerLogs(t)
	assert.False(t, common.VerifyCodeWithKey(email, code, common.EmailVerificationPurpose))
	assert.NotContains(t, logs.String(), code)

	common.RedisEnabled = true
	common.RDB = client
	assert.True(t, common.VerifyCodeWithKey(email, code, common.EmailVerificationPurpose))
	assert.False(t, common.VerifyCodeWithKey(email, code, common.EmailVerificationPurpose))

	common.RedisEnabled = true
	common.RDB = nil
	err := common.RegisterVerificationCodeWithKey("memory@example.com", "memory-code", common.PasswordResetPurpose)
	require.Error(t, err)
	assert.False(t, common.VerifyCodeWithKey("memory@example.com", "memory-code", common.PasswordResetPurpose))
	assert.NotContains(t, logs.String(), "memory-code")

	common.RDB = client
	assert.False(t, common.VerifyCodeWithKey("memory@example.com", "memory-code", common.PasswordResetPurpose))
	for _, key := range server.Keys() {
		value, err := server.Get(key)
		require.NoError(t, err)
		assert.NotEqual(t, "memory-code", value)
	}
}

type passwordResetBody struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
	Data    string `json:"data"`
}

func setupPasswordResetFixture(t *testing.T) (*miniredis.Miniredis, *model.User, string) {
	t.Helper()
	previousMode := gin.Mode()
	gin.SetMode(gin.TestMode)
	server := useVerificationRedis(t)
	previousDB, previousLogDB := model.DB, model.LOG_DB
	previousType := common.MainDatabaseType()
	previousRegister := common.RegisterEnabled
	previousPasswordRegister := common.PasswordRegisterEnabled
	previousEmailVerification := common.EmailVerificationEnabled
	previousPasswordLogin := common.PasswordLoginEnabled
	common.RegisterEnabled = true
	common.PasswordRegisterEnabled = true
	common.EmailVerificationEnabled = true
	common.PasswordLoginEnabled = true
	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.UserSession{}))
	model.DB, model.LOG_DB = db, db
	common.SetMainDatabaseType(common.DatabaseTypeSQLite)
	hash, err := common.HashAccountPassword("old-password-1")
	require.NoError(t, err)
	user := &model.User{
		Username: "reset-user",
		Password: hash,
		Email:    "reset@example.com",
		Role:     common.RoleCommonUser,
		Status:   common.UserStatusEnabled,
		Group:    "default",
		AffCode:  "reset-aff",
	}
	require.NoError(t, model.DB.Create(user).Error)
	t.Cleanup(func() {
		gin.SetMode(previousMode)
		model.DB, model.LOG_DB = previousDB, previousLogDB
		common.SetMainDatabaseType(previousType)
		common.RegisterEnabled = previousRegister
		common.PasswordRegisterEnabled = previousPasswordRegister
		common.EmailVerificationEnabled = previousEmailVerification
		common.PasswordLoginEnabled = previousPasswordLogin
		_ = sqlDB.Close()
	})
	t.Cleanup(func() {
		_ = WaitForAccountEmails(t.Context())
	})
	return server, user, hash
}

func postPasswordReset(email, token string) *httptest.ResponseRecorder {
	payload, err := common.Marshal(map[string]string{"email": email, "token": token})
	if err != nil {
		panic(err)
	}
	response := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(response)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/api/user/reset", bytes.NewReader(payload))
	ctx.Request.Header.Set("Content-Type", "application/json")
	ResetPassword(ctx)
	return response
}

func readPasswordReset(t *testing.T, response *httptest.ResponseRecorder) passwordResetBody {
	t.Helper()
	var body passwordResetBody
	require.NoError(t, common.Unmarshal(response.Body.Bytes(), &body))
	return body
}

func storedPassword(t *testing.T, userID int) string {
	t.Helper()
	var stored model.User
	require.NoError(t, model.DB.Select("password").First(&stored, userID).Error)
	return stored.Password
}

func captureServerLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buffer bytes.Buffer
	common.LogWriterMu.Lock()
	previousOut := gin.DefaultWriter
	previousErr := gin.DefaultErrorWriter
	gin.DefaultWriter = io.MultiWriter(previousOut, &buffer)
	gin.DefaultErrorWriter = io.MultiWriter(previousErr, &buffer)
	common.LogWriterMu.Unlock()
	t.Cleanup(func() {
		common.LogWriterMu.Lock()
		gin.DefaultWriter = previousOut
		gin.DefaultErrorWriter = previousErr
		common.LogWriterMu.Unlock()
	})
	return &buffer
}

func TestResetPasswordChangesPasswordOnlyAfterConsume(t *testing.T) {
	_, user, oldHash := setupPasswordResetFixture(t)
	const token = "concurrent-reset-token-0123456789"
	require.NoError(t, common.RegisterVerificationCodeWithKey(user.Email, token, common.PasswordResetPurpose))

	wrong := readPasswordReset(t, postPasswordReset(user.Email, "wrong-reset-token-0123456789abcd"))
	assert.False(t, wrong.Success)
	assert.Equal(t, "Password reset link is invalid or has expired", wrong.Message)
	assert.NotContains(t, wrong.Message, token)
	assert.Equal(t, oldHash, storedPassword(t, user.Id))

	const attempts = 8
	var wg sync.WaitGroup
	results := make([]passwordResetBody, attempts)
	errors := make([]error, attempts)
	for i := range attempts {
		wg.Go(func() {
			response := postPasswordReset(user.Email, token)
			errors[i] = common.Unmarshal(response.Body.Bytes(), &results[i])
		})
	}
	wg.Wait()

	var successes int
	var winner string
	for i := range results {
		require.NoError(t, errors[i])
		assert.NotContains(t, results[i].Message, token)
		assert.NotContains(t, results[i].Data, token)
		if results[i].Success {
			successes++
			winner = results[i].Data
			continue
		}
		assert.Equal(t, "Password reset link is invalid or has expired", results[i].Message)
	}
	require.Equal(t, 1, successes)
	require.NotEmpty(t, winner)
	updated := storedPassword(t, user.Id)
	assert.NotEqual(t, oldHash, updated)
	assert.True(t, common.ValidatePasswordAndHash(winner, updated))

	again := readPasswordReset(t, postPasswordReset(user.Email, token))
	assert.False(t, again.Success)
	assert.Equal(t, "Password reset link is invalid or has expired", again.Message)
	assert.Equal(t, updated, storedPassword(t, user.Id))
}

func TestResetPasswordExpiredTokenDoesNotChangePassword(t *testing.T) {
	server, user, oldHash := setupPasswordResetFixture(t)
	const token = "expired-reset-token-0123456789ab"
	require.NoError(t, common.RegisterVerificationCodeWithKey(user.Email, token, common.PasswordResetPurpose))
	server.FastForward(time.Duration(common.VerificationValidMinutes)*time.Minute + time.Second)

	body := readPasswordReset(t, postPasswordReset(user.Email, token))
	assert.False(t, body.Success)
	assert.Equal(t, "Password reset link is invalid or has expired", body.Message)
	assert.NotContains(t, body.Message, token)
	assert.Equal(t, oldHash, storedPassword(t, user.Id))
}

func TestResetPasswordRedisOutageIsFixedAndDoesNotUseMemory(t *testing.T) {
	_, user, oldHash := setupPasswordResetFixture(t)
	client := common.RDB
	const token = "outage-reset-token-0123456789abcd"
	require.NoError(t, common.RegisterVerificationCodeWithKey(user.Email, token, common.PasswordResetPurpose))

	common.RedisEnabled = true
	common.RDB = nil
	logs := captureServerLogs(t)
	body := readPasswordReset(t, postPasswordReset(user.Email, token))
	assert.False(t, body.Success)
	assert.Equal(t, "Please try again later.", body.Message)
	assert.NotContains(t, body.Message, token)
	assert.NotContains(t, logs.String(), token)
	assert.Equal(t, oldHash, storedPassword(t, user.Id))

	common.RDB = client
	restored := readPasswordReset(t, postPasswordReset(user.Email, token))
	assert.True(t, restored.Success, restored.Message)
	assert.True(t, common.ValidatePasswordAndHash(restored.Data, storedPassword(t, user.Id)))
	assert.NotContains(t, logs.String(), token)
	assert.NotContains(t, logs.String(), restored.Data)
}

func TestResetPasswordDatabaseErrorIsFixedSentence(t *testing.T) {
	_, user, oldHash := setupPasswordResetFixture(t)
	const token = "database-error-token-0123456789ab"
	require.NoError(t, common.RegisterVerificationCodeWithKey(user.Email, token, common.PasswordResetPurpose))
	closed, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	closedSQL, err := closed.DB()
	require.NoError(t, err)
	require.NoError(t, closedSQL.Close())

	logs := captureServerLogs(t)
	live := model.DB
	model.DB = closed
	response := postPasswordReset(user.Email, token)
	model.DB = live

	body := readPasswordReset(t, response)
	assert.False(t, body.Success)
	assert.Equal(t, "Database error, please contact the administrator", body.Message)
	assert.Empty(t, body.Data)
	assert.NotContains(t, response.Body.String(), token)
	assert.NotContains(t, response.Body.String(), "database is closed")
	assert.NotContains(t, logs.String(), token)
	assert.Contains(t, logs.String(), "database is closed")
	assert.Equal(t, oldHash, storedPassword(t, user.Id))
	assert.True(t, common.VerifyCodeWithKey(user.Email, token, common.PasswordResetPurpose))
}

func TestSendPasswordResetEmailDoesNotRevealAccount(t *testing.T) {
	require.NoError(t, i18n.Init())
	_, user, _ := setupPasswordResetFixture(t)
	unknown := readPasswordReset(t, sendPasswordResetEmail("missing@example.com"))
	known := readPasswordReset(t, sendPasswordResetEmail(user.Email))
	assert.True(t, unknown.Success)
	assert.True(t, known.Success)
	assert.Equal(t, unknown.Message, known.Message)
	assert.Empty(t, unknown.Data)
	assert.Empty(t, known.Data)
}

func TestSendPasswordResetEmailFailsClosedWhenRedisUnavailable(t *testing.T) {
	_, user, _ := setupPasswordResetFixture(t)
	previousRedis, previousRDB := common.RedisEnabled, common.RDB
	t.Cleanup(func() {
		common.RedisEnabled, common.RDB = previousRedis, previousRDB
	})
	common.RedisEnabled = true
	common.RDB = nil
	logs := captureServerLogs(t)
	unknown := readPasswordReset(t, sendPasswordResetEmail("missing@example.com"))
	known := readPasswordReset(t, sendPasswordResetEmail(user.Email))

	assert.False(t, unknown.Success)
	assert.False(t, known.Success)
	assert.Equal(t, "Please try again later.", unknown.Message)
	assert.Equal(t, unknown.Message, known.Message)
	assert.NotContains(t, unknown.Message, user.Email)
	assert.NotContains(t, known.Message, "redis")
	assert.Contains(t, logs.String(), "verification store unavailable")
	assert.NotContains(t, logs.String(), user.Email)
	assert.NotContains(t, logs.String(), "missing@example.com")
}

func TestSendEmailVerificationDoesNotRevealTakenAddress(t *testing.T) {
	require.NoError(t, i18n.Init())
	_, user, _ := setupPasswordResetFixture(t)
	taken := readPasswordReset(t, sendEmailVerification(user.Email))
	require.NoError(t, WaitForAccountEmails(t.Context()))
	assert.True(t, taken.Success)
	assert.Empty(t, taken.Message)
	assert.NotContains(t, taken.Message, "already in use")

	previousRedis, previousRDB := common.RedisEnabled, common.RDB
	t.Cleanup(func() {
		common.RedisEnabled, common.RDB = previousRedis, previousRDB
	})
	common.RedisEnabled = true
	common.RDB = nil
	unknown := readPasswordReset(t, sendEmailVerification("new-user@example.com"))
	known := readPasswordReset(t, sendEmailVerification(user.Email))
	assert.False(t, unknown.Success)
	assert.False(t, known.Success)
	assert.Equal(t, "Please try again later.", unknown.Message)
	assert.Equal(t, unknown.Message, known.Message)
	assert.NotContains(t, unknown.Message, "already in use")
	assert.NotContains(t, known.Message, user.Email)
}

func TestSendEmailVerificationStoreWriteFailureDoesNotRevealAddress(t *testing.T) {
	require.NoError(t, i18n.Init())
	server, user, _ := setupPasswordResetFixture(t)
	server.SetError("ERR unavailable")
	logs := captureServerLogs(t)

	unknown := readPasswordReset(t, sendEmailVerification("new-user@example.com"))
	known := readPasswordReset(t, sendEmailVerification(user.Email))
	require.NoError(t, WaitForAccountEmails(t.Context()))
	assert.True(t, unknown.Success)
	assert.True(t, known.Success)
	assert.Empty(t, unknown.Message)
	assert.Equal(t, unknown.Message, known.Message)
	assert.NotContains(t, unknown.Message, "already in use")
	assert.Contains(t, logs.String(), "verification code store failed")
	assert.NotContains(t, logs.String(), "new-user@example.com")
	assert.NotContains(t, logs.String(), user.Email)
}

func TestSendEmailVerificationHidesSMTPError(t *testing.T) {
	require.NoError(t, i18n.Init())
	_, user, _ := setupPasswordResetFixture(t)
	logs := captureServerLogs(t)
	fresh := readPasswordReset(t, sendEmailVerification("fresh@example.com"))
	taken := readPasswordReset(t, sendEmailVerification(user.Email))
	require.NoError(t, WaitForAccountEmails(t.Context()))
	assert.True(t, fresh.Success)
	assert.True(t, taken.Success)
	assert.Equal(t, fresh.Message, taken.Message)
	assert.Empty(t, fresh.Message)
	assert.NotContains(t, fresh.Message, "SMTP")
	assert.NotContains(t, fresh.Message, "fresh@example.com")
	assert.NotContains(t, taken.Message, "already in use")
	assert.Contains(t, logs.String(), "Registration email delivery failed")
	assert.NotContains(t, logs.String(), "fresh@example.com")
	assert.NotContains(t, logs.String(), user.Email)
}

func sendEmailVerification(email string) *httptest.ResponseRecorder {
	response := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(response)
	request := httptest.NewRequest(http.MethodGet, "/api/verification", nil)
	query := request.URL.Query()
	query.Set("email", email)
	request.URL.RawQuery = query.Encode()
	ctx.Request = request
	SendEmailVerification(ctx)
	return response
}

func TestVerificationCodeRoundTripsWithoutRedis(t *testing.T) {
	previousRedis, previousRDB := common.RedisEnabled, common.RDB
	t.Cleanup(func() {
		common.RedisEnabled, common.RDB = previousRedis, previousRDB
		common.DeleteKey("local-user@example.com", common.EmailVerificationPurpose)
	})
	common.RedisEnabled = false
	common.RDB = nil

	require.NoError(t, common.RegisterVerificationCodeWithKey("local-user@example.com", "abc123", common.EmailVerificationPurpose))
	require.Error(t, common.ConsumeVerificationCode("local-user@example.com", "wrong", common.EmailVerificationPurpose))
	require.NoError(t, common.ConsumeVerificationCode("local-user@example.com", "abc123", common.EmailVerificationPurpose))
	require.Error(t, common.ConsumeVerificationCode("local-user@example.com", "abc123", common.EmailVerificationPurpose))

	// Local store: 5 wrong guesses lock out and delete the code.
	require.NoError(t, common.RegisterVerificationCodeWithKey("local-user@example.com", "lock12", common.EmailVerificationPurpose))
	for range 5 {
		require.ErrorIs(t, common.ConsumeVerificationCode("local-user@example.com", "bad000", common.EmailVerificationPurpose), common.ErrVerificationMismatch)
	}
	require.ErrorIs(t, common.ConsumeVerificationCode("local-user@example.com", "lock12", common.EmailVerificationPurpose), common.ErrVerificationMismatch)

	// Redis store: attempt cap deletes OTP, re-issue resets counter, and
	// RestoreVerificationCodeWithKey uses SET NX without overwriting a newer code or extending TTL.
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	common.RedisEnabled = true
	common.RDB = rdb

	require.NoError(t, common.RegisterVerificationCodeWithKey("redis-user@example.com", "654321", common.EmailVerificationPurpose))
	for range 5 {
		require.ErrorIs(t, common.ConsumeVerificationCode("redis-user@example.com", "000000", common.EmailVerificationPurpose), common.ErrVerificationMismatch)
	}
	require.ErrorIs(t, common.ConsumeVerificationCode("redis-user@example.com", "654321", common.EmailVerificationPurpose), common.ErrVerificationMismatch)

	// Re-issuing clears the failed-attempt counter and allows restore with remaining TTL only.
	require.NoError(t, common.RegisterVerificationCodeWithKey("redis-user@example.com", "old111", common.EmailVerificationPurpose))
	mr.FastForward(3 * time.Minute)
	remTTL, err := common.ConsumeVerificationCodeWithTTL("redis-user@example.com", "old111", common.EmailVerificationPurpose)
	require.NoError(t, err)
	assert.LessOrEqual(t, remTTL, 7*time.Minute+time.Second)

	// Restoring does not overwrite a newer code issued concurrently.
	require.NoError(t, common.RegisterVerificationCodeWithKey("redis-user@example.com", "new222", common.EmailVerificationPurpose))
	require.NoError(t, common.RestoreVerificationCodeWithKey("redis-user@example.com", "old111", common.EmailVerificationPurpose, remTTL))
	require.NoError(t, common.ConsumeVerificationCode("redis-user@example.com", "new222", common.EmailVerificationPurpose))

	// When no newer code exists, restore keeps the shorter remaining TTL (does not reset to full 10m).
	require.NoError(t, common.RestoreVerificationCodeWithKey("redis-user@example.com", "old111", common.EmailVerificationPurpose, remTTL))
	storedTTL := mr.TTL("verification:v:redis-user@example.com")
	assert.Greater(t, storedTTL, time.Duration(0))
	assert.LessOrEqual(t, storedTTL, 7*time.Minute+time.Second)

	// Zero/negative remaining TTL never resurrects an expired code.
	require.NoError(t, common.ConsumeVerificationCode("redis-user@example.com", "old111", common.EmailVerificationPurpose))
	require.NoError(t, common.RestoreVerificationCodeWithKey("redis-user@example.com", "old111", common.EmailVerificationPurpose, 0))
	require.ErrorIs(t, common.ConsumeVerificationCode("redis-user@example.com", "old111", common.EmailVerificationPurpose), common.ErrVerificationMismatch)
}

func TestSendEmailVerificationFailsClosedWhenRedisUnavailable(t *testing.T) {
	setupPasswordResetFixture(t)
	previousRedis, previousRDB := common.RedisEnabled, common.RDB
	t.Cleanup(func() {
		common.RedisEnabled, common.RDB = previousRedis, previousRDB
	})
	common.RedisEnabled = true
	common.RDB = nil
	logs := captureServerLogs(t)
	response := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(response)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/api/verification?email=new-user@example.com", nil)
	SendEmailVerification(ctx)

	body := readPasswordReset(t, response)
	assert.False(t, body.Success)
	assert.Equal(t, "Please try again later.", body.Message)
	assert.NotContains(t, response.Body.String(), "SMTP")
	assert.NotContains(t, response.Body.String(), "redis")
	assert.Contains(t, logs.String(), "verification store unavailable")
	assert.NotContains(t, logs.String(), "new-user@example.com")
	assert.False(t, common.VerifyCodeWithKey("new-user@example.com", "000000", common.EmailVerificationPurpose))
}

func sendPasswordResetEmail(email string) *httptest.ResponseRecorder {
	response := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(response)
	request := httptest.NewRequest(http.MethodGet, "/api/reset_password", nil)
	query := request.URL.Query()
	query.Set("email", email)
	request.URL.RawQuery = query.Encode()
	ctx.Request = request
	SendPasswordResetEmail(ctx)
	return response
}

func TestSendPasswordResetEmailEscapesPlusInResetLink(t *testing.T) {
	require.NoError(t, i18n.Init())
	_, user, _ := setupPasswordResetFixture(t)
	mailbox := newSecurityMailbox(t)
	previousAddress := system_setting.ServerAddress
	system_setting.ServerAddress = "https://gateway.example.com"
	t.Cleanup(func() { system_setting.ServerAddress = previousAddress })

	const plusEmail = "alice+prod@example.com"
	require.NoError(t, model.DB.Model(user).Update("email", plusEmail).Error)

	response := sendPasswordResetEmail(plusEmail)
	require.NoError(t, WaitForAccountEmails(t.Context()))
	body := readPasswordReset(t, response)
	assert.True(t, body.Success)

	mailbox.mutex.Lock()
	messages := append([]string(nil), mailbox.mail[plusEmail]...)
	mailbox.mutex.Unlock()
	require.Len(t, messages, 1)
	assert.Contains(t, messages[0], "email=alice%2Bprod%40example.com&token=")
	assert.NotContains(t, messages[0], "email=alice+prod@example.com&token=")
}

func TestResetPasswordInvalidJSONReturnsFixedMessage(t *testing.T) {
	response := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(response)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/api/user/reset", strings.NewReader(`{invalid`))
	ctx.Request.Header.Set("Content-Type", "application/json")
	ResetPassword(ctx)

	body := readPasswordReset(t, response)
	assert.False(t, body.Success)
	assert.Equal(t, "Invalid parameters", body.Message)
	assert.NotContains(t, response.Body.String(), "invalid character")
}

func TestUpdateCustomOAuthProviderClearsOptionalFieldsAndPreservesOmitted(t *testing.T) {
	require.NoError(t, i18n.Init())
	previousDB := model.DB
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.CustomOAuthProvider{}, &model.UserOAuthBinding{}, &model.SystemTask{}))
	model.DB = db
	t.Cleanup(func() {
		oauth.UnregisterCustomProvider("corp-sso")
		model.DB = previousDB
		if sqlDB, closeErr := db.DB(); closeErr == nil {
			_ = sqlDB.Close()
		}
	})

	provider := &model.CustomOAuthProvider{
		Name:                  "Corp SSO",
		Slug:                  "corp-sso",
		Enabled:               true,
		ClientId:              "client-id",
		ClientSecret:          "client-secret",
		AuthorizationEndpoint: "https://idp.example.com/authorize",
		TokenEndpoint:         "https://idp.example.com/token",
		UserInfoEndpoint:      "https://idp.example.com/userinfo",
		Scopes:                "openid email",
		UserIdField:           "sub",
		UsernameField:         "login",
		DisplayNameField:      "full_name",
		EmailField:            "mail",
	}
	require.NoError(t, model.CreateCustomOAuthProvider(provider))

	putUpdate := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(rec)
		ctx.Params = gin.Params{{Key: "id", Value: strconv.Itoa(provider.Id)}}
		ctx.Request = httptest.NewRequest(http.MethodPut, "/api/custom-oauth-provider/"+strconv.Itoa(provider.Id), strings.NewReader(body))
		ctx.Request.Header.Set("Content-Type", "application/json")
		UpdateCustomOAuthProvider(ctx)
		return rec
	}

	// Omitted fields must preserve stored values.
	rec := putUpdate(`{"name":"Corp SSO Renamed"}`)
	require.Equal(t, http.StatusOK, rec.Code)
	stored, err := model.GetCustomOAuthProviderById(provider.Id)
	require.NoError(t, err)
	assert.Equal(t, "Corp SSO Renamed", stored.Name)
	assert.Equal(t, "openid email", stored.Scopes)
	assert.Equal(t, "login", stored.UsernameField)
	assert.Equal(t, "full_name", stored.DisplayNameField)
	assert.Equal(t, "mail", stored.EmailField)

	// Explicit empty strings must clear optional fields and persist as "".
	rec = putUpdate(`{"scopes":"","username_field":"","display_name_field":"","email_field":""}`)
	require.Equal(t, http.StatusOK, rec.Code)
	stored, err = model.GetCustomOAuthProviderById(provider.Id)
	require.NoError(t, err)
	assert.Empty(t, stored.Scopes)
	assert.Empty(t, stored.UsernameField)
	assert.Empty(t, stored.DisplayNameField)
	assert.Empty(t, stored.EmailField)
	assert.Equal(t, "sub", stored.UserIdField)
}
