package common

import (
	"os"

	"golang.org/x/sys/unix"
)

const backgroundLocksSupported = true

func lockBackgroundFile(file *os.File) bool {
	return unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB) == nil
}
