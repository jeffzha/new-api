package main

import (
	"context"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestTierRecoveryWaitIsBoundedAndDoesNotFollowAnotherAttempt(t *testing.T) {
	var a tierApproval
	require.NoError(t, a.awaitOriginal(context.Background())) // previous protocol
	now := time.Now().Unix()
	a.Scope.ApprovedAt = now
	a.Scope.RetryAt = now + 4
	require.ErrorContains(t, a.awaitOriginal(context.Background()), "outside reviewed")
	a.Scope.RetryAt = now - 1
	require.ErrorContains(t, a.awaitOriginal(context.Background()), "outside reviewed")
	a.Scope.RetryAt = now + 3
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, a.awaitOriginal(ctx), context.Canceled)
	a.Scope.RetryAt = time.Now().Unix()
	require.Error(t, a.awaitOriginal(context.Background())) // no verified processes
}

func TestTierRecoveryRechecksExecutableIdentity(t *testing.T) {
	stat, err := os.ReadFile("/proc/self/stat")
	if err != nil {
		t.Skip("requires procfs")
	}
	fields := strings.Fields(string(stat[strings.LastIndex(string(stat), ") ")+2:]))
	exe, err := os.Stat("/proc/self/exe")
	require.NoError(t, err)
	p := refundProducer{PID: os.Getpid(), Start: fields[19], verified: exe}
	require.True(t, p.current(), strconv.Itoa(os.Getpid()))
	p.verified, err = os.Stat("/proc/self/stat")
	require.NoError(t, err)
	require.False(t, p.current())
}

func TestTierRecoveryRequiresExactThreeSlotBuild(t *testing.T) {
	var pins []string
	a := tierApproval{RefundFix: refundFix}
	for i, role := range []string{"blue", "green", "standby"} {
		digest := strings.Repeat(string(rune('a'+i)), 64)
		a.Producers = append(a.Producers, refundProducer{Role: role, Revision: refundFix, SHA256: digest})
		pins = append(pins, refundFix+":"+digest)
	}
	approved := strings.Join(pins, ",")
	require.False(t, a.matchesFleet(""))
	require.True(t, a.matchesFleet(approved))
	for i := range a.Producers {
		before := a.Producers[i]
		a.Producers[i].SHA256 = strings.Repeat("9", 64)
		require.False(t, a.matchesFleet(approved))
		a.Producers[i] = before
		a.Producers[i].Revision = strings.Repeat("1", 40)
		require.False(t, a.matchesFleet(approved))
		a.Producers[i] = before
	}
	a.RefundFix = ""
	require.False(t, a.matchesFleet(approved))
	a.RefundFix = refundFix
	a.Producers = a.Producers[:2]
	require.False(t, a.matchesFleet(approved))
}
