package service

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"gorm.io/gorm"
)

const domesticCommissionSourcePath = "/internal/domestic-commission/v1/check"

// The shorter OPS deadline includes its local decision. This listener never
// accepts a source revision, caller identity or payout instruction in a body.
func StartConfiguredDomesticCommissionSource() (*AgencyCommandServer, error) {
	cfg := AgencyCommandServerConfig{
		ListenAddress:  os.Getenv("AGENCY_COMMISSION_SOURCE_LISTEN_ADDRESS"),
		CertFile:       os.Getenv("AGENCY_COMMISSION_SOURCE_CERT_FILE"),
		KeyFile:        os.Getenv("AGENCY_COMMISSION_SOURCE_KEY_FILE"),
		ClientCAFile:   os.Getenv("AGENCY_COMMISSION_SOURCE_CLIENT_CA_FILE"),
		ClientIdentity: "spiffe://agency.nexus-reach.com/domestic-product/ops-withdrawals",
	}
	if cfg.ListenAddress == "" && cfg.CertFile == "" && cfg.KeyFile == "" && cfg.ClientCAFile == "" {
		return nil, nil
	}
	if os.Getenv("OPS_GATEWAY_ID") != "gateway-production" || cfg.ListenAddress == os.Getenv("AGENCY_COMMAND_LISTEN_ADDRESS") ||
		model.DB == nil || (model.DB.Dialector.Name() != "postgres" && model.DB.Dialector.Name() != "mysql") {
		return nil, errors.New("domestic commission source requires a dedicated domestic listener and locking database")
	}
	return StartAgencyCommandServer(cfg, DomesticCommissionSourceHandler(model.DB))
}

// DomesticCommissionSourceHandler is only mounted on the dedicated mTLS
// listener. The handler is exported for the isolated cross-service fixture.
func DomesticCommissionSourceHandler(db *gorm.DB) http.Handler {
	active := make(chan struct{}, 2)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != domesticCommissionSourcePath || r.URL.RawQuery != "" {
			http.NotFound(w, r)
			return
		}
		if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.PeerCertificates) == 0 {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		peerOK := false
		for _, uri := range r.TLS.PeerCertificates[0].URIs {
			peerOK = peerOK || uri.String() == "spiffe://agency.nexus-reach.com/domestic-product/ops-withdrawals"
		}
		if !peerOK || r.ProtoMajor != 1 {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		select {
		case active <- struct{}{}:
			defer func() { <-active }()
		default:
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		// A disconnect after a commit authorization must not release an
		// otherwise healthy source transaction ahead of the OPS deadline.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
		defer cancel()
		deadline, _ := ctx.Deadline()
		ctl := http.NewResponseController(w)
		if ctl.EnableFullDuplex() != nil || ctl.SetReadDeadline(deadline) != nil || ctl.SetWriteDeadline(deadline) != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		body := bufio.NewReaderSize(http.MaxBytesReader(w, r.Body, 200), 256)
		line, err := body.ReadSlice('\n')
		var request struct{ EventID string }
		if err != nil || common.DecodeJsonStrict(bytes.NewReader(line), &request) != nil || request.EventID == "" || len(request.EventID) > 128 || strings.TrimSpace(request.EventID) != request.EventID {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		started := false
		committed := false
		err = model.WithDomesticCommissionHead(ctx, db, request.EventID, func(head model.DomesticCommissionHead) error {
			message, err := common.Marshal(head)
			if err != nil {
				return err
			}
			w.Header().Set("Content-Type", "application/x-ndjson")
			w.Header().Set("Cache-Control", "no-store")
			started = true
			if _, err := w.Write(append(message, '\n')); err != nil {
				return err
			}
			if err := ctl.Flush(); err != nil {
				return err
			}
			line, err := body.ReadSlice('\n')
			if err != nil || string(line) != "commit\n" || ctx.Err() != nil {
				return errors.New("domestic commission decision abandoned before commit")
			}
			_, writeErr := w.Write([]byte("locked\n"))
			if writeErr == nil && ctl.Flush() == nil {
				line, err = body.ReadSlice('\n')
				if err == nil && string(line) == "done\n" {
					committed = true
					return nil
				}
			}
			<-ctx.Done()
			return ctx.Err()
		})
		if !started {
			w.WriteHeader(http.StatusConflict)
		} else if err == nil && committed {
			_, _ = w.Write([]byte("complete\n"))
		}
	})
}
