package common

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConsumeCodeWithKeyIsSingleUseUnderConcurrency(t *testing.T) {
	previousRedis := RedisEnabled
	RedisEnabled = false
	t.Cleanup(func() { RedisEnabled = previousRedis })
	const key = "atomic-verification@example.com"
	const code = "826431"
	require.NoError(t, RegisterVerificationCodeWithKey(key, code, EmailVerificationPurpose))
	t.Cleanup(func() { DeleteKey(key, EmailVerificationPurpose) })

	var successes atomic.Int32
	var wait sync.WaitGroup
	for range 16 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			if ConsumeCodeWithKey(key, code, EmailVerificationPurpose) {
				successes.Add(1)
			}
		}()
	}
	wait.Wait()
	assert.EqualValues(t, 1, successes.Load())
}

func TestVerificationCodeSharedBetweenInstances(t *testing.T) {
	server := miniredis.RunT(t)
	issuer := redis.NewClient(&redis.Options{Addr: server.Addr()})
	verifier := redis.NewClient(&redis.Options{Addr: server.Addr()})
	previousRedis, previousClient := RedisEnabled, RDB
	RedisEnabled, RDB = true, issuer
	t.Cleanup(func() {
		RedisEnabled, RDB = previousRedis, previousClient
		_ = issuer.Close()
		_ = verifier.Close()
	})
	const key = "shared-verification@example.invalid"
	const code = "826431"
	require.NoError(t, RegisterVerificationCodeWithKey(key, code, EmailVerificationPurpose))

	// A second instance has no access to the issuer's process-local map.
	verificationMutex.Lock()
	delete(verificationMap, EmailVerificationPurpose+key)
	verificationMutex.Unlock()
	RDB = verifier
	require.True(t, VerifyCodeWithKey(key, code, EmailVerificationPurpose))
	assert.False(t, ConsumeCodeWithKey(key, "incorrect", EmailVerificationPurpose))
	server.FastForward(30 * time.Second)
	require.True(t, VerifyCodeWithKey(key, code, EmailVerificationPurpose))
	require.True(t, ConsumeCodeWithKey(key, code, EmailVerificationPurpose))
	RDB = issuer
	assert.False(t, VerifyCodeWithKey(key, code, EmailVerificationPurpose))
	assert.False(t, ConsumeCodeWithKey(key, code, EmailVerificationPurpose))
	assert.Empty(t, server.Keys())
}

func TestVerificationRedisExpiryResendAndPurposeIsolation(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	previousRedis, previousClient := RedisEnabled, RDB
	RedisEnabled, RDB = true, client
	t.Cleanup(func() {
		RedisEnabled, RDB = previousRedis, previousClient
		_ = client.Close()
	})
	const key = "expiry-verification@example.invalid"
	require.NoError(t, RegisterVerificationCodeWithKey(key, "old-code", EmailVerificationPurpose))
	require.NoError(t, RegisterVerificationCodeWithKey(key, "reset-code", PasswordResetPurpose))
	server.FastForward(9*time.Minute + 59*time.Second)
	require.True(t, VerifyCodeWithKey(key, "old-code", EmailVerificationPurpose))
	assert.False(t, VerifyCodeWithKey(key, "old-code", PasswordResetPurpose))
	require.NoError(t, RegisterVerificationCodeWithKey(key, "new-code", EmailVerificationPurpose))
	assert.False(t, VerifyCodeWithKey(key, "old-code", EmailVerificationPurpose))
	server.FastForward(time.Second)
	assert.False(t, VerifyCodeWithKey(key, "reset-code", PasswordResetPurpose))
	require.True(t, VerifyCodeWithKey(key, "new-code", EmailVerificationPurpose))
	server.FastForward(10*time.Minute - time.Second)
	assert.False(t, VerifyCodeWithKey(key, "new-code", EmailVerificationPurpose))
	assert.False(t, ConsumeCodeWithKey(key, "new-code", EmailVerificationPurpose))

	require.NoError(t, RegisterVerificationCodeWithKey(key, "delete-code", EmailVerificationPurpose))
	DeleteKey(key, EmailVerificationPurpose)
	assert.False(t, VerifyCodeWithKey(key, "delete-code", EmailVerificationPurpose))
	assert.Empty(t, server.Keys())
}

func TestVerificationRedisConcurrentConsumeIsSingleUse(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	previousRedis, previousClient := RedisEnabled, RDB
	RedisEnabled, RDB = true, client
	t.Cleanup(func() {
		RedisEnabled, RDB = previousRedis, previousClient
		_ = client.Close()
	})
	const key = "concurrent-verification@example.invalid"
	require.NoError(t, RegisterVerificationCodeWithKey(key, "single-use", EmailVerificationPurpose))
	var successes atomic.Int32
	var group sync.WaitGroup
	for range 16 {
		group.Go(func() {
			if ConsumeCodeWithKey(key, "single-use", EmailVerificationPurpose) {
				successes.Add(1)
			}
		})
	}
	group.Wait()
	assert.EqualValues(t, 1, successes.Load())
	assert.Empty(t, server.Keys())
}

func TestVerificationRedisFailureDoesNotUseLocalCode(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	previousRedis, previousClient := RedisEnabled, RDB
	RedisEnabled = false
	const key = "redis-failure@example.invalid"
	require.NoError(t, RegisterVerificationCodeWithKey(key, "stale-local", EmailVerificationPurpose))
	t.Cleanup(func() {
		RedisEnabled = false
		DeleteKey(key, EmailVerificationPurpose)
		RedisEnabled, RDB = previousRedis, previousClient
	})
	RedisEnabled, RDB = true, client
	require.NoError(t, client.Close())
	assert.ErrorIs(t, RegisterVerificationCodeWithKey(key, "new-code", EmailVerificationPurpose), ErrVerificationStoreUnavailable)
	assert.False(t, VerifyCodeWithKey(key, "stale-local", EmailVerificationPurpose))
	assert.False(t, ConsumeCodeWithKey(key, "stale-local", EmailVerificationPurpose))
	RDB = nil
	assert.ErrorIs(t, RegisterVerificationCodeWithKey(key, "new-code", EmailVerificationPurpose), ErrVerificationStoreUnavailable)
	assert.False(t, VerifyCodeWithKey(key, "stale-local", EmailVerificationPurpose))
	assert.False(t, ConsumeCodeWithKey(key, "stale-local", EmailVerificationPurpose))
}

func TestVerificationRedisDoesNotStorePlaintext(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	previousRedis, previousClient := RedisEnabled, RDB
	RedisEnabled, RDB = true, client
	t.Cleanup(func() {
		RedisEnabled, RDB = previousRedis, previousClient
		_ = client.Close()
	})
	const key = "private-mailbox@example.invalid"
	const code = "private-code"
	require.NoError(t, RegisterVerificationCodeWithKey(key, code, EmailVerificationPurpose))
	keys := server.Keys()
	require.Len(t, keys, 1)
	assert.NotContains(t, keys[0], key)
	stored, err := server.Get(keys[0])
	require.NoError(t, err)
	assert.NotContains(t, stored, code)
	assert.NotContains(t, stored, key)
	assert.True(t, VerifyCodeWithKey(key, code, EmailVerificationPurpose))
}

func TestVerificationRealRedisAcrossProcesses(t *testing.T) {
	const key = "real-redis@example.invalid"
	const code = "cross-process-code"
	if socket := os.Getenv("VERIFICATION_TEST_CHILD_SOCKET"); socket != "" {
		RedisEnabled = true
		SessionSecret = "verification-test-only-shared-secret"
		RDB = redis.NewClient(&redis.Options{Network: "unix", Addr: socket})
		defer RDB.Close()
		require.True(t, VerifyCodeWithKey(key, code, EmailVerificationPurpose))
		assert.False(t, ConsumeCodeWithKey(key, "wrong-code", EmailVerificationPurpose))
		require.True(t, ConsumeCodeWithKey(key, code, EmailVerificationPurpose))
		assert.False(t, ConsumeCodeWithKey(key, code, EmailVerificationPurpose))
		return
	}
	binary, err := exec.LookPath("redis-server")
	if err != nil {
		t.Skip("redis-server is required for the isolated real-Redis regression")
	}
	socket := filepath.Join(t.TempDir(), "verification.sock")
	server := exec.Command(binary, "--port", "0", "--unixsocket", socket, "--save", "", "--appendonly", "no")
	stdout, err := server.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, server.Start())
	t.Cleanup(func() {
		_ = server.Process.Kill()
		_ = server.Wait()
	})
	scanner := bufio.NewScanner(stdout)
	ready := false
	for scanner.Scan() {
		if strings.Contains(scanner.Text(), "Ready to accept connections") {
			ready = true
			break
		}
	}
	require.True(t, ready, "isolated Redis did not become ready")
	client := redis.NewClient(&redis.Options{Network: "unix", Addr: socket})
	previousRedis, previousClient, previousSecret := RedisEnabled, RDB, SessionSecret
	RedisEnabled, RDB, SessionSecret = true, client, "verification-test-only-shared-secret"
	t.Cleanup(func() {
		RedisEnabled, RDB, SessionSecret = previousRedis, previousClient, previousSecret
		_ = client.Close()
	})
	require.NoError(t, RegisterVerificationCodeWithKey(key, code, EmailVerificationPurpose))
	child := exec.Command(os.Args[0], "-test.run=^TestVerificationRealRedisAcrossProcesses$", "-test.v")
	child.Env = append(os.Environ(), "VERIFICATION_TEST_CHILD_SOCKET="+socket)
	output, err := child.CombinedOutput()
	require.NoError(t, err, "separate process verification failed: %s", output)
	assert.False(t, VerifyCodeWithKey(key, code, EmailVerificationPurpose))
	assert.False(t, ConsumeCodeWithKey(key, code, EmailVerificationPurpose))
}
