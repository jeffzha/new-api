package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTierRecoveryRejectsUnlistedGatewaysEvenAtZeroWeight(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux host PID inventory")
	}
	root := t.TempDir()
	put := func(pid int, name, args string) string {
		dir := filepath.Join(root, strconv.Itoa(pid))
		require.NoError(t, os.Mkdir(dir, 0700))
		require.NoError(t, os.Symlink(name, filepath.Join(dir, "exe")))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "cmdline"), []byte(args), 0600))
		return dir
	}
	producers := []refundProducer{{PID: 110}, {PID: 111}, {PID: 112}}
	for _, p := range producers {
		put(p.PID, "/sealed/new-api", "/new-api\x00-log-dir\x00/app/logs\x00")
	}
	put(10, "/agency-hub", "agency-hub\x00serve\x00")
	put(11, "/new-api", "/new-api\x00model-health-worker\x00")
	check := func() bool { return onlyApprovedGateways(root, producers) }
	require.True(t, check())
	require.False(t, onlyApprovedGateways(root, []refundProducer{{PID: 110}, {PID: 111}, {PID: 11}}))
	// Introduce an old unlisted standby after successful preflight.
	old := put(120, "/prior/new-api", "/new-api\x00")
	require.False(t, check())
	require.NoError(t, os.WriteFile(filepath.Join(old, "cmdline"), []byte("/new-api\x00model-health-worker\x00extra\x00"), 0600))
	require.False(t, check())
	require.NoError(t, os.Remove(filepath.Join(old, "cmdline")))
	require.False(t, check())
	require.NoError(t, os.Remove(filepath.Join(old, "exe")))
	require.True(t, check())
	put(121, "/prior/new-api (deleted)", "/new-api\x00")
	require.False(t, check())
}
