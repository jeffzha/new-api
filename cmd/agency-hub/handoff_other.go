//go:build !linux

package main

import (
	"context"
	"errors"
	"os"

	"github.com/QuantumNous/new-api/pkg/agencyhub"
)

func domesticDrain(_, _, _ string) chan os.Signal { return nil }

func acquireWorker(_, _ string) (*os.File, chan os.Signal, error) {
	return nil, nil, errors.New("agency worker handoff requires Linux file locks")
}

func armFullStandby(context.Context, string, agencyhub.Config, *agencyhub.App) (func(), error) {
	return nil, errors.New("standby handoff requires Linux file locks")
}

func armSelectedProjection(context.Context, string, agencyhub.Config) (func(), error) {
	return nil, errors.New("selected handoff requires Linux file locks")
}
