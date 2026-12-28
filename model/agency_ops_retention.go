package model

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/QuantumNous/new-api/pkg/syncarchive"
	"gorm.io/gorm"
)

// ReadAgencyOpsRetention uses a bounded primary-key cursor, never a max-ID ACK.
// A retention window must be at least 30 days; ordinary delivery stays untouched.
func ReadAgencyOpsRetention(db *gorm.DB, beforeMS, afterID int64) ([]AgencyOpsEvent, int64, error) {
	if beforeMS <= 0 || beforeMS > time.Now().Add(-30*24*time.Hour).UnixMilli() || afterID < 0 {
		return nil, afterID, fmt.Errorf("invalid Ops retention window")
	}
	var rows []AgencyOpsEvent
	err := db.Where("id > ?", afterID).Order("id").Limit(100).Find(&rows).Error
	if err != nil {
		return nil, afterID, err
	}
	items := make([]AgencyOpsEvent, 0, len(rows))
	size := 0
	for _, row := range rows {
		if row.CreatedAtMS >= beforeMS || row.Status != "delivered" || row.DeliveredMS <= 0 || row.DeliveredMS >= beforeMS || row.ReviewedAtMS <= 0 || row.LeaseUntil != 0 || row.LeaseToken != "" || row.ErrorCode != "" {
			afterID = row.ID
			continue
		}
		if row.StoredAgencyBody() || len(row.Payload) <= len(`{"_syncArchiveV1":"`)+129+2 {
			afterID = row.ID
			continue
		}
		if len(items) > 0 && size+len(row.Payload) > 500*1024 {
			break
		}
		size += len(row.Payload)
		afterID = row.ID
		items = append(items, row)
	}
	return items, afterID, nil
}

// CompactAgencyOpsEvents is only called by the trusted local OPS worker after
// checking its receipt, current projection and resolved review issue. Legacy
// review ACKs alone never call this action. Event identity/hash remain durable.
func CompactAgencyOpsEvents(db *gorm.DB, beforeMS int64, proofs []AgencyOpsReview) error {
	return compactAgencyOpsEvents(db, beforeMS, proofs, "")
}

// AgencyOpsArchiveScope is independent of the D1 write switch.
func AgencyOpsArchiveScope() string {
	if os.Getenv("OPS_DISTRIBUTOR_ARCHIVE_DIR") == "" {
		return ""
	}
	return outboxScope()
}

// CompactAgencyOpsPage is a separate bridge action: older bridges must reject
// the request rather than silently ignoring the scope or expected pack.
func CompactAgencyOpsPage(db *gorm.DB, beforeMS int64, proofs []AgencyOpsReview, scope, pack string) error {
	if scope == "" || scope != AgencyOpsArchiveScope() || len(pack) != 64 {
		return fmt.Errorf("invalid Ops archive target")
	}
	return compactAgencyOpsEvents(db, beforeMS, proofs, pack)
}

func compactAgencyOpsEvents(db *gorm.DB, beforeMS int64, proofs []AgencyOpsReview, pack string) error {
	if len(proofs) < 1 || len(proofs) > 100 || beforeMS <= 0 || beforeMS > time.Now().Add(-30*24*time.Hour).UnixMilli() {
		return fmt.Errorf("invalid Ops retention proof")
	}
	root := os.Getenv("OPS_DISTRIBUTOR_ARCHIVE_DIR")
	var pending []AgencyOpsEvent
	var bodies [][]byte
	var lastID int64
	remaining := 500 * 1024
	for _, proof := range proofs {
		if proof.ID <= lastID {
			return fmt.Errorf("invalid Ops retention ordering")
		}
		lastID = proof.ID
		var row AgencyOpsEvent
		if err := db.First(&row, proof.ID).Error; err != nil {
			return err
		}
		if row.PayloadHash != proof.Hash || row.Status != "delivered" || row.DeliveredMS <= 0 || row.DeliveredMS >= beforeMS || row.CreatedAtMS >= beforeMS || row.ReviewedAtMS <= 0 || row.LeaseUntil != 0 || row.LeaseToken != "" || row.ErrorCode != "" || (pack != "" && (row.EventID != proof.EventID || row.StoredAgencyBody())) {
			return fmt.Errorf("Ops retention receipt mismatch")
		}
		if row.StoredAgencyBody() {
			body, err := row.OriginalAgencyPayload()
			if err != nil {
				return err
			}
			if syncarchive.Digest(body) != row.PayloadHash {
				return fmt.Errorf("Ops retention archive content mismatch")
			}
			continue
		}
		if syncarchive.Digest([]byte(row.Payload)) != row.PayloadHash {
			return fmt.Errorf("Ops retention content mismatch")
		}
		remaining -= len(row.Payload)
		if pack != "" && (remaining < 0 || len(row.Payload) <= len(`{"_syncArchiveV1":"`)+129+2) {
			return fmt.Errorf("invalid Ops archive page size")
		}
		pending = append(pending, row)
		bodies = append(bodies, []byte(row.Payload))
	}
	if len(pending) == 0 {
		return nil
	}
	refs, err := syncarchive.StoreCheckedBatch(root, bodies, pack)
	if err != nil {
		return err
	}
	// The immutable file is durable and verified before opening the short
	// write transaction. A concurrent retry or status change aborts the page.
	update := func(tx *gorm.DB) error {
		for i, row := range pending {
			ref := refs[i]
			if len(ref) >= len(row.Payload) {
				return fmt.Errorf("Ops retention reference does not save space")
			}
			result := tx.Model(&AgencyOpsEvent{}).Where("id = ? AND event_id = ? AND payload_hash = ? AND payload = ? AND status = 'delivered' AND reviewed_at_ms = ? AND delivered_ms = ? AND created_at_ms = ? AND lease_until = 0 AND coalesce(lease_token,'') = '' AND coalesce(error_code,'') = ''", row.ID, row.EventID, row.PayloadHash, row.Payload, row.ReviewedAtMS, row.DeliveredMS, row.CreatedAtMS).Update("payload", AgencyOpsPayload(ref))
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected != 1 {
				return fmt.Errorf("Ops retention concurrent change")
			}
		}
		return nil
	}
	if pack == "" {
		return update(db)
	}
	ctx, cancel := context.WithTimeout(db.Statement.Context, time.Second)
	defer cancel()
	return db.WithContext(ctx).Transaction(update)
}

// RestoreAgencyOpsEvents materializes archived bodies before an old-binary
// rollback. It never changes delivery state, hashes or business accounting.
func RestoreAgencyOpsEvents(db *gorm.DB, afterID int64, apply bool) (int, int64, error) {
	return restoreAgencyOpsEvents(db, afterID, apply, false)
}

// RestoreAgencyOpsInline leaves external archive packs and references alone.
func RestoreAgencyOpsInline(db *gorm.DB, afterID int64, apply bool) (int, int64, error) {
	return restoreAgencyOpsEvents(db, afterID, apply, true)
}

func restoreAgencyOpsEvents(db *gorm.DB, afterID int64, apply, inlineOnly bool) (int, int64, error) {
	if afterID < 0 {
		return 0, afterID, fmt.Errorf("invalid Ops restore cursor")
	}
	var rows []AgencyOpsEvent
	if err := db.Where("id > ?", afterID).Order("id").Limit(100).Find(&rows).Error; err != nil {
		return 0, afterID, err
	}
	count := 0
	for _, row := range rows {
		previous := afterID
		afterID = row.ID
		if !row.inline() && (inlineOnly || !syncarchive.IsReference([]byte(row.Payload))) {
			continue
		}
		if apply && row.inline() && AgencyOpsReviewScope() != "" {
			return count, previous, fmt.Errorf("disable outbox D1 writes before restore")
		}
		body, err := row.OriginalAgencyPayload()
		if err != nil {
			return count, previous, err
		}
		if syncarchive.Digest(body) != row.PayloadHash {
			return count, previous, fmt.Errorf("Ops restore hash mismatch")
		}
		if apply {
			result := db.Model(&AgencyOpsEvent{}).Where("id = ? AND payload = ? AND payload_hash = ?", row.ID, row.Payload, row.PayloadHash).Update("payload", AgencyOpsPayload(body))
			if result.Error != nil {
				return count, previous, result.Error
			}
			if result.RowsAffected != 1 {
				return count, previous, fmt.Errorf("Ops restore concurrent change")
			}
		}
		count++
	}
	return count, afterID, nil
}
