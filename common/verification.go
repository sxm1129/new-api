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
	maxVerificationAttempts  = 5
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
	code     string
	expires  time.Time
	attempts int
}

var (
	localVerificationMu sync.Mutex
	localVerifications  = map[string]localVerification{}
)

// Compare every byte, then delete only on a match and return remaining TTL in ms.
// Returns -1 when the key is missing or empty, 0 on mismatch (key kept until
// attempt limit deletes it), or remaining TTL (>0) on match. Single-key for
// Redis Cluster compatibility.
var consumeVerificationScript = redis.NewScript(`
local stored = redis.call('GET', KEYS[1])
if not stored or stored == '' then
  return -1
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
local pttl = redis.call('PTTL', KEYS[1])
redis.call('DEL', KEYS[1])
if pttl < 0 then
  return 0
end
return pttl
`)

var incrementVerificationAttemptScript = redis.NewScript(`
local n = redis.call('INCR', KEYS[1])
if n == 1 then
  redis.call('PEXPIRE', KEYS[1], ARGV[1])
end
return n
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
	attemptsKey := verificationAttemptsRedisKey(purpose, key)
	if err := RDB.Del(ctx, attemptsKey).Err(); err != nil {
		logVerificationStoreFailure(err, "", attemptsKey)
		return ErrVerificationStoreUnavailable
	}
	return nil
}

// RestoreVerificationCodeWithKey restores a consumed code only when no newer
// code exists (SET NX) and only for its remaining TTL, never resetting expiry.
func RestoreVerificationCodeWithKey(key string, code string, purpose string, remainingTTL time.Duration) error {
	if key == "" || code == "" || purpose == "" || len(code) > verificationCodeMaxLen {
		return ErrVerificationMismatch
	}
	if remainingTTL <= 0 {
		return nil
	}
	if VerificationValidMinutes > 0 {
		maxTTL := time.Duration(VerificationValidMinutes) * time.Minute
		remainingTTL = min(remainingTTL, maxTTL)
	}
	redisKey := verificationRedisKey(purpose, key)
	if !RedisEnabled {
		localVerificationMu.Lock()
		defer localVerificationMu.Unlock()
		now := time.Now()
		if existing, ok := localVerifications[redisKey]; ok && now.Before(existing.expires) {
			return nil
		}
		localVerifications[redisKey] = localVerification{code: code, expires: now.Add(remainingTTL)}
		return nil
	}
	if !verificationStoreReady() {
		logVerificationStoreFailure(nil, code, redisKey)
		return ErrVerificationStoreUnavailable
	}
	ctx, cancel := verificationContext()
	defer cancel()
	if err := RDB.SetNX(ctx, redisKey, code, remainingTTL).Err(); err != nil {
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
	_, err := ConsumeVerificationCodeWithTTL(key, code, purpose)
	return err
}

// ConsumeVerificationCodeWithTTL verifies and deletes a single-use code,
// returning its remaining TTL so transient DB failures can restore it without
// extending expiry or overwriting a newer code.
func ConsumeVerificationCodeWithTTL(key string, code string, purpose string) (time.Duration, error) {
	if key == "" || code == "" || purpose == "" || len(code) > verificationCodeMaxLen {
		return 0, ErrVerificationMismatch
	}
	redisKey := verificationRedisKey(purpose, key)
	if !RedisEnabled {
		return consumeLocalVerificationWithTTL(redisKey, code)
	}
	if !verificationStoreReady() {
		logVerificationStoreFailure(nil, code, redisKey)
		return 0, ErrVerificationStoreUnavailable
	}
	ctx, cancel := verificationContext()
	defer cancel()
	attemptsKey := verificationAttemptsRedisKey(purpose, key)
	attemptTTL := max(VerificationValidMinutes, 1) * int(time.Minute/time.Millisecond)
	attempts, err := incrementVerificationAttemptScript.Run(ctx, RDB, []string{attemptsKey}, attemptTTL).Int64()
	if err != nil {
		logVerificationStoreFailure(err, "", attemptsKey)
		return 0, ErrVerificationStoreUnavailable
	}
	if attempts > maxVerificationAttempts {
		// Leave KEYS[1] intact so in-flight tickets 1..maxVerificationAttempts
		// (e.g. concurrent valid submissions) can still complete; ticket
		// maxVerificationAttempts deletes KEYS[1] on mismatch.
		return 0, ErrVerificationMismatch
	}
	pttlMs, err := consumeVerificationScript.Run(ctx, RDB, []string{redisKey}, code).Int64()
	if err != nil {
		logVerificationStoreFailure(err, code, redisKey)
		return 0, ErrVerificationStoreUnavailable
	}
	if pttlMs < 0 {
		return 0, ErrVerificationMismatch
	}
	if pttlMs == 0 {
		if attempts >= maxVerificationAttempts {
			if err := RDB.Del(ctx, redisKey).Err(); err != nil {
				logVerificationStoreFailure(err, "", redisKey)
			}
		}
		return 0, ErrVerificationMismatch
	}
	if err := RDB.Del(ctx, attemptsKey).Err(); err != nil {
		logVerificationStoreFailure(err, "", attemptsKey)
	}
	return time.Duration(pttlMs) * time.Millisecond, nil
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
	attemptsKey := verificationAttemptsRedisKey(purpose, key)
	if err := RDB.Del(ctx, attemptsKey).Err(); err != nil {
		logVerificationStoreFailure(err, "", attemptsKey)
	}
}

func verificationRedisKey(purpose, key string) string {
	return "verification:" + purpose + ":" + key
}

func verificationAttemptsRedisKey(purpose, key string) string {
	return "verification:attempts:" + purpose + ":" + key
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

func consumeLocalVerificationWithTTL(key, code string) (time.Duration, error) {
	localVerificationMu.Lock()
	defer localVerificationMu.Unlock()
	entry, ok := localVerifications[key]
	if !ok {
		return 0, ErrVerificationMismatch
	}
	remaining := time.Until(entry.expires)
	if remaining <= 0 {
		delete(localVerifications, key)
		return 0, ErrVerificationMismatch
	}
	if subtle.ConstantTimeCompare([]byte(entry.code), []byte(code)) != 1 {
		entry.attempts++
		if entry.attempts >= maxVerificationAttempts {
			delete(localVerifications, key)
		} else {
			localVerifications[key] = entry
		}
		return 0, ErrVerificationMismatch
	}
	delete(localVerifications, key)
	return remaining, nil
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
