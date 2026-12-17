// Package agencyfirstchat joins one authorized local operator to one completed
// reservation. No HTTP endpoint, polling, credentials or financial RPCs.
package agencyfirstchat

import (
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"time"
)

const DirectoryEnv = "AGENCY_DOMESTIC_FIRST_CHAT_DIR"
const budget = 750 * time.Millisecond

var chargeID = regexp.MustCompile(`^[0-9]{23}[a-zA-Z0-9]{16}$`)
var sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)

func socket(seq int64) (string, error) {
	if seq != 2 && (seq < 4 || seq > 63) {
		return "", errors.New("invalid reviewed reservation sequence")
	}

	dir := os.Getenv(DirectoryEnv)
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || dir == "/" {
		return "", errors.New("dedicated absolute directory required")
	}
	canonical, err := filepath.EvalSymlinks(dir)
	if err != nil || canonical != dir {
		return "", errors.New("invalid review directory")
	}
	st, err := os.Lstat(dir)
	if err != nil || !st.IsDir() || st.Mode().Perm() != 0700 || !privateOwner(st) {
		return "", errors.New("private review directory required")
	}
	if seq == 2 {
		return filepath.Join(dir, "first.sock"), nil
	}
	return filepath.Join(dir, "next-"+strconv.FormatInt(seq, 10)+".sock"), nil
}

// Offer is called once after the reservation has committed, without a DB
// transaction. Missing/late acknowledgement must never retry or cancel a call.
func Offer(charge, digest string) error { return OfferAt(2, charge, digest) }

// Different sequences never compete for a first-chat listener. Old gateways
// do not offer later reservations and cannot consume a later approval.
func OfferAt(seq int64, charge, digest string) error {
	if !chargeID.MatchString(charge) || !sha256Hex.MatchString(digest) {
		return errors.New("invalid reservation")
	}
	path, err := socket(seq)
	if err != nil {
		return err
	}
	st, err := os.Lstat(path)
	if err != nil || st.Mode()&os.ModeSocket == 0 || st.Mode().Perm() != 0600 || !privateOwner(st) {
		return errors.New("missing private review socket")
	}
	deadline := time.Now().Add(budget)
	c, err := net.DialTimeout("unix", path, 100*time.Millisecond)
	if err != nil {
		return err
	}
	defer c.Close()
	if err = c.SetDeadline(deadline); err != nil {
		return err
	}
	if _, err = io.WriteString(c, charge+digest); err != nil {
		return err
	}
	var ack [1]byte
	if _, err = io.ReadFull(c, ack[:]); err != nil || ack[0] != 1 {
		return errors.New("first chat review not confirmed")
	}
	return nil
}

// Wait accepts at most one offer. Leave stale sockets for manual inspection.
func Wait(until time.Time, digest string, peers []string, ready func() error, enroll func(string) error) error {
	return WaitAt(2, until, digest, peers, ready, enroll)
}

func WaitAt(seq int64, until time.Time, digest string, peers []string, ready func() error, enroll func(string) error) error {
	if !sha256Hex.MatchString(digest) || len(peers) == 0 || !time.Now().Before(until) {
		return errors.New("missing or expired first chat approval")
	}
	path, err := socket(seq)
	if err != nil {
		return err
	}
	if _, err = os.Lstat(path); !os.IsNotExist(err) {
		return errors.New("existing or unknown first chat listener")
	}
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return err
	}
	defer l.Close()
	if err = os.Chmod(path, 0600); err != nil {
		return err
	}
	if err = l.SetDeadline(until); err != nil {
		return err
	}
	if err = ready(); err != nil {
		return err
	}
	c, err := l.AcceptUnix()
	if err != nil {
		return err
	}
	defer c.Close()
	approved := false
	for _, peer := range peers {
		if approvedPeer(c, peer) {
			approved = true
			break
		}
	}
	if !approved {
		return errors.New("unreviewed first chat producer")
	}
	deadline := time.Now().Add(budget)
	if until.Before(deadline) {
		deadline = until
	}
	if err = c.SetDeadline(deadline); err != nil {
		return err
	}
	var wire [39 + 64]byte
	if _, err = io.ReadFull(c, wire[:]); err != nil {
		return err
	}
	charge := string(wire[:39])
	if !chargeID.MatchString(charge) || string(wire[39:]) != digest || !time.Now().Before(until) {
		return errors.New("unexpected first chat offer")
	}
	if err = enroll(charge); err != nil {
		return err
	}
	_, err = c.Write([]byte{1})
	return err
}
