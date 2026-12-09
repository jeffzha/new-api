// agency-stats-prepare explicitly prepares the regional daily-stat checkpoint.
// It does not migrate business tables or start HTTP/background services.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"gorm.io/gorm"
)

func main() {
	states := flag.Bool("states", false, "also prepare mutable report snapshot checkpoints")
	flag.Parse()
	common.InitEnv()
	common.IsMasterNode = false
	if os.Getenv("SQL_DSN") == "" {
		fmt.Fprintln(os.Stderr, "explicit regional SQL_DSN required")
		os.Exit(1)
	}
	if err := model.InitDB(); err != nil {
		fmt.Fprintln(os.Stderr, "checkpoint database unavailable")
		os.Exit(1)
	}
	pool, err := model.DB.DB()
	if err != nil {
		os.Exit(1)
	}
	defer pool.Close()
	pool.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	err = model.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if tx.Dialector.Name() == "postgres" {
			if err := tx.Exec("SET LOCAL lock_timeout='500ms'").Error; err != nil {
				return err
			}
			var locked bool
			if err := tx.Raw("SELECT pg_try_advisory_xact_lock(72432038)").Scan(&locked).Error; err != nil {
				return err
			}
			if !locked {
				return fmt.Errorf("checkpoint preparation busy")
			}
		}
		if !tx.Migrator().HasTable(&model.AgencyOpsStatCheckpoint{}) {
			if err := tx.AutoMigrate(&model.AgencyOpsStatCheckpoint{}); err != nil {
				return err
			}
		}
		if !tx.Migrator().HasIndex(&model.AgencyOpsStatCheckpoint{}, "idx_agency_ops_stat_due") {
			if err := tx.Migrator().CreateIndex(&model.AgencyOpsStatCheckpoint{}, "idx_agency_ops_stat_due"); err != nil {
				return err
			}
		}
		if err := model.ValidateAgencyOpsStatIndex(tx); err != nil {
			return err
		}
		if !*states {
			return nil
		}
		if !tx.Migrator().HasTable(&model.AgencyOpsStateCheckpoint{}) {
			if err := tx.AutoMigrate(&model.AgencyOpsStateCheckpoint{}); err != nil {
				return err
			}
		}
		if !tx.Migrator().HasIndex(&model.AgencyOpsStateCheckpoint{}, "idx_agency_ops_state_due") {
			if err := tx.Migrator().CreateIndex(&model.AgencyOpsStateCheckpoint{}, "idx_agency_ops_state_due"); err != nil {
				return err
			}
		}
		return model.ValidateAgencyOpsStateIndex(tx)
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "checkpoint preparation failed; release stopped")
		os.Exit(1)
	}
	fmt.Println("checkpoint_ready=true")
}
