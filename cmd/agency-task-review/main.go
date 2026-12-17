// One-shot domestic operator. Supply one AgencySubmissionDecision JSON on stdin.
// Verify the supplier's terminal and billing evidence outside the gateway, then
// re-run the same input with -apply <preview hash>. No bulk or force option.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"gorm.io/gorm"
	"io"
	"os"
	"time"
)

func main() {
	approval := flag.String("apply", "", "exact reviewed preview SHA-256; omit for read-only inspection")
	flag.Parse()
	if err := run(*approval); err != nil {
		fmt.Fprintln(os.Stderr, "Review stopped. Check original journal, evidence and database scope before proceeding.")
		os.Exit(1)
	}
}
func run(approval string) error {
	var d model.AgencySubmissionDecision
	raw, err := io.ReadAll(io.LimitReader(os.Stdin, 8193))
	if err != nil || len(raw) > 8192 || common.Unmarshal(raw, &d) != nil || os.Getenv("OPS_GATEWAY_ID") != "gateway-production" || !model.CNFinanceCaptureEnabled() || os.Getenv("OPS_DISTRIBUTOR_EVENTS_ENABLED") != "true" {
		return errors.New("scope")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	db, err := model.OpenCNIntegrityOperatorDB(ctx)
	if err != nil {
		return err
	}
	pool, err := db.DB()
	if err != nil {
		return err
	}
	defer pool.Close()
	var name string
	if db.Dialector.Name() != "postgres" || db.Raw("SELECT current_database()").Scan(&name).Error != nil || name != "newapi" {
		return errors.New("database")
	}
	model.DB = db
	model.LOG_DB = db
	if approval != "" {
		common.CryptoSecret = os.Getenv("CRYPTO_SECRET")
		if common.CryptoSecret == "" || os.Getenv("REDIS_CONN_STRING") == "" || common.InitRedisClient() != nil {
			return errors.New("cache")
		}
	}
	var preview, key string
	err = model.AgencyOpsTransaction(db.WithContext(ctx), func(tx *gorm.DB) error {
		if approval == "" {
			if err := tx.Exec("SET TRANSACTION READ ONLY").Error; err != nil {
				return err
			}
		}
		for _, setting := range []string{"SET LOCAL statement_timeout='1500ms'", "SET LOCAL lock_timeout='100ms'"} {
			if err := tx.Exec(setting).Error; err != nil {
				return err
			}
		}
		var e error
		preview, key, e = model.ReviewAgencySubmissionTx(tx, d, approval)
		return e
	})
	if err != nil {
		return err
	}
	fmt.Printf("attempt=%d quota=%d preview=%s committed=%t\n", d.AttemptID, d.ReserveQuota, preview, approval != "")
	if approval != "" {
		if err := errors.Join(model.InvalidateUserCache(int(d.UserID)), model.InvalidateTokenCache(key)); err != nil {
			fmt.Fprintln(os.Stderr, "Committed; verify cache eviction. Do not repeat the write.")
			return err
		}
	}
	return nil
}
