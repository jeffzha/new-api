//go:build !linux

package common

import "os"

const backgroundLocksSupported = false

// The shared-host ownership mode is supported by the Linux release controller.
// Other platforms retain legacy behavior unless explicitly configured, in
// which case they must fail closed rather than run without a working fence.
func lockBackgroundFile(_ *os.File) bool { return false }
