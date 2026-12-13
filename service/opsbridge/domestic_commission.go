package opsbridge

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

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
		if result.DomesticReceiptScope != scope || result.Confirmed < 0 || result.Confirmed > len(raw) || result.PrefixHash != prefix(result.Confirmed) {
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
