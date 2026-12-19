package main

import (
	"github.com/stretchr/testify/require"
	"strings"
	"testing"
)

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
