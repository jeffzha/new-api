package opsclient

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/rogpeppe/go-internal/lockedfile"
)

// The station is a routing and ledger identity. Only the signing key may
// change once bound: switching identities requires a separate cursor migration.
type Station struct {
	ConsoleURL string `json:"console_url,omitempty"`
	URL        string `json:"url"`
	Gateway    string `json:"gateway"`
	Secret     string `json:"secret"`
	Revision   string `json:"revision"`
}

var (
	stationMu          sync.Mutex
	ErrStationConflict = errors.New("station binding changed")
	ErrStationInvalid  = errors.New("invalid station settings")
	ErrStationCheck    = errors.New("station verification failed")
	ErrStationStorage  = errors.New("station storage unavailable")
	activeStation      atomic.Pointer[Station]
	stationID          = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,159}$`)
)

func EnvironmentStation() Station {
	return Station{URL: strings.TrimRight(os.Getenv("OPS_PUSH_URL"), "/"), Gateway: os.Getenv("OPS_PUSH_KEY_ID"), Secret: os.Getenv("OPS_PUSH_SECRET"), Revision: "environment"}
}

func CurrentStation() Station {
	if s := activeStation.Load(); s != nil {
		return *s
	}
	return EnvironmentStation()
}

// ConsoleURL is a browser link only. Never use it for signing or API requests.
func ValidConsoleURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && len(raw) <= 512 && strings.HasPrefix(raw, "https://") && u.Hostname() != "" && u.User == nil && u.RawQuery == "" && !u.ForceQuery && u.Fragment == "" && !strings.ContainsAny(raw, "#%\\") && (u.Path == "" || u.Path == "/test")
}

func (s Station) DisplayURL() string {
	u, err := url.Parse(s.URL)
	if err != nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return ""
	}
	return s.URL
}

func (s Station) Complete() bool { return s.URL != "" && s.Gateway != "" && s.Secret != "" }

// ReceiptBindingSecret keeps the original local credential binding across
// restarts. Requests are signed separately with the active station key.
func (s Station) ReceiptBindingSecret() string {
	initial := EnvironmentStation()
	if initial.Complete() && initial.URL == s.URL && initial.Gateway == s.Gateway {
		return initial.Secret
	}
	return s.Secret
}

// Only clients already using the same deployed credentials join the rotation.
// Independent reporting credentials and unrelated OPS endpoints stay isolated.
func SigningSecret(base, id, original string) string {
	s := activeStation.Load()
	if s == nil || s.URL != strings.TrimRight(base, "/") || s.Gateway != id {
		return original
	}
	if initial := EnvironmentStation(); !initial.Complete() || initial.Secret != original {
		return original
	}
	return s.Secret
}

// Push, catalog and inventory workers always sign for the bound station.
func StationSecret(base, id, original string) string {
	if s := activeStation.Load(); s != nil && s.URL == base && s.Gateway == id {
		return s.Secret
	}
	return original
}

func stationPath() string {
	dir := os.Getenv("OPS_STATION_DIR")
	if dir == "" {
		dir = "/data/.tokenops"
	}
	return filepath.Join(dir, "station.v1")
}

func stationCipher() (cipher.AEAD, error) {
	key := os.Getenv("CRYPTO_SECRET")
	if key == "" {
		key = os.Getenv("SESSION_SECRET")
	}
	if len(key) < 32 {
		return nil, ErrStationStorage
	}
	sum := sha256.Sum256([]byte("tokenops:station:v1\x00" + key))
	block, err := aes.NewCipher(sum[:])
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func (s Station) validate(bound Station) error {
	if s.ConsoleURL != "" && !ValidConsoleURL(s.ConsoleURL) {
		return ErrStationInvalid
	}
	if (bound.URL != "" && s.URL != bound.URL) || (bound.Gateway != "" && s.Gateway != bound.Gateway) {
		return ErrStationConflict
	}
	u, err := url.Parse(s.URL)
	if err != nil || len(s.URL) > 512 || !strings.HasPrefix(s.URL, "https://") {
		return ErrStationInvalid
	}
	if u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Opaque != "" || u.RawPath != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.ContainsAny(s.URL, "#%\\") || (u.Path != "" && !(s.URL == EnvironmentStation().URL && u.Path == "/test")) {
		return ErrStationInvalid
	}
	if !stationID.MatchString(s.Gateway) || len(s.Secret) < 16 || len(s.Secret) > 512 || strings.ContainsAny(s.Secret, " \t\r\n") {
		return ErrStationInvalid
	}
	for _, prefix := range []string{"OPS_BILLING", "OPS_PRICING", "OPS_FEES", "OPS_UPSTREAM"} {
		if bound.Complete() {
			break
		}
		if base := strings.TrimRight(os.Getenv(prefix+"_URL"), "/"); base != "" && base != s.URL {
			return ErrStationConflict
		}
		if id := os.Getenv(prefix + "_KEY_ID"); id != "" && id != s.Gateway {
			return ErrStationConflict
		}
	}
	return nil
}

func loadStation() (Station, error) {
	base := EnvironmentStation()
	b, err := os.ReadFile(stationPath())
	if errors.Is(err, os.ErrNotExist) {
		return base, nil
	}
	if err != nil {
		return base, ErrStationStorage
	}
	a, err := stationCipher()
	if err != nil {
		return base, err
	}
	raw, err := a.Open(nil, nil, b, nil)
	var s Station
	if err != nil || common.Unmarshal(raw, &s) != nil || s.validate(base) != nil || s.Revision == "" {
		return base, ErrStationStorage
	}
	return s, nil
}

// A shared encrypted file lets the management node and existing workers
// use the same revision without writing to the generic options API.
func RefreshStation() error {
	stationMu.Lock()
	defer stationMu.Unlock()
	s, err := loadStation()
	if err != nil {
		return err
	}
	if s.Revision != "environment" {
		activeStation.Store(&s)
	}
	return nil
}

// Wait for the first verified binding without starting duplicate pollers.
func AwaitStation(ctx context.Context, start func(context.Context) error) {
	go func() {
		ticker := time.NewTicker(3 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if !CurrentStation().Complete() {
					continue
				}
				if err := start(ctx); err != nil {
					common.SysError("TokenOps: cannot start station synchronization")
					ticker.Reset(time.Minute)
					continue
				}
				return
			}
		}
	}()
}

func WatchStation(ctx context.Context) {
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	failed := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			err := RefreshStation()
			if err != nil && !failed {
				common.SysError("TokenOps: cannot reload connection, retaining last verified key")
			}
			failed = err != nil
		}
	}
}

// A preconfigured private endpoint is trusted only by exact match. For a
// dashboard bootstrap, check the IP at dial time on every new connection.
func StationTransport(base string) *http.Transport {
	if base == "" || base == EnvironmentStation().URL || !strings.HasPrefix(base, "https://") {
		return nil
	}
	transport := &http.Transport{TLSHandshakeTimeout: 4 * time.Second, IdleConnTimeout: time.Minute}

	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, ErrStationInvalid
		}
		ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, err
		}
		policy := common.SSRFProtection{}
		for _, ip := range ips {
			if !ip.IP.IsGlobalUnicast() || !policy.IsIPAccessAllowed(ip.IP) {
				return nil, ErrStationInvalid
			}
		}
		var dialer net.Dialer
		for _, ip := range ips {
			if conn, e := dialer.DialContext(ctx, network, net.JoinHostPort(ip.IP.String(), port)); e == nil {
				return conn, nil
			}
		}
		return nil, ErrStationCheck
	}
	return transport
}

func SaveStation(ctx context.Context, s Station, check func(context.Context, Station) error) error {
	s.URL = strings.TrimSuffix(strings.TrimSpace(s.URL), "/")
	s.Gateway = strings.TrimSpace(s.Gateway)
	s.Secret = strings.TrimSpace(s.Secret)
	s.ConsoleURL = strings.TrimRight(strings.TrimSpace(s.ConsoleURL), "/")
	currentView := CurrentStation()
	if s.ConsoleURL == "" {
		s.ConsoleURL = currentView.ConsoleURL
	}
	if s.Secret == "" && currentView.Complete() && s.ConsoleURL != "" && s.ConsoleURL != currentView.ConsoleURL {
		s.Secret = currentView.Secret
	}
	if err := s.validate(currentView); err != nil {
		return err
	}
	a, err := stationCipher()
	if err != nil {
		return ErrStationStorage
	}
	path := stationPath()
	dir := filepath.Dir(path)
	if os.MkdirAll(dir, 0700) != nil {
		return ErrStationStorage
	}
	unlock, err := lockedfile.MutexAt(path + ".lock").Lock()
	if err != nil {
		return ErrStationStorage
	}
	defer unlock()
	stationMu.Lock()
	defer stationMu.Unlock()
	current, err := loadStation()
	if err != nil {
		return ErrStationStorage
	}
	if current.Revision != s.Revision || current != currentView || s.validate(current) != nil {
		return ErrStationConflict
	}
	if check(ctx, s) != nil || ctx.Err() != nil {
		return ErrStationCheck
	}
	var id [16]byte
	if _, err = rand.Read(id[:]); err != nil {
		return ErrStationStorage
	}
	s.Revision = hex.EncodeToString(id[:])
	raw, err := common.Marshal(s)
	if err != nil {
		return ErrStationStorage
	}
	f, err := os.CreateTemp(dir, ".station-*")
	if err != nil {
		return ErrStationStorage
	}
	defer os.Remove(f.Name())
	_, err = f.Write(a.Seal(nil, nil, raw, nil))
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err != nil || closeErr != nil || os.Rename(f.Name(), path) != nil {
		return ErrStationStorage
	}
	activeStation.Store(&s)
	return nil
}
