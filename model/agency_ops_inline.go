package model

import (
	"bytes"
	"compress/flate"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"os"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/syncarchive"
	"gorm.io/gorm"
)

// D1 keeps the exact original in this row. Never regenerate its dictionary
// from the current schema: older events must survive changes to the exporter.
const outboxPrefix = `{"_outboxD1":"`
const maxInlineBody = 16 << 10

var outboxDictionary = func() []byte {
	var b strings.Builder
	for _, key := range strings.Fields(`eventId kind objectId record revision agency_id binding_id created_at_ms currency_code debt_after debt_delta entry_no id lot_id money_seq nonpaid_after nonpaid_delta operation_id paid_after paid_delta source_kind user_id billing_basis business_status charge_id charged_total_quota commission_amount_micros commission_quota commissionable_quota delivery_status last_cumulative_usage last_error paid_allocated_quota pricing_snapshot reserve_quota reversed_commission_quota reversed_quota segment_no settlement_cost_quota status task_id theoretical_commission_quota token_id updated_at_ms usage_hash version component_id consumed debt_consumed nonpaid_consumed released reserved reversed revoked_nonpaid revoked_reserved_debt source_snapshot_json`) {
		b.WriteString(`,"` + key + `":`)
	}
	for _, key := range strings.Fields(`billing_source cache_ratio charged_quota completion_ratio free_model is_channel_test is_stream model_price model_ratio relay_mode rounding_policy_id standard_quota version accepted_at_ms agency_id agency_state_revision binding_id binding_revision commission_eligible currency_code currency_config_version customer_sales_override_bps exchange_rate financial_charge_id funding_rule_version hierarchy model_key origin_model_name policy_revision policy_version_id pricing_engine_version quota_per_unit sales_bps schema_version settlement_bps token_id user_id actor_user_id actual_money payment_reference quota_conversion source_id source_kind`) {
		b.WriteString(`,\"` + key + `\":`)
	}
	return []byte(b.String())
}()

// The reader binding must remain installed when writes are turned off.
func outboxScope() string {
	tenant, gateway := os.Getenv("OPS_DISTRIBUTOR_OUTBOX_TENANT"), os.Getenv("OPS_GATEWAY_ID")
	if tenant == "" || gateway == "" || strings.ContainsAny(tenant+gateway, "/,\r\n") {
		return ""
	}
	return tenant + "/" + gateway
}

func AgencyOpsReviewScope() string {
	if os.Getenv("OPS_DISTRIBUTOR_OUTBOX_D1") != "true" {
		return ""
	}
	return outboxScope()
}

func (row AgencyOpsEvent) inline() bool { return strings.HasPrefix(string(row.Payload), outboxPrefix) }

// Verify both the immutable database row and the original event envelope.
func (row AgencyOpsEvent) matchesInline(raw []byte) bool {
	var e struct {
		ID       string `json:"eventId"`
		Kind     string `json:"kind"`
		Object   int64  `json:"objectId"`
		Revision int64  `json:"revision"`
		Record   struct {
			ID int64 `json:"id"`
		} `json:"record"`
	}
	return row.EventID != "" && syncarchive.Digest(raw) == row.PayloadHash && common.Unmarshal(raw, &e) == nil && e.ID == row.EventID && e.Object > 0 && e.Record.ID == e.Object && e.Revision > 0 && (e.Kind == "funding" || e.Kind == "journals" || e.Kind == "allocations")
}

// StoredAgencyBody is true only for local representations that must never
// be sent as events. Isolate an explicit replay from ordinary delivery.
func (row AgencyOpsEvent) StoredAgencyBody() bool {
	return row.inline() || syncarchive.IsReference([]byte(row.Payload))
}

func (row AgencyOpsEvent) OriginalAgencyPayload() ([]byte, error) {
	if !row.inline() {
		body, err := syncarchive.Resolve(os.Getenv("OPS_DISTRIBUTOR_ARCHIVE_DIR"), []byte(row.Payload))
		if err == nil && syncarchive.IsReference([]byte(row.Payload)) && syncarchive.Digest(body) != row.PayloadHash {
			return nil, errors.New("invalid agency archive identity")
		}
		return body, err
	}
	bad := errors.New("invalid agency outbox D1 body")
	scope := outboxScope()
	encoded, ok := strings.CutSuffix(string(row.Payload)[len(outboxPrefix):], `"}`)
	if !ok || scope == "" || len(row.Payload) > maxInlineBody || strings.ContainsAny(encoded, "\r\n") {
		return nil, bad
	}
	blob, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil || len(blob) <= sha256.Size {
		return nil, bad
	}
	src := bytes.NewReader(blob[sha256.Size:])
	z := flate.NewReaderDict(src, outboxDictionary)
	raw, err := io.ReadAll(io.LimitReader(z, maxInlineBody+1))
	closeErr := z.Close()
	if err != nil || closeErr != nil || len(raw) > maxInlineBody || src.Len() != 0 || !row.matchesInline(raw) {
		return nil, bad
	}
	proof := sha256.Sum256([]byte(scope + "\x00" + row.PayloadHash))
	if !bytes.Equal(blob[:sha256.Size], proof[:]) {
		return nil, bad
	}
	return raw, nil
}

type reviewEncoding struct {
	source AgencyOpsEvent
	packed AgencyOpsPayload
}

// One bounded PK lookup and one compressor per ACK page, outside the write
// transaction. No extra UPDATE, hot-path I/O, shared state or external file.
func prepareReviewEncoding(db *gorm.DB, rows []AgencyOpsReview, atMS int64) (map[int64]reviewEncoding, error) {
	scope := AgencyOpsReviewScope()
	if scope == "" {
		return nil, nil
	}
	proofs := make(map[int64]AgencyOpsReview, len(rows))
	var ids []int64
	seen := make(map[int64]bool, len(rows))
	for _, r := range rows {
		if seen[r.ID] {
			return nil, errors.New("duplicate agency review id")
		}
		seen[r.ID] = true
		if r.OutboxD1 == scope && r.EventID != "" && r.ID > 0 {
			ids = append(ids, r.ID)
			proofs[r.ID] = r
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	var eligible []AgencyOpsEvent
	sizeSQL := "octet_length(payload)"
	if common.UsingMainDatabase(common.DatabaseTypeSQLite) {
		sizeSQL = "length(cast(payload as blob))"
	}
	if err := db.Where(sizeSQL+" <= ?", maxInlineBody).Where("id IN ? AND reviewed_at_ms = 0 AND status = 'delivered' AND delivered_ms > 0 AND delivered_ms <= ? AND lease_until = 0 AND lease_token = '' AND error_code = ''", ids, atMS).Find(&eligible).Error; err != nil {
		return nil, err
	}
	result := make(map[int64]reviewEncoding, len(eligible))
	var buf bytes.Buffer
	z, err := flate.NewWriterDict(&buf, flate.DefaultCompression, outboxDictionary)
	if err != nil {
		return nil, err
	}
	remaining := 500 * 1024
	for _, row := range eligible {
		p := proofs[row.ID]
		if p.EventID != row.EventID || p.Hash != row.PayloadHash {
			return nil, errors.New("agency outbox proof mismatch")
		}
		if len(row.Payload) > maxInlineBody || len(row.Payload) > remaining || row.inline() || syncarchive.IsReference([]byte(row.Payload)) {
			continue
		}
		remaining -= len(row.Payload)
		raw := []byte(row.Payload)
		if syncarchive.Digest(raw) != row.PayloadHash {
			return nil, errors.New("agency outbox review hash mismatch")
		}
		if !row.matchesInline(raw) {
			continue
		}
		buf.Reset()
		z.Reset(&buf)
		proof := sha256.Sum256([]byte(scope + "\x00" + row.PayloadHash))
		buf.Write(proof[:])
		if _, err = z.Write(raw); err != nil {
			return nil, err
		}
		if err = z.Close(); err != nil {
			return nil, err
		}
		packed := AgencyOpsPayload(outboxPrefix + base64.StdEncoding.EncodeToString(buf.Bytes()) + `"}`)
		if len(packed)+32 >= len(row.Payload) {
			continue
		}
		check := row
		check.Payload = packed
		decoded, err := check.OriginalAgencyPayload()
		if err != nil || !bytes.Equal(decoded, raw) {
			return nil, errors.New("agency outbox review readback mismatch")
		}
		result[row.ID] = reviewEncoding{source: row, packed: packed}
	}
	return result, nil
}
