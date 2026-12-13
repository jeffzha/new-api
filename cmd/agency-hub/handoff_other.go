//go:build !linux

package main

import (
	"errors"
	"os"
)

func acquireWorker(_, _ string) (*os.File, chan os.Signal, error) {
	return nil, nil, errors.New("agency worker handoff requires Linux file locks")
}
