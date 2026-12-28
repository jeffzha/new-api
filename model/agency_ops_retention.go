package model

import (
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
		if row.CreatedAtMS >= beforeMS || row.Status != "delivered" || row.DeliveredMS <= 0 || row.DeliveredMS >= beforeMS || row.ReviewedAtMS <= 0 {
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
	if len(proofs) < 1 || len(proofs) > 100 || beforeMS <= 0 || beforeMS > time.Now().Add(-30*24*time.Hour).UnixMilli() {
		return fmt.Errorf("invalid Ops retention proof")
	}
	root := os.Getenv("OPS_DISTRIBUTOR_ARCHIVE_DIR")
	var pending []AgencyOpsEvent
	var bodies [][]byte
	for _, proof := range proofs {
		var row AgencyOpsEvent
		if err := db.First(&row, proof.ID).Error; err != nil {
			return err
		}
		if row.PayloadHash != proof.Hash || row.Status != "delivered" || row.DeliveredMS <= 0 || row.DeliveredMS >= beforeMS || row.CreatedAtMS >= beforeMS || row.ReviewedAtMS <= 0 {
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
		pending = append(pending, row)
		bodies = append(bodies, []byte(row.Payload))
	}
	if len(pending) == 0 {
		return nil
	}
	refs, err := syncarchive.StoreBatch(root, bodies)
	if err != nil {
		return err
	}
	for i, row := range pending {
		ref := refs[i]
		if len(ref) >= len(row.Payload) {
			return fmt.Errorf("Ops retention reference does not save space")
		}
		result := db.Model(&AgencyOpsEvent{}).Where("id = ? AND payload_hash = ? AND payload = ? AND status = ? AND reviewed_at_ms > ? AND delivered_ms > ? AND delivered_ms < ? AND created_at_ms < ?", row.ID, row.PayloadHash, row.Payload, "delivered", 0, 0, beforeMS, beforeMS).Update("payload", AgencyOpsPayload(ref))
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return fmt.Errorf("Ops retention concurrent change")
		}
	}
	return nil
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
