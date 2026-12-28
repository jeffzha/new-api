package opsbridge

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
)

type DomesticReceiptScope struct {
	Tenant      string `json:"tenantId"`
	Gateway     string `json:"gatewayId"`
	User        string `json:"userId"`
	Agency      string `json:"agencyId"`
	Distributor string `json:"distributorId"`
	FirstHash   string `json:"firstHash,omitempty"`
}

type DomesticReceipt struct {
	DomesticReceiptScope
	Confirmed  int    `json:"confirmed"`
	PrefixHash string `json:"prefixHash"`
}

// Never use ProcessNext for this operation: the ordinary bridge automatically
// retries ambiguous deliveries. This caller holds the exclusive directory lock
// from Open and only sends one reviewed suffix, in one OPS transaction.
func (b *Bridge) DeliverDomesticBatch(ctx context.Context, scope DomesticReceiptScope, raw []string, apply bool) (int, error) {
	return b.deliverDomesticBatch(ctx, scope, raw, apply, 0)
}

func (b *Bridge) deliverDomesticBatch(ctx context.Context, scope DomesticReceiptScope, raw []string, apply bool, floor int) (int, error) {
	b.deliveryMu.Lock()
	defer b.deliveryMu.Unlock()
	if scope.Gateway != "gateway-production" || scope.Gateway != b.cfg.GatewayID || scope.Tenant == "" || scope.Distributor == "" ||
		scope.User == "" || scope.Agency == "" || len(raw) == 0 || len(raw) > 64 || b.stop != nil || b.billingSource != nil {
		return 0, errors.New("domestic commission delivery scope required")
	}
	var hashes strings.Builder
	for _, event := range raw {
		hashes.WriteString(BillingSourceProof(event))
	}
	scope.FirstHash = hashes.String()[:64]
	prefix := func(n int) string { return hash([]byte(hashes.String()[:64*n])) }
	lookup := func() (int, error) {
		result := DomesticReceipt{Confirmed: -1}
		if err := b.request(ctx, http.MethodPost, "agency-center/domestic-commission/receipt", "", scope, &result); err != nil {
			return 0, err
		}
		if result.DomesticReceiptScope != scope || result.Confirmed < floor || result.Confirmed > len(raw) || result.PrefixHash != prefix(result.Confirmed) {
			return 0, errors.New("commission receipt does not match reviewed prefix")
		}
		return result.Confirmed, nil
	}
	confirmed, err := lookup()
	if err != nil {
		return 0, err
	}
	// Keep a durable high-water mark even after confirmation. A rollback of
	// the remote cursor must never silently cause another financial POST.
	path := filepath.Join(b.cfg.StateDir, "commission-attempt.json")
	var prior DomesticReceipt
	data, err := os.ReadFile(path)
	if err == nil {
		if common.Unmarshal(data, &prior) != nil || prior.DomesticReceiptScope != scope || prior.Confirmed <= 0 || prior.Confirmed > confirmed || prior.PrefixHash != prefix(prior.Confirmed) {
			return 0, errors.New("commission attempt unresolved; reconcile original receipt")
		}
	} else if !os.IsNotExist(err) {
		return 0, err
	}
	if !apply || confirmed == len(raw) {
		return confirmed, nil
	}
	proofs := make(map[string]string)
	for _, event := range raw[confirmed:] {
		var id struct {
			Event string `json:"event_id"`
		}
		if common.UnmarshalJsonStr(event, &id) != nil || id.Event == "" || proofs[id.Event] != "" {
			return 0, errors.New("invalid commission delivery identity")
		}
		proofs[id.Event] = BillingSourceProof(event)
	}
	body := map[string]any{"sourceSystem": "new-api", "tenantId": scope.Tenant, "gatewayId": scope.Gateway, "rawEvents": raw[confirmed:], "sourceProofs": proofs}
	encoded, err := common.Marshal(body)
	if err != nil || len(encoded) > 1<<20 {
		return 0, errors.New("commission batch exceeds transport size")
	}
	data, err = common.Marshal(DomesticReceipt{scope, len(raw), prefix(len(raw))})
	if err != nil {
		return 0, err
	}
	if err := writeEvidence(path, data); err != nil {
		return 0, err
	}
	// No Idempotency-Key header here: Go's transport may otherwise retry a
	// POST on a reused connection. OPS already enforces uniqueness by event.
	var result struct{ Accepted, Duplicates int }
	err = b.request(ctx, http.MethodPost, "agency-center/billing-events", "", body, &result)
	if err != nil || result.Accepted != len(raw)-confirmed || result.Duplicates != 0 {
		return 0, fmt.Errorf("commission attempt unconfirmed after sequence %d; query original receipt", confirmed)
	}
	if n, err := lookup(); err != nil || n != len(raw) {
		return 0, errors.New("commission delivery requires receipt reconciliation")
	}
	return len(raw), nil
}

// Only the Hub owns this directory for writing. Producers mount the same
// selected-commission-v1 directory read-only and never contact OPS on relay.
type automaticConfirmation struct {
	Policy    string
	Confirmed int64
	Prefix    string
}

// Admission uses a separate short-lived proof. Financial delivery and late
// refunds do not depend on a still-open admission window or online writer.
type automaticReadiness struct {
	Policy  string
	Through int64
	Checked int64
	Opening int64 `json:",omitempty"`
}

func ReadAutomaticAdmission(dir, policy string, seq int64) (int64, string, error) {
	var proof automaticReadiness
	raw, err := os.ReadFile(filepath.Join(dir, "commission-ready.json"))
	now := time.Now().UnixMilli()
	if err != nil || common.Unmarshal(raw, &proof) != nil || proof.Policy != policy || proof.Checked <= 0 || now < proof.Checked || now-proof.Checked > 30000 || proof.Through != seq-1 {
		return 0, "", errors.New("automatic writer proof unavailable")
	}
	if seq == 2 || seq == 6 && proof.Opening == 5 {
		return seq - 1, "", nil
	}
	n, prefix, err := ReadDomesticConfirmation(dir, policy)
	if err != nil || n != proof.Through {
		return 0, "", errors.New("automatic admission receipt mismatch")
	}
	return n, prefix, nil
}

func (b *Bridge) ProbeAutomaticAdmission(ctx context.Context, scope DomesticReceiptScope, policy string, through int64) error {
	return b.ProbeAutomaticOpening(ctx, scope, policy, through, 1)
}

// After a reviewed trial, an empty OPS receipt is only valid for the first paid
// reservation. It is not an acknowledgement for any of the historical events.
func (b *Bridge) ProbeAutomaticOpening(ctx context.Context, scope DomesticReceiptScope, policy string, through, opening int64) error {
	b.deliveryMu.Lock()
	defer b.deliveryMu.Unlock()
	invalid := errors.New("automatic admission not ready")
	if scope.Gateway != "gateway-production" || scope.Gateway != b.cfg.GatewayID || len(policy) != 64 || len(scope.FirstHash) != 64 || (opening != 1 && opening != 5) || through < opening || through == opening+1 || through > 61 {
		return invalid
	}
	var result struct {
		DomesticReceipt
		Policy string `json:"autoPolicy"`
	}
	result.Confirmed = -1
	request := struct {
		DomesticReceiptScope
		Policy string `json:"autoPolicy"`
	}{scope, policy}
	if err := b.request(ctx, http.MethodPost, "agency-center/domestic-commission/receipt", "", request, &result); err != nil || result.DomesticReceiptScope != scope || result.Policy != policy {
		return invalid
	}
	if through == opening {
		if result.Confirmed != 0 || result.PrefixHash != hash(nil) {
			return invalid
		}
		for _, name := range []string{"commission-attempt.json", "commission-confirmed.json"} {
			if _, err := os.Lstat(filepath.Join(b.cfg.StateDir, name)); !os.IsNotExist(err) {
				return invalid
			}
		}
	} else {
		n, prefix, err := ReadDomesticConfirmation(b.cfg.StateDir, policy)
		if err != nil || n != through || int64(result.Confirmed) != through || prefix != result.PrefixHash {
			return invalid
		}
	}
	data, err := common.Marshal(automaticReadiness{Policy: policy, Through: through, Checked: time.Now().UnixMilli(), Opening: opening})
	if err != nil {
		return err
	}
	return writeEvidence(filepath.Join(b.cfg.StateDir, "commission-ready.json"), data)
}

func ReadDomesticConfirmation(dir, policy string) (int64, string, error) {
	var receipt automaticConfirmation
	data, err := os.ReadFile(filepath.Join(dir, "commission-confirmed.json"))
	if err != nil || common.Unmarshal(data, &receipt) != nil || receipt.Policy != policy || receipt.Confirmed < 3 || receipt.Confirmed > 64 || len(receipt.Prefix) != 64 {
		return 0, "", errors.New("no matching confirmed domestic prefix")
	}
	return receipt.Confirmed, receipt.Prefix, nil
}

func (b *Bridge) ConfirmAutomaticDelivery(ctx context.Context, scope DomesticReceiptScope, policy string, raw []string) error {
	if len(policy) != 64 || len(raw) < 3 || len(raw) > 64 {
		return errors.New("invalid automatic delivery")
	}
	var hashes strings.Builder
	for _, s := range raw {
		hashes.WriteString(BillingSourceProof(s))
	}
	path := filepath.Join(b.cfg.StateDir, "commission-confirmed.json")
	floor := 0
	if _, err := os.Lstat(path); err == nil {
		n, prefix, err := ReadDomesticConfirmation(b.cfg.StateDir, policy)
		if err != nil || n > int64(len(raw)) || prefix != hash([]byte(hashes.String()[:64*n])) {
			return errors.New("confirmed domestic history changed")
		}
		floor = int(n)
	} else if !os.IsNotExist(err) {
		return err
	}
	n, err := b.deliverDomesticBatch(ctx, scope, raw, true, floor)
	if err != nil || n != len(raw) {
		return errors.New("automatic commission batch not confirmed")
	}
	if n == floor {
		return nil
	}
	data, err := common.Marshal(automaticConfirmation{policy, int64(n), hash([]byte(hashes.String()))})
	if err != nil {
		return err
	}
	return writeEvidence(path, data)
}
