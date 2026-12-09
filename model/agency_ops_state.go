package model

import (
	"errors"
	"os"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// AgencyOpsStateCheckpoint coalesces only mutable report snapshots. Financial
// facts, object creation, bindings, prices and the authoritative wallet are
// unchanged. No usable balance is read from this delayed report projection.
type AgencyOpsStateCheckpoint struct {
	Kind      string `gorm:"size:32;primaryKey;index:idx_agency_ops_state_due,priority:2"`
	ObjectID  int64  `gorm:"primaryKey;autoIncrement:false;index:idx_agency_ops_state_due,priority:3"`
	DueAtMS   int64  `gorm:"not null;index:idx_agency_ops_state_due,priority:1"`
	Attempts  int64  `gorm:"not null"`
	ErrorCode string `gorm:"size:64;not null"`
}

func (AgencyOpsStateCheckpoint) TableName() string {
	return AgencyTablePrefix + "ops_state_checkpoints"
}

func ValidateAgencyOpsStateIndex(db *gorm.DB) error {
	return validateAgencyOpsCheckpointIndex(db, &AgencyOpsStateCheckpoint{},
		AgencyTablePrefix+"ops_state_checkpoints", "idx_agency_ops_state_due", []string{"due_at_ms", "kind", "object_id"})
}

func captureAgencyOpsStateTx(tx *gorm.DB, kind string, id int64) error {
	if id <= 0 || (kind != "wallets" && kind != "fundingLots") {
		return errors.New("invalid Ops report snapshot identity")
	}
	marker := AgencyOpsStateCheckpoint{Kind: kind, ObjectID: id, DueAtMS: time.Now().Add(30 * time.Second).UnixMilli()}
	return tx.Session(&gorm.Session{NewDB: true}).Clauses(clause.OnConflict{DoNothing: true}).Create(&marker).Error
}

// FlushAgencyOpsStates locks business row before marker, like business updates.
// Every snapshot and marker deletion commit together. A failed marker cannot
// suppress unrelated financial delivery. Force drains before an older rollback.
func FlushAgencyOpsStates(db *gorm.DB, nowMS int64, force bool) (int, error) {
	if nowMS <= 0 {
		return 0, errors.New("invalid Ops report snapshot flush time")
	}
	query := db.Order("due_at_ms,kind,object_id").Limit(10)
	if !force {
		query = query.Where("due_at_ms <= ?", nowMS)
	}
	var markers []AgencyOpsStateCheckpoint
	if err := query.Find(&markers).Error; err != nil {
		return 0, err
	}
	if len(markers) > 0 && os.Getenv("OPS_DISTRIBUTOR_EVENTS_ENABLED") != "true" {
		return 0, errors.New("Ops event capture must remain enabled to flush report snapshots")
	}
	count := 0
	var failures error
	for _, candidate := range markers {
		emitted := false
		err := db.Transaction(func(tx *gorm.DB) error {
			var value any
			switch candidate.Kind {
			case "wallets":
				value = &AgencyFundingAccount{}
			case "fundingLots":
				value = &AgencyFundingLot{}
			default:
				return errors.New("unsupported Ops report snapshot kind; marker retained")
			}
			if err := lockForUpdate(tx).First(value, candidate.ObjectID).Error; err != nil {
				return err
			}
			var marker AgencyOpsStateCheckpoint
			err := lockForUpdate(tx).Where("kind = ? AND object_id = ?", candidate.Kind, candidate.ObjectID).First(&marker).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			if !force && marker.DueAtMS > nowMS {
				return nil
			}
			if err := captureAgencyOpsRecordTx(tx, value, nil, false); err != nil {
				return err
			}
			if err := tx.Delete(&marker).Error; err != nil {
				return err
			}
			emitted = true
			return nil
		})
		if err != nil {
			if db.Statement.Context.Err() != nil {
				return count, errors.Join(failures, err)
			}
			// Preserve poison markers and a non-sensitive failure code, but move
			// their retry behind healthy due work. Compare the original deadline
			// so another flusher's successful deletion/new marker is not delayed.
			retry := db.Model(&AgencyOpsStateCheckpoint{}).
				Where("kind = ? AND object_id = ? AND due_at_ms = ?", candidate.Kind, candidate.ObjectID, candidate.DueAtMS).
				Updates(map[string]any{"due_at_ms": nowMS + time.Minute.Milliseconds(), "attempts": gorm.Expr("attempts + 1"), "error_code": "snapshot_flush_failed"})
			if retry.Error != nil {
				return count, errors.Join(failures, err, retry.Error)
			}
			failures = errors.Join(failures, err)
			continue
		}
		if emitted {
			count++
		}
	}
	return count, failures
}
