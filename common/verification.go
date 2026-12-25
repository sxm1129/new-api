package common

import (
	"context"
	"crypto/subtle"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/go-redis/redis/v8"
	"github.com/google/uuid"
)

const (
	EmailVerificationPurpose = "v"
	PasswordResetPurpose     = "r"
	verificationCodeMaxLen   = 128
)

// VerificationValidMinutes is the lifetime of a registration code or reset token.
var VerificationValidMinutes = 10

// ErrVerificationMismatch means the code is wrong, expired, or already used.
var ErrVerificationMismatch = errors.New("verification code is invalid or expired")

// ErrVerificationStoreUnavailable means a configured Redis store cannot be used.
// Callers must return a fixed client message. A Redis error must not fall back
// to process memory. An install with Redis disabled uses a process-local store.
var ErrVerificationStoreUnavailable = errors.New("verification store unavailable")

type localVerification struct {
	code    string
	expires time.Time
}

var (
	localVerificationMu sync.Mutex
	localVerifications  = map[string]localVerification{}
)

// Compare every byte, then delete only on a match. Redis runs the script atomically,
// so concurrent checks of the same code cannot both succeed. A mismatch leaves the key in place.
var consumeVerificationScript = redis.NewScript(`
local stored = redis.call('GET', KEYS[1])
if not stored or stored == '' then
  return 0
end
local given = ARGV[1]
if given == nil or #stored ~= #given then
  return 0
end
local mismatch = 0
for i = 1, #stored do
  local a = string.byte(stored, i)
  local b = string.byte(given, i)
  local bitv = 1
  local diff = 0
  for _ = 1, 8 do
    local ra = a % 2
    local rb = b % 2
    if ra ~= rb then
      diff = diff + bitv
    end
    a = (a - ra) / 2
    b = (b - rb) / 2
    bitv = bitv * 2
  end
  if diff ~= 0 then
    mismatch = 1
  end
end
if mismatch ~= 0 then
  return 0
end
return redis.call('DEL', KEYS[1])
`)

func GenerateVerificationCode(length int) string {
	code := strings.ReplaceAll(uuid.New().String(), "-", "")
	if length == 0 {
		return code
	}
	return code[:length]
}

func RegisterVerificationCodeWithKey(key string, code string, purpose string) error {
	if key == "" || code == "" || purpose == "" || len(code) > verificationCodeMaxLen {
		return ErrVerificationMismatch
	}
	redisKey := verificationRedisKey(purpose, key)
	minutes := VerificationValidMinutes
	if minutes <= 0 {
		logVerificationStoreFailure(nil, code, redisKey)
		return ErrVerificationStoreUnavailable
	}
	ttl := time.Duration(minutes) * time.Minute
	if !RedisEnabled {
		rememberLocalVerification(redisKey, code, ttl)
		return nil
	}
	if !verificationStoreReady() {
		logVerificationStoreFailure(nil, code, redisKey)
		return ErrVerificationStoreUnavailable
	}
	ctx, cancel := verificationContext()
	defer cancel()
	if err := RDB.Set(ctx, redisKey, code, ttl).Err(); err != nil {
		logVerificationStoreFailure(err, code, redisKey)
		return ErrVerificationStoreUnavailable
	}
	return nil
}

func VerifyCodeWithKey(key string, code string, purpose string) bool {
	return ConsumeVerificationCode(key, code, purpose) == nil
}

// ConsumeVerificationCode checks and deletes a code in one Redis operation.
// A nil error means this caller consumed the code. Password changes must happen only after that.
func ConsumeVerificationCode(key string, code string, purpose string) error {
	if key == "" || code == "" || purpose == "" || len(code) > verificationCodeMaxLen {
		return ErrVerificationMismatch
	}
	redisKey := verificationRedisKey(purpose, key)
	if !RedisEnabled {
		if consumeLocalVerification(redisKey, code) {
			return nil
		}
		return ErrVerificationMismatch
	}
	if !verificationStoreReady() {
		logVerificationStoreFailure(nil, code, redisKey)
		return ErrVerificationStoreUnavailable
	}
	ctx, cancel := verificationContext()
	defer cancel()
	deleted, err := consumeVerificationScript.Run(ctx, RDB, []string{redisKey}, code).Int()
	if err != nil {
		logVerificationStoreFailure(err, code, redisKey)
		return ErrVerificationStoreUnavailable
	}
	if deleted != 1 {
		return ErrVerificationMismatch
	}
	return nil
}

// ConsumeCodeWithKey atomically verifies and removes a single-use code so
// concurrent requests cannot replay the same token.
func ConsumeCodeWithKey(key string, code string, purpose string) bool {
	return ConsumeVerificationCode(key, code, purpose) == nil
}

func DeleteKey(key string, purpose string) {
	if key == "" || purpose == "" {
		return
	}
	redisKey := verificationRedisKey(purpose, key)
	if !RedisEnabled {
		localVerificationMu.Lock()
		delete(localVerifications, redisKey)
		localVerificationMu.Unlock()
		return
	}
	if !verificationStoreReady() {
		return
	}
	ctx, cancel := verificationContext()
	defer cancel()
	if err := RDB.Del(ctx, redisKey).Err(); err != nil {
		logVerificationStoreFailure(err, "", redisKey)
	}
}

func verificationRedisKey(purpose, key string) string {
	return "verification:" + purpose + ":" + key
}

func verificationStoreReady() bool {
	return RedisEnabled && RDB != nil
}

// VerificationStoreAvailable reports whether registration and password-reset
// codes can be stored. Redis disabled uses the process-local store. A configured
// Redis client that is missing does not fall back to that store.
func VerificationStoreAvailable() bool {
	if !RedisEnabled {
		return true
	}
	return verificationStoreReady()
}

func rememberLocalVerification(key, code string, ttl time.Duration) {
	localVerificationMu.Lock()
	defer localVerificationMu.Unlock()
	now := time.Now()
	if len(localVerifications) > 10000 {
		for storedKey, entry := range localVerifications {
			if !now.Before(entry.expires) {
				delete(localVerifications, storedKey)
			}
		}
	}
	localVerifications[key] = localVerification{code: code, expires: now.Add(ttl)}
}

func consumeLocalVerification(key, code string) bool {
	localVerificationMu.Lock()
	defer localVerificationMu.Unlock()
	entry, ok := localVerifications[key]
	if !ok || !time.Now().Before(entry.expires) {
		delete(localVerifications, key)
		return false
	}
	if subtle.ConstantTimeCompare([]byte(entry.code), []byte(code)) != 1 {
		return false
	}
	delete(localVerifications, key)
	return true
}

func verificationContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 5*time.Second)
}

func logVerificationStoreFailure(err error, secret, redisKey string) {
	if err == nil {
		SysLog(LogText("verification store unavailable"))
		return
	}
	detail := err.Error()
	if secret != "" {
		detail = strings.ReplaceAll(detail, secret, "[redacted]")
	}
	if redisKey != "" {
		detail = strings.ReplaceAll(detail, redisKey, "[redacted]")
	}
	SysLog(LogText("verification store unavailable: %s", detail))
}
