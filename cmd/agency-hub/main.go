package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/agencyhub"
	"github.com/joho/godotenv"
	"gorm.io/gorm"
)

func main() {
	if err := run(); err != nil {
		common.FatalLog(err.Error())
	}
}

func run() error {
	// A read-only review must not initialize the application, run schema
	// repairs or start the sender, even on a misconfigured host.
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "review-tier-delivery", "review-tier-reversal":
			return reviewTierDelivery(os.Args[2:], os.Args[1] == "review-tier-reversal")
		case "recover-tier-delivery", "recover-tier-reversal":
			return recoverTierDelivery(os.Args[2:], os.Args[1] == "recover-tier-reversal")
		}
	}
	_ = godotenv.Load(".env")
	common.InitEnv()
	common.IsMasterNode = false
	logger.SetupLogger()
	if err := model.InitDB(); err != nil {
		return fmt.Errorf("initialize main database: %w", err)
	}
	config := agencyhub.LoadConfig()
	command := "serve"
	if len(os.Args) > 1 {
		command = os.Args[1]
	}
	selectedDir, selected := os.LookupEnv("AGENCY_HUB_SELECTED_HANDOFF_DIR")
	standbyDir, standby := os.LookupEnv("AGENCY_HUB_STANDBY_HANDOFF_DIR")
	if scope, set := os.LookupEnv("AGENCY_HUB_STANDBY_SCOPE"); set {
		if !standby || scope != "ordinary-only" || !config.CommissionEnabled {
			return errors.New("ordinary-only requires a domestic standby with legacy commission processing")
		}
		config.KeepSelectedConsumer = true
	}
	if selected || standby {
		// Older state binaries ignore this opt-in. Keep their full worker
		// explicitly disabled even on rollback, and reject drift before DDL.
		_, fullHandoff := os.LookupEnv("AGENCY_HUB_HANDOFF_DIR")
		if command != "serve" || selected == standby || selectedDir+standbyDir == "" || fullHandoff || os.Getenv("AGENCY_HUB_BACKGROUND_DISABLED") != "true" ||
			os.Getenv("AGENCY_HUB_AUTO_MIGRATE") != "false" || os.Getenv("AGENCY_DOMESTIC_COMMISSION_PLAN_ENABLED") != "false" ||
			os.Getenv("OPS_GATEWAY_ID") != "gateway-production" || os.Getenv("AGENCY_HUB_INSTANCE_ID") != config.InstanceID || !config.FactProjectionEnabled {
			return errors.New("standby or selected handoff requires an explicit domestic HTTP-only Hub without migration or admission")
		}
	}
	if command == "migrate" {
		seconds := 60
		if value, err := strconv.Atoi(os.Getenv("AGENCY_HUB_MIGRATION_TIMEOUT_SECONDS")); err == nil && value > 0 {
			seconds = value
		}
		if err := model.MigrateAgencyWithTimeout(model.DB, time.Duration(seconds)*time.Second); err != nil {
			return err
		}
		common.SysLog("Agency Hub migration completed")
		return nil
	}
	if command == "migrate-writer-fence" {
		if err := model.MigrateAgencyWriterFence(model.DB); err != nil {
			return err
		}
		common.SysLog("Agency Hub writer fence migration completed")
		return nil
	}
	if command == "prepare-domestic-commission" {
		if os.Getenv("OPS_GATEWAY_ID") != "gateway-production" {
			return errors.New("domestic commission preparation requires the exact domestic gateway")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		db := model.DB.WithContext(ctx)
		return db.Transaction(func(tx *gorm.DB) error {
			if tx.Dialector.Name() == "postgres" {
				if err := tx.Exec("SET LOCAL lock_timeout = '500ms'; SET LOCAL statement_timeout = '8s'").Error; err != nil {
					return err
				}
				if err := tx.Exec("SELECT pg_advisory_xact_lock(72432027)").Error; err != nil {
					return err
				}
			}
			return model.PrepareDomesticCommissionClaims(tx)
		})
	}
	if command == "migrate-consumer-prefix" {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		db := model.DB.WithContext(ctx)
		if db.Dialector.Name() == "postgres" {
			return db.Transaction(func(tx *gorm.DB) error {
				if err := tx.Exec("SET LOCAL lock_timeout = '2s'").Error; err != nil {
					return err
				}
				return model.MigrateAgencyConsumerPrefix(tx)
			})
		}
		return model.MigrateAgencyConsumerPrefix(db)
	}
	if command == "warm-consumer-prefix" {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		return agencyhub.New(model.DB, nil, config).WarmConsumerPrefixes(ctx)
	}
	if command == "consume-domestic-commission" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return agencyhub.New(model.DB, nil, config).RunDomesticCommissionConsumer(ctx)
	}
	if command == "reconcile" {
		app := agencyhub.New(model.DB, nil, config)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		summary, err := app.Reconcile(ctx)
		if err != nil {
			return fmt.Errorf("agency reconciliation failed: %w", err)
		}
		encoded, err := common.Marshal(summary)
		if err != nil {
			return fmt.Errorf("encode reconciliation summary: %w", err)
		}
		fmt.Println(string(encoded))
		return nil
	}
	if command != "serve" {
		if command == "recover-pricing-sources" {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			rootID, _ := strconv.ParseInt(os.Getenv("AGENCY_PRICING_REPAIR_ROOT_ID"), 10, 64)
			report, err := agencyhub.New(model.DB, nil, config).RecoverPricingSources(ctx, os.Getenv("AGENCY_PRICING_REPAIR_PLAN_HASH"), rootID)
			if err != nil {
				return err
			}
			encoded, err := common.Marshal(report)
			if err != nil {
				return err
			}
			fmt.Println(string(encoded))
			return nil
		}
		if command == "repair-pricing" || command == "rollback-pricing" || command == "restore-negotiated-pricing" {
			app := agencyhub.New(model.DB, nil, config)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			rootID, _ := strconv.ParseInt(os.Getenv("AGENCY_PRICING_REPAIR_ROOT_ID"), 10, 64)
			if command == "rollback-pricing" {
				return app.RollbackPricingRepair(ctx, os.Getenv("AGENCY_PRICING_REPAIR_PLAN_HASH"), rootID)
			}
			var report agencyhub.PricingRepairReport
			var err error
			if command == "restore-negotiated-pricing" {
				report, err = app.RestoreNegotiatedPricing(ctx, os.Getenv("AGENCY_PRICING_ORIGINAL_REPAIR_HASH"), os.Getenv("AGENCY_PRICING_REPAIR_PLAN_HASH"), rootID)
			} else {
				report, err = app.RepairPricing(ctx, os.Getenv("AGENCY_PRICING_REPAIR_PLAN_HASH"), rootID)
			}
			if err != nil {
				return fmt.Errorf("pricing repair failed: %w", err)
			}
			encoded, err := common.Marshal(report)
			if err != nil {
				return err
			}
			fmt.Println(string(encoded))
			return nil
		}
		return fmt.Errorf("unknown command %q; expected serve, migrate, migrate-writer-fence, reconcile, recover-pricing-sources, repair-pricing, restore-negotiated-pricing, or rollback-pricing", command)
	}
	if config.AutoMigrate {
		if err := model.MigrateAgency(model.DB); err != nil {
			return err
		}
	}
	// Credit statements are emailed with the platform's SMTP settings, which
	// live in the options table. Without this the sidecar would render its
	// email path as unconfigured even though the main service can send mail.
	model.InitOptionMap()
	if err := model.InitLogDB(); err != nil {
		return fmt.Errorf("initialize log database: %w", err)
	}
	app := agencyhub.New(model.DB, model.LOG_DB, config)
	if config.SSOPublicKeyFile != "" {
		key, err := agencyhub.LoadSSOPublicKey(config.SSOPublicKeyFile)
		if err != nil {
			return fmt.Errorf("load agency SSO public key: %w", err)
		}
		app.SetSSOPublicKey(key)
	}
	if config.CommandServicePublicKeyFile != "" {
		key, err := agencyhub.LoadSSOPublicKey(config.CommandServicePublicKeyFile)
		if err != nil {
			return fmt.Errorf("load agency command service public key: %w", err)
		}
		app.SetCommandServicePublicKey(key)
	}
	if config.CommandServicePrivateKeyFile != "" {
		key, err := agencyhub.LoadSSOPrivateKey(config.CommandServicePrivateKeyFile)
		if err != nil {
			return fmt.Errorf("load agency command service private key: %w", err)
		}
		app.SetCommandServicePrivateKey(key)
	}
	if err := app.InitializeCommandTransport(); err != nil {
		return fmt.Errorf("initialize agency command transport: %w", err)
	}
	defer app.CloseCommandTransport()
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(quit)
	var drain chan os.Signal
	var done <-chan struct{}
	var runID string
	workerCtx, stopWorker := context.WithCancel(context.Background())
	defer stopWorker()
	if standby {
		stop, err := armFullStandby(workerCtx, standbyDir, config, app)
		if err != nil {
			return err
		}
		defer stop()
	} else if selected {
		// Arm, but do not claim on startup. HTTP remains available throughout
		// an explicit handoff, even if another process still holds the lock.
		stop, err := armSelectedProjection(workerCtx, selectedDir, config)
		if err != nil {
			return err
		}
		defer stop()
	} else if os.Getenv("AGENCY_HUB_BACKGROUND_DISABLED") != "true" {
		if directory, configured := os.LookupEnv("AGENCY_HUB_HANDOFF_DIR"); configured {
			if os.Getenv("OPS_GATEWAY_ID") != "gateway-production" || os.Getenv("AGENCY_HUB_INSTANCE_ID") != config.InstanceID || !config.FactProjectionEnabled {
				return errors.New("worker handoff requires an explicit domestic fact worker identity")
			}
			lock, request, err := acquireWorker(directory, config.InstanceID)
			if err != nil {
				return err
			}
			// Keep the lock even after a drain request, until HTTP and the
			// worker have both finished. Never start a successor on a timer.
			defer lock.Close()
			drain = request
			defer signal.Stop(drain)
			done, err = app.StartWorker(workerCtx)
			if err != nil {
				return fmt.Errorf("start agency worker: %w", err)
			}
		} else {
			// A rebuilt domestic Hub may still have the pre-lock launch spec.
			// It can drain, but it cannot prove exclusion or grant a successor.
			drain = domesticDrain(os.Getenv("OPS_GATEWAY_ID"), os.Getenv("AGENCY_HUB_INSTANCE_ID"), config.InstanceID)
			if drain != nil {
				defer signal.Stop(drain)
			}
			done = app.StartBackground(workerCtx)
		}
		runID = fmt.Sprintf("instance=%q run=%s", config.InstanceID, rand.Text())
		if _, locked := os.LookupEnv("AGENCY_HUB_HANDOFF_DIR"); !locked && drain != nil {
			common.SysLog("agency worker drain-only ready " + runID)
		}
		common.SysLog("agency worker started " + runID)
		defer func() {
			stopWorker()
			if done != nil {
				<-done
				common.SysLog("agency worker drained " + runID)
			}
		}()
	}
	app.SetReady(true)
	server := &http.Server{Addr: ":" + config.Port, Handler: app.Router(), ReadHeaderTimeout: 30 * time.Second}
	serverErrors := make(chan error, 1)
	go func() {
		common.SysLog("Agency Hub started on port " + config.Port)
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErrors <- err
		}
	}()
	for {
		select {
		case sig := <-quit:
			stopWorker()
			common.SysLog(fmt.Sprintf("received signal %v", sig))
		case <-drain:
			stopWorker()
			common.SysLog("agency worker drain requested " + runID)
			drain = nil
			continue
		case <-done:
			if workerCtx.Err() == nil {
				return errors.New("agency worker stopped unexpectedly")
			}
			common.SysLog("agency worker drained " + runID)
			done = nil
			continue
		case err := <-serverErrors:
			return err
		}
		break
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return server.Shutdown(shutdownCtx)
}
