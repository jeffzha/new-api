package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/agencyhub"
	"gorm.io/gorm"
)

// The release operator verifies source ancestry and maps each immutable
// build to its digest. A commit string by itself cannot identify live code.
const refundFix = "10ea488541f2e268270984638ea3ad911f72dbca"

// Empty in every ordinary Hub build. Only the offline release helper may
// pin an already checked revision and executable digest for each role.
var approvedRefundFleet string

type refundProducer struct {
	Role     string `json:"role"`
	PID      int    `json:"pid"`
	Start    string `json:"start"`
	SHA256   string `json:"sha256"`
	Revision string `json:"revision"`
	verified os.FileInfo
}

type tierApproval struct {
	Scope     agencyhub.TierRecovery `json:"scope"`
	RefundFix string                 `json:"refundFix"`
	Producers []refundProducer       `json:"producers"`
}

func (p refundProducer) current() bool {
	if p.verified != nil {
		info, err := os.Stat("/proc/" + strconv.Itoa(p.PID) + "/exe")
		if err != nil || !os.SameFile(p.verified, info) {
			return false
		}
	}
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(p.PID) + "/stat")
	if err != nil {
		return false
	}
	pos := bytes.LastIndex(stat, []byte(") "))
	if pos < 0 {
		return false
	}
	fields := strings.Fields(string(stat[pos+2:]))
	return len(fields) > 19 && fields[19] == p.Start && (fields[0] == "S" || fields[0] == "R")
}

func (a tierApproval) matchesFleet(pins string) bool {
	if pins == "" || a.RefundFix != refundFix || len(a.Producers) != 3 {
		return false
	}
	var entries []string
	for _, p := range a.Producers {
		entries = append(entries, p.Revision+":"+p.SHA256)
	}
	return pins == strings.Join(entries, ",")
}

func (a tierApproval) verify() bool {
	if !a.matchesFleet(approvedRefundFleet) {
		return false
	}
	seen := map[int]bool{}
	rev := regexp.MustCompile(`^[0-9a-f]{40}$`)
	for i, role := range []string{"blue", "green", "standby"} {
		p := a.Producers[i]
		if p.Role != role || p.PID <= 1 || seen[p.PID] || !rev.MatchString(p.Revision) || len(p.SHA256) != 64 || !p.current() {
			return false
		}
		seen[p.PID] = true
		exe := "/proc/" + strconv.Itoa(p.PID) + "/exe"
		if name, err := os.Readlink(exe); err != nil || !strings.HasSuffix(name, "/new-api") {
			return false
		}
		f, err := os.Open(exe)
		if err != nil {
			return false
		}
		h := sha256.New()
		info, statErr := f.Stat()
		_, err = io.Copy(h, f)
		f.Close()
		if statErr != nil || err != nil || hex.EncodeToString(h.Sum(nil)) != p.SHA256 {
			return false
		}
		a.Producers[i].verified = info
	}
	return a.current()
}

func (a tierApproval) current() bool {
	if len(a.Producers) != 3 || !onlyApprovedGateways("/proc", a.Producers) {
		return false
	}
	for _, p := range a.Producers {
		if p.verified == nil || !p.current() {
			return false
		}
	}
	return true
}

// Optional, bounded preflight for the original retry. Hash the three binaries
// before the due second, then wait without a DB connection or a reserved lease.
// A different retry is never followed; the transaction rechecks the evidence.
func (a tierApproval) awaitOriginal(ctx context.Context) error {
	p := a.Scope
	if p.RetryAt == 0 {
		return nil
	}
	now := time.Now()
	if p.ApprovedAt > now.Unix() || p.ApprovedAt <= now.Unix()-30 || p.RetryAt < p.ApprovedAt ||
		p.RetryAt > p.ApprovedAt+3 || p.RetryAt < now.Unix() {
		return errors.New("outside reviewed retry window")
	}
	if delay := time.Unix(p.RetryAt, 0).Sub(now); delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
	}
	if ctx.Err() != nil || time.Now().Unix() != p.RetryAt || !a.current() {
		return errors.New("retry window or refund producer changed")
	}
	return nil
}

func recoverTierDelivery(args []string, reversal bool) error {
	mode := "one-reviewed-delivery"
	if reversal {
		mode = "one-reviewed-reversal"
	}
	if len(args) != 1 || os.Getenv("SQL_DSN") == "" ||
		os.Getenv("AGENCY_HUB_BACKGROUND_DISABLED") != "true" || os.Getenv("AGENCY_HUB_AUTO_MIGRATE") != "false" ||
		os.Getenv("AGENCY_HUB_TIER_RECOVERY") != mode ||
		os.Getenv("AGENCY_COMMISSION_OPS_TENANT") != "tenant_37d7eee224105e97" {
		return errors.New("explicit isolated domestic recovery command required")
	}
	// Use an inherited regular file, never open a caller-supplied path. Require
	// the separately pinned exact canonical bytes; reject extra or duplicate keys.
	info, err := os.Stdin.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() <= 0 || info.Size() > 4096 {
		return errors.New("private approval input required")
	}
	raw, err := io.ReadAll(io.LimitReader(os.Stdin, 4097))
	sum := sha256.Sum256(raw)
	var approval tierApproval
	if err != nil || int64(len(raw)) != info.Size() || hex.EncodeToString(sum[:]) != args[0] || common.Unmarshal(raw, &approval) != nil {
		return errors.New("invalid approval digest or format")
	}
	canonical, err := common.Marshal(approval)
	if err != nil || !bytes.Equal(raw, canonical) || !approval.verify() {
		return errors.New("invalid approval or unverified refund producers")
	}
	if err := approval.awaitOriginal(context.Background()); err != nil {
		return err
	}
	return tierReport(func(ctx context.Context, db *gorm.DB) (any, error) {
		if reversal {
			return agencyhub.RecoverTierReversal(ctx, db, approval.Scope, approval.current)
		}
		return agencyhub.RecoverTierDelivery(ctx, db, approval.Scope, approval.current)
	})
}
