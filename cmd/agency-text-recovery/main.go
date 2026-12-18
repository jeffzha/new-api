// One-shot operator for reviewed large-wallet or two-tier text reservations.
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
	"strings"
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
	var b struct {
		User       int64
		Connection string
		Items      []item
		Mode       string
	}
	raw, err := io.ReadAll(io.LimitReader(os.Stdin, 65537))
	if err != nil || len(raw) > 65536 || common.Unmarshal(raw, &b) != nil || len(b.Items) == 0 || len(b.Items) > 40 || len(b.Connection) != 64 || b.User <= 0 || os.Getenv("OPS_GATEWAY_ID") != "gateway-production" || !model.CNFinanceCaptureEnabled() || os.Getenv("OPS_DISTRIBUTOR_EVENTS_ENABLED") != "true" {
		return errors.New("scope")
	}
	if b.Mode != "" && b.Mode != "paid_tier" && b.Mode != "statement" {
		return errors.New("unknown mode")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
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
	hashes := strings.Split(approval, ",")
	if approval != "" && len(hashes) != len(b.Items) {
		return errors.New("approval count")
	}
	for i, d := range b.Items {
		var preview, key, hash string
		if approval != "" {
			hash = hashes[i]
		}
		if hash == "" && approval != "" {
			return errors.New("missing approval")
		}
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
			if b.Mode == "statement" {
				if d.Receipt == nil || len(b.Items) != 1 || d.Receipt.Journal != d.Journal || d.Receipt.Actual != d.Actual {
					return errors.New("statement scope")
				}
				preview, key, e = model.ReviewProviderStatementTx(tx, b.User, b.Connection, *d.Receipt, hash)
			} else {
				if d.Receipt != nil {
					return errors.New("unexpected statement")
				}
				preview, key, e = reviewMode(tx, b.User, b.Connection, d, hash, b.Mode == "paid_tier")
			}
			return e
		})
		if err != nil {
			return err
		}
		fmt.Printf("journal=%d quota=%d preview=%s committed=%t\n", d.Journal, d.Actual, preview, approval != "")
		if approval != "" {
			if err := errors.Join(model.InvalidateUserCache(int(b.User)), model.InvalidateTokenCache(key)); err != nil {
				fmt.Fprintln(os.Stderr, "Committed; verify cache eviction. Do not repeat the write.")
				return err
			}
		}
		time.Sleep(55 * time.Millisecond)
	}
	return nil
}
