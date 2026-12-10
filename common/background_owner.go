package common

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

var backgroundTaskNames = [...]string{"subscription-reset", "credential-refresh", "redemption-expiry", "auth-cleanup", "system-scheduler", "ops-retention"}

// ValidateBackgroundTasks rejects an unusable shared lock mount at startup;
// runtime ownership reads still fail closed if the owner temporarily disappears.
func ValidateBackgroundTasks() error {
	path := os.Getenv("GATEWAY_BACKGROUND_OWNER_FILE")
	if path == "" {
		return nil
	}
	if !backgroundLocksSupported {
		return fmt.Errorf("shared background ownership requires Linux file locks")
	}
	if NodeName == "" || !filepath.IsAbs(path) {
		return fmt.Errorf("background ownership requires a node name and absolute owner path")
	}
	if _, err := os.ReadFile(path); err != nil {
		return fmt.Errorf("background owner file is unavailable: %w", err)
	}
	for _, task := range backgroundTaskNames {
		file, err := os.Open(filepath.Join(filepath.Dir(path), task+".lock"))
		if err != nil {
			return fmt.Errorf("background lock %s is unavailable: %w", task, err)
		}
		file.Close()
	}
	return nil
}

// BackgroundTasksConfigured separates runtime duties from master-only startup
// migrations. The owner file must be mounted from the same regional release
// directory into both slots; absence or a read error never grants ownership.
func BackgroundTasksConfigured() bool {
	return IsMasterNode || os.Getenv("GATEWAY_BACKGROUND_OWNER_FILE") != ""
}

func IsBackgroundTaskOwner() bool {
	path := os.Getenv("GATEWAY_BACKGROUND_OWNER_FILE")
	if path == "" {
		return IsMasterNode
	}
	if NodeName == "" {
		return false
	}
	owner, err := os.ReadFile(path)
	return err == nil && strings.TrimSpace(string(owner)) == NodeName
}

// AcquireBackgroundTask fences a pass across blue/green handoff. Locks must
// already exist in the mounted owner directory and must never be replaced.
// A running pass retains its lock when the owner changes; the successor waits
// until a later tick rather than overlapping or interrupting that pass.
func AcquireBackgroundTask(task string) (release func(), acquired bool) {
	if !IsBackgroundTaskOwner() {
		return nil, false
	}
	path := os.Getenv("GATEWAY_BACKGROUND_OWNER_FILE")
	if path == "" {
		return func() {}, true
	}
	if task == "" || strings.ContainsAny(task, "/\\.") {
		return nil, false
	}
	file, err := os.Open(filepath.Join(filepath.Dir(path), task+".lock"))
	if err != nil {
		return nil, false
	}
	if !lockBackgroundFile(file) {
		file.Close()
		return nil, false
	}
	if !IsBackgroundTaskOwner() {
		file.Close()
		return nil, false
	}
	return func() { file.Close() }, true
}
