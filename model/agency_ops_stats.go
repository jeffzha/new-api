package model

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// AgencyOpsStatCheckpoint retains one durable dirty marker per cumulative
// statistic. It is not an accounting event; only the flushed snapshot is one.
type AgencyOpsStatCheckpoint struct {
	StatID  int64 `gorm:"primaryKey;autoIncrement:false;index:idx_agency_ops_stat_due,priority:2"`
	DueAtMS int64 `gorm:"not null;index:idx_agency_ops_stat_due,priority:1"`
}

func (AgencyOpsStatCheckpoint) TableName() string { return AgencyTablePrefix + "ops_stat_checkpoints" }

// ValidateAgencyOpsStatIndex belongs to the explicit Agency schema preparation
// and sender readiness checks, never ordinary customer request startup.
func ValidateAgencyOpsStatIndex(db *gorm.DB) error {
	return validateAgencyOpsCheckpointIndex(db, &AgencyOpsStatCheckpoint{},
		AgencyTablePrefix+"ops_stat_checkpoints", "idx_agency_ops_stat_due", []string{"due_at_ms", "stat_id"})
}

func validateAgencyOpsCheckpointIndex(db *gorm.DB, value any, table, name string, columns []string) error {
	if db.Dialector.Name() == "postgres" {
		// This driver's GetIndexes reports PostgreSQL uniqueness inverted.
		// Verify the actual catalog, including column order and readiness.
		var ready bool
		var conditions strings.Builder
		args := []any{len(columns)}
		for i, column := range columns {
			fmt.Fprintf(&conditions, " AND pg_get_indexdef(i.indexrelid,%d,true)=?", i+1)
			args = append(args, column)
		}
		args = append(args, table, name)
		if err := db.Raw(`SELECT i.indisvalid AND i.indisready AND NOT i.indisunique AND a.amname='btree'
            AND i.indpred IS NULL AND i.indexprs IS NULL AND i.indnatts=?`+conditions.String()+`
            FROM pg_index i JOIN pg_class c ON c.oid=i.indexrelid JOIN pg_am a ON a.oid=c.relam
            WHERE i.indrelid=to_regclass(?) AND c.relname=?`, args...).Scan(&ready).Error; err != nil {
			return err
		}
		if !ready {
			return fmt.Errorf("Ops checkpoint index %s missing, conflicting or not ready", name)
		}
		return nil
	}
	indexes, err := db.Migrator().GetIndexes(value)
	if err != nil {
		return err
	}
	for _, index := range indexes {
		if index.Name() != name {
			continue
		}
		unique, known := index.Unique()
		if !known || unique || !slices.Equal(index.Columns(), columns) {
			return fmt.Errorf("Ops checkpoint index %s definition conflict", name)
		}
		if db.Dialector.Name() == "sqlite" {
			var partial int
			if err := db.Raw(`SELECT partial FROM pragma_index_list(?) WHERE name=?`,
				table, name).Scan(&partial).Error; err != nil {
				return err
			}
			if partial != 0 {
				return fmt.Errorf("Ops checkpoint index %s must not have a predicate", name)
			}
		}
		return nil
	}
	return fmt.Errorf("Ops checkpoint index %s missing", name)
}

func captureAgencyOpsStatTx(tx *gorm.DB, stat *AgencyDailyStat) error {
	if os.Getenv("OPS_DISTRIBUTOR_STATS_COALESCE") != "true" {
		return captureAgencyOpsRecordTx(tx, stat, nil, false)
	}
	if stat.ID <= 0 {
		return errors.New("Ops daily-stat identity required")
	}
	// On conflict preserve the first deadline. Continuous calls cannot postpone
	// publication forever. Marker and aggregate commit or roll back together.
	marker := AgencyOpsStatCheckpoint{StatID: stat.ID, DueAtMS: time.Now().Add(30 * time.Second).UnixMilli()}
	return tx.Session(&gorm.Session{NewDB: true}).Clauses(clause.OnConflict{DoNothing: true}).Create(&marker).Error
}

// FlushAgencyOpsStats emits at most ten latest snapshots. A stat-row lock is
// acquired before the marker lock, matching business updates' lock order.
// Outbox creation and marker removal are atomic; HTTP stays outside this tx.
// force is for an explicit drain before rolling back to an older sender.
func FlushAgencyOpsStats(db *gorm.DB, nowMS int64, force bool) (int, error) {
	if nowMS <= 0 {
		return 0, errors.New("invalid Ops daily-stat flush time")
	}
	query := db.Order("due_at_ms,stat_id").Limit(10)
	if !force {
		query = query.Where("due_at_ms <= ?", nowMS)
	}
	var markers []AgencyOpsStatCheckpoint
	if err := query.Find(&markers).Error; err != nil {
		return 0, err
	}
	if len(markers) > 0 && os.Getenv("OPS_DISTRIBUTOR_EVENTS_ENABLED") != "true" {
		return 0, errors.New("Ops event capture must remain enabled to flush daily statistics")
	}
	count := 0
	for _, candidate := range markers {
		emitted := false
		err := db.Transaction(func(tx *gorm.DB) error {
			var stat AgencyDailyStat
			if err := lockForUpdate(tx).First(&stat, candidate.StatID).Error; err != nil {
				return err
			}
			var marker AgencyOpsStatCheckpoint
			err := lockForUpdate(tx).Where("stat_id = ?", candidate.StatID).First(&marker).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			if !force && marker.DueAtMS > nowMS {
				return nil
			}
			if err := captureAgencyOpsRecordTx(tx, &stat, nil, false); err != nil {
				return err
			}
			if err := tx.Delete(&marker).Error; err != nil {
				return err
			}
			emitted = true
			return nil
		})
		if err != nil {
			return count, err
		}
		if emitted {
			count++
		}
	}
	return count, nil
}
