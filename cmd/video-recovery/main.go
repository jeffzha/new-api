//go:build video_recovery

// Offline PostgreSQL-only correction. The manifest is not distributed with
// the binary; obtain it from protected storage. Default is read-only.
package main

import (
	"crypto/sha256"
	"fmt"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	"io"
	"os"
)

const manifest = "7fdb7c637091fe7640b3a648aa9e7eb60cb977656763f1958251aeb26a91ce1d"

func main() {
	data, err := io.ReadAll(io.LimitReader(os.Stdin, 1<<16))
	var plan []model.VideoRecovery
	if err != nil || fmt.Sprintf("%x", sha256.Sum256(data)) != manifest || common.Unmarshal(data, &plan) != nil || len(plan) != 35 {
		panic("unexpected recovery manifest")
	}
	db, err := gorm.Open(postgres.Open(os.Getenv("SQL_DSN")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent), SkipDefaultTransaction: true})
	if err != nil {
		panic("database unavailable")
	}
	model.DB = db
	model.LOG_DB = db
	mode := os.Getenv("VIDEO_RECOVERY")
	write := mode == "apply" || mode == "rehearse"
	var name string
	if db.Raw("select current_database()").Scan(&name).Error != nil || (name != "newapi" && name != "replay") || (mode == "rehearse" && name != "replay") || !model.CNFinanceCaptureEnabled() {
		panic("database scope")
	}
	if name == "newapi" && write {
		common.CryptoSecret = os.Getenv("CRYPTO_SECRET")
		if common.CryptoSecret == "" || os.Getenv("REDIS_CONN_STRING") == "" || common.InitRedisClient() != nil {
			panic("cache unavailable")
		}
	}
	index := os.Getenv("VIDEO_TASK")
	if write && name == "newapi" && index == "" {
		panic("one task per transaction required")
	}
	seen := 0
	for _, p := range plan {
		if index != "" && fmt.Sprint(p.Task) != index {
			continue
		}
		seen++
		var result string
		err = db.Transaction(func(tx *gorm.DB) error {
			for _, s := range []string{"set local statement_timeout='1500ms'", "set local lock_timeout='120ms'", "set local idle_in_transaction_session_timeout='3s'"} {
				if e := tx.Exec(s).Error; e != nil {
					return e
				}
			}
			var e error
			result, e = model.RecoverReleasedVideoTx(tx, p, write)
			if e != nil {
				return e
			}
			if p.UID == 14 && result != "unreconciled" || p.UID != 14 && result == "unreconciled" {
				return fmt.Errorf("funding scope changed")
			}
			if !write || mode == "rehearse" {
				return gorm.ErrInvalidTransaction
			}
			return nil
		})
		if err != nil && !((!write || mode == "rehearse") && err == gorm.ErrInvalidTransaction) {
			if name == "replay" {
				fmt.Println(err)
			}
			panic(fmt.Sprintf("task %d failed; recheck before retry", p.Task))
		}
		if name == "newapi" && write && (result == "applied" || result == "corrected") {
			if model.InvalidateUserCache(p.UID) != nil {
				panic("check cache")
			}
		}
		fmt.Printf("receipt %d %s %d\n", p.Task, result, p.Quota)
	}
	if seen == 0 {
		panic("outside manifest")
	}
}
