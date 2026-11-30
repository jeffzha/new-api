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

type verificationValue struct {
	code string
	time time.Time
}

const (
	EmailVerificationPurpose = "v"
	PasswordResetPurpose     = "r"
)

var verificationMutex sync.Mutex
var verificationMap map[string]verificationValue
var verificationMapMaxSize = 10
var VerificationValidMinutes = 10
var ErrVerificationStoreUnavailable = errors.New("verification service is temporarily unavailable")

var consumeVerificationScript = redis.NewScript(`
if redis.call('GET', KEYS[1]) == ARGV[1] then
    return redis.call('DEL', KEYS[1])
end
return 0
`)

func verificationRedisKey(key, purpose string) string {
	return "verification:v1:" + GenerateHMACWithKey([]byte(SessionSecret), "verification-key\x00"+purpose+"\x00"+key)
}

func verificationCodeDigest(key, code, purpose string) string {
	return GenerateHMACWithKey([]byte(SessionSecret), "verification-code\x00"+purpose+"\x00"+key+"\x00"+code)
}

func GenerateVerificationCode(length int) string {
	code := uuid.New().String()
	code = strings.Replace(code, "-", "", -1)
	if length == 0 {
		return code
	}
	return code[:length]
}

func RegisterVerificationCodeWithKey(key string, code string, purpose string) error {
	if RedisEnabled {
		if RDB == nil {
			return ErrVerificationStoreUnavailable
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := RDB.Set(ctx, verificationRedisKey(key, purpose), verificationCodeDigest(key, code, purpose), time.Duration(VerificationValidMinutes)*time.Minute).Err(); err != nil {
			SysError("verification store write failed")
			return ErrVerificationStoreUnavailable
		}
		return nil
	}
	verificationMutex.Lock()
	defer verificationMutex.Unlock()
	verificationMap[purpose+key] = verificationValue{
		code: code,
		time: time.Now(),
	}
	if len(verificationMap) > verificationMapMaxSize {
		removeExpiredPairs()
	}
	return nil
}

func VerifyCodeWithKey(key string, code string, purpose string) bool {
	if RedisEnabled {
		if RDB == nil {
			return false
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		value, err := RDB.Get(ctx, verificationRedisKey(key, purpose)).Result()
		if err != nil {
			if !errors.Is(err, redis.Nil) {
				SysError("verification store read failed")
			}
			return false
		}
		return subtle.ConstantTimeCompare([]byte(value), []byte(verificationCodeDigest(key, code, purpose))) == 1
	}
	verificationMutex.Lock()
	defer verificationMutex.Unlock()
	value, okay := verificationMap[purpose+key]
	now := time.Now()
	if !okay || int(now.Sub(value.time).Seconds()) >= VerificationValidMinutes*60 {
		return false
	}
	return code == value.code
}

// ConsumeCodeWithKey validates and removes a verification code atomically.
// Authentication flows should use this at the final authorization boundary so
// a code cannot be replayed by concurrent requests.
func ConsumeCodeWithKey(key string, code string, purpose string) bool {
	if RedisEnabled {
		if RDB == nil {
			return false
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		result, err := consumeVerificationScript.Run(ctx, RDB, []string{verificationRedisKey(key, purpose)}, verificationCodeDigest(key, code, purpose)).Int64()
		if err != nil {
			SysError("verification store consume failed")
			return false
		}
		return result == 1
	}
	verificationMutex.Lock()
	defer verificationMutex.Unlock()

	mapKey := purpose + key
	value, okay := verificationMap[mapKey]
	if !okay || time.Since(value.time) >= time.Duration(VerificationValidMinutes)*time.Minute || code != value.code {
		return false
	}
	delete(verificationMap, mapKey)
	return true
}

func DeleteKey(key string, purpose string) {
	if RedisEnabled {
		if RDB == nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := RDB.Del(ctx, verificationRedisKey(key, purpose)).Err(); err != nil {
			SysError("verification store delete failed")
		}
		return
	}
	verificationMutex.Lock()
	defer verificationMutex.Unlock()
	delete(verificationMap, purpose+key)
}

// no lock inside, so the caller must lock the verificationMap before calling!
func removeExpiredPairs() {
	now := time.Now()
	for key := range verificationMap {
		if int(now.Sub(verificationMap[key].time).Seconds()) >= VerificationValidMinutes*60 {
			delete(verificationMap, key)
		}
	}
}

func init() {
	verificationMutex.Lock()
	defer verificationMutex.Unlock()
	verificationMap = make(map[string]verificationValue)
}
