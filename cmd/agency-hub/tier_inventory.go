package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Zero HTTP weight does not exclude a Gateway from processing funding.reverse.
// Supplement the operator's locked Docker inventory with a host PID check,
// including the final pre-commit check. No Docker calls under the DB locks.
func onlyApprovedGateways(proc string, producers []refundProducer) bool {
	if len(producers) != 3 {
		return false
	}
	want := make(map[int]bool, 3)
	for _, p := range producers {
		if p.PID <= 1 || want[p.PID] {
			return false
		}
		want[p.PID] = true
	}
	entries, err := os.ReadDir(proc)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || !entry.IsDir() {
			continue
		}
		base := filepath.Join(proc, entry.Name())
		exe, err := os.Readlink(filepath.Join(base, "exe"))
		if os.IsNotExist(err) && !want[pid] {
			continue // kernel task, zombie, or exited during inventory
		}
		if err != nil {
			return false
		}
		name := strings.TrimSuffix(exe, " (deleted)")
		if filepath.Base(name) != "new-api" {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(base, "cmdline"))
		if err != nil || name != exe || len(raw) == 0 || raw[len(raw)-1] != 0 {
			return false
		}
		args := bytes.Split(raw[:len(raw)-1], []byte{0})
		if len(args[0]) == 0 {
			return false
		}
		if len(args) == 2 && string(args[1]) == "model-health-worker" && !want[pid] {
			continue // dedicated subcommand returns before Gateway initialization
		}
		if !want[pid] || (len(args) > 1 && (string(args[1]) == "model-health-worker" || string(args[1]) == "plugin")) {
			return false
		}
		delete(want, pid)
	}
	return len(want) == 0
}
