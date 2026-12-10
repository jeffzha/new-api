package common

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBackgroundOwnerHandoffDoesNotPromoteDatabaseMaster(t *testing.T) {
	if expected := os.Getenv("BACKGROUND_OWNER_CHILD_EXPECT"); expected != "" {
		NodeName, IsMasterNode = "green", false
		release, acquired := AcquireBackgroundTask("subscription-reset")
		if acquired {
			release()
		}
		require.Equal(t, expected == "acquired", acquired)
		return
	}
	master, name := IsMasterNode, NodeName
	t.Cleanup(func() { IsMasterNode, NodeName = master, name })
	IsMasterNode, NodeName = false, "blue"
	path := filepath.Join(t.TempDir(), "background-owner")
	t.Setenv("GATEWAY_BACKGROUND_OWNER_FILE", path)
	assert.True(t, BackgroundTasksConfigured())
	assert.False(t, IsBackgroundTaskOwner(), "missing ownership must fail closed")
	require.NoError(t, os.WriteFile(path, []byte("blue\n"), 0600))
	assert.Error(t, ValidateBackgroundTasks(), "missing shared locks must block startup")
	for _, task := range backgroundTaskNames {
		require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(path), task+".lock"), nil, 0600))
	}
	if runtime.GOOS == "linux" {
		require.NoError(t, ValidateBackgroundTasks())
	} else {
		assert.Error(t, ValidateBackgroundTasks())
	}
	assert.True(t, IsBackgroundTaskOwner())
	if runtime.GOOS == "linux" {
		require.NoError(t, os.Remove(filepath.Join(filepath.Dir(path), "subscription-reset.lock")))
		release, acquired := AcquireBackgroundTask("subscription-reset")
		assert.False(t, acquired, "missing lock must fail closed")
		assert.Nil(t, release)
		require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(path), "subscription-reset.lock"), nil, 0600))
		release, acquired = AcquireBackgroundTask("subscription-reset")
		require.True(t, acquired)
		require.NoError(t, os.WriteFile(path, []byte("green\n"), 0600))
		NodeName = "green"
		_, duplicate := AcquireBackgroundTask("subscription-reset")
		assert.False(t, duplicate, "new owner must wait for the running old pass")
		child := exec.Command(os.Args[0], "-test.run=^TestBackgroundOwnerHandoffDoesNotPromoteDatabaseMaster$")
		child.Env = append(os.Environ(), "BACKGROUND_OWNER_CHILD_EXPECT=blocked")
		output, err := child.CombinedOutput()
		require.NoError(t, err, "%s", output)
		release()
		child = exec.Command(os.Args[0], "-test.run=^TestBackgroundOwnerHandoffDoesNotPromoteDatabaseMaster$")
		child.Env = append(os.Environ(), "BACKGROUND_OWNER_CHILD_EXPECT=acquired")
		output, err = child.CombinedOutput()
		require.NoError(t, err, "%s", output)
		release, acquired = AcquireBackgroundTask("subscription-reset")
		require.True(t, acquired, "successor can run after old pass drains")
		release()
		NodeName = "blue"
		require.NoError(t, os.WriteFile(path, []byte("blue\n"), 0600))
	}
	NodeName = "green"
	assert.False(t, IsBackgroundTaskOwner())
	require.NoError(t, os.WriteFile(path, []byte("green\n"), 0600))
	assert.True(t, IsBackgroundTaskOwner())
	NodeName = "blue"
	assert.False(t, IsBackgroundTaskOwner(), "old owner must not start another pass")
	assert.False(t, IsMasterNode, "runtime handoff must not enable startup migrations")
	require.NoError(t, os.Remove(path))
	assert.False(t, IsBackgroundTaskOwner())
	t.Setenv("GATEWAY_BACKGROUND_OWNER_FILE", "")
	assert.False(t, BackgroundTasksConfigured())
	assert.False(t, IsBackgroundTaskOwner())
	IsMasterNode = true
	assert.True(t, BackgroundTasksConfigured())
	assert.True(t, IsBackgroundTaskOwner(), "legacy installations retain master behavior")
}
