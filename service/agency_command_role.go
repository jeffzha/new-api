package service

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/QuantumNous/new-api/common"
)

const (
	agencyCommandModeEnv = "AGENCY_COMMAND_WORKER_MODE"
	agencyCommandTask    = "agency-commands"
)

// ValidateAgencyCommandWorker runs before database initialization. Legacy
// deployments keep their existing conditional claims unless explicitly enrolled.
func ValidateAgencyCommandWorker() error {
	mode, configured := os.LookupEnv(agencyCommandModeEnv)
	domestic := os.Getenv("OPS_GATEWAY_ID") == "gateway-production"
	reserve := strings.HasPrefix(common.NodeName, "cn-gateway-") && strings.HasSuffix(common.NodeName, "-reserve")
	if !configured && !(domestic && reserve) {
		return nil
	}
	if !domestic || common.IsMasterNode || common.NodeName == "" || os.Getenv("NODE_NAME") != common.NodeName {
		return errors.New("agency command role requires a named domestic slave")
	}
	if mode == "standby" {
		return nil
	}
	owner := os.Getenv("GATEWAY_BACKGROUND_OWNER_FILE")
	if mode != "owner" || reserve || !filepath.IsAbs(owner) {
		return errors.New("invalid agency command role or missing regional ownership")
	}
	path := filepath.Join(filepath.Dir(owner), agencyCommandTask+".lock")
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return errors.New("missing regular agency command lock")
	}
	lock, err := os.Open(path)
	if err != nil {
		return err
	}
	return lock.Close()
}
