package agencyhub

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/require"
)

func TestDomesticIdleSuccessorVetoBeforeSender(t *testing.T) {
	app := newAgencyTestApp(t)
	app.config.InstanceID, app.config.FactProjectionEnabled = "standby", true
	t.Setenv("OPS_GATEWAY_ID", "gateway-production")
	t.Setenv("OPS_BRIDGE_URL", "http://127.0.0.1:1")
	t.Setenv("OPS_GATEWAY_KEY", "fixture")
	path := filepath.Join(t.TempDir(), "private", "wake")
	t.Setenv("OPS_DISTRIBUTOR_WAKE_SOCKET", path)
	for _, enabled := range []string{"true", "false"} {
		t.Setenv("OPS_DISTRIBUTOR_EVENTS_ENABLED", enabled)
		veto := fmt.Errorf("late cancellation")
		done, err := app.startWorker(t.Context(), true, func() error { return veto })
		require.ErrorIs(t, err, veto)
		select {
		case <-done:
		default:
			t.Fatal("started worker after handoff veto")
		}
		require.NoDirExists(t, filepath.Dir(path))
	}
}

func TestDomesticSelectedHandoffAcrossDialects(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			t.Setenv("OPS_GATEWAY_ID", "gateway-production")
			db := reconciliationConcurrentDB(t, dialect)
			require.NoError(t, model.PrepareDomesticCommissionClaims(db))
			tx := db.Begin()
			require.NoError(t, tx.Error)
			t.Cleanup(func() { require.NoError(t, tx.Rollback().Error) })
			app := New(tx, tx, Config{InstanceID: "state-blue", FactProjectionEnabled: true})
			ordinary := model.AgencyEventDelivery{EventID: "ordinary-active", Status: "claimed", LeaseUntil: 1}
			require.NoError(t, tx.Create(&ordinary).Error)
			for _, capture := range []string{"", "false", "TRUE"} {
				t.Setenv("OPS_DISTRIBUTOR_EVENTS_ENABLED", capture)
				full := New(tx, tx, Config{InstanceID: "full-blue", FactProjectionEnabled: true, CommissionEnabled: true})
				fullDone, fullErr := full.StartStandbyWorker(t.Context(), func() bool {
					t.Fatal("should not seek a grant without event capture")
					return true
				})
				require.ErrorIs(t, fullErr, ErrStandbyPreflight)
				require.ErrorContains(t, fullErr, "OPS_DISTRIBUTOR_EVENTS_ENABLED")
				require.Nil(t, fullDone)
				done, err := app.StartDomesticCommissionProjection(t.Context(), func() bool { return true })
				require.ErrorIs(t, err, ErrStandbyPreflight)
				require.Nil(t, done)
			}
			t.Setenv("OPS_DISTRIBUTOR_EVENTS_ENABLED", "true")
			for _, granted := range []func() bool{nil, func() bool { return false }} {
				done, err := app.StartDomesticCommissionProjection(t.Context(), granted)
				require.ErrorIs(t, err, ErrStandbyPreflight)
				require.Nil(t, done)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done, err := app.StartDomesticCommissionProjection(ctx, func() bool { return true })
			require.NoError(t, err)
			cancel()
			select {
			case <-done:
			case <-time.After(6 * time.Second):
				t.Fatal("selected worker did not drain")
			}
			for _, until := range []int64{1, time.Now().Unix() + 60} {
				require.NoError(t, tx.SavePoint("oldClaim").Error)
				old := model.AgencyEventDelivery{EventID: "selected-held", Status: model.DomesticCommissionDeliveryClaimed, LeaseUntil: until, LeaseOwner: "outgoing", LeaseToken: 71}
				require.NoError(t, tx.Create(&old).Error)
				done, err := app.StartDomesticCommissionProjection(t.Context(), func() bool { return true })
				require.ErrorIs(t, err, ErrStandbyPreflight)
				require.Nil(t, done)
				var retained model.AgencyEventDelivery
				require.NoError(t, tx.First(&retained, old.ID).Error)
				require.Equal(t, old, retained)
				require.NoError(t, tx.RollbackTo("oldClaim").Error)
			}
			var retained model.AgencyEventDelivery
			require.NoError(t, tx.First(&retained, ordinary.ID).Error)
			require.Equal(t, ordinary, retained)
		})
	}
}

func TestDomesticIdleSuccessorAcrossDialects(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			db := reconciliationConcurrentDB(t, dialect).Begin()
			require.NoError(t, db.Error)
			t.Cleanup(func() { require.NoError(t, db.Rollback().Error) })
			app := New(db, db, Config{InstanceID: "next", FactProjectionEnabled: true})
			t.Setenv("OPS_GATEWAY_ID", "gateway-overseas")
			require.ErrorContains(t, app.CheckIdleSuccessor(t.Context()), "domestic")
			t.Setenv("OPS_GATEWAY_ID", "gateway-production")
			t.Setenv("AGENCY_HUB_PREVIOUS_COMMISSION_OWNER", "")
			t.Setenv("AGENCY_HUB_REVIEWED_LEGACY_RUNS", "")
			t.Setenv("AGENCY_HUB_RECONCILE_MOUNTS", "")
			require.ErrorIs(t, app.CheckIdleSuccessor(t.Context()), errReconciliationLoad)
			cancelled, cancel := context.WithCancel(t.Context())
			cancel()
			require.ErrorIs(t, app.checkIdleQueues(cancelled), context.Canceled)
			require.NoError(t, db.Create(&model.AgencyEventDelivery{EventID: "standby-queued", Status: "pending"}).Error)
			require.NoError(t, app.checkIdleQueues(t.Context()))
			for _, row := range []any{
				&model.AgencyCreditTerms{UserID: 15, Status: "active", EmailEnabled: true},
				&model.AgencyCreditInvoice{UserID: 15, Status: "issued", EmailStatus: "pending"},
				&model.AgencyEventDelivery{EventID: "standby-held", Status: "claimed"},
				&model.AgencyEventDelivery{EventID: "standby-other", Status: model.DomesticCommissionDeliveryClaimed},
				&model.AgencyCommissionJob{EventID: "standby-expired", Status: "claimed", LeaseUntil: 1},
				&model.AgencyProvisioningJob{Status: "processing"},
				&model.AgencyExportJob{Status: "processing"},
				&model.AgencyOpsEvent{EventID: "standby-leased", Status: "leased"},
				&model.AgencyCommand{CommandID: "standby-uncertain", RootProofJTI: "local-standby", Status: "unknown"},
				&model.AgencyWorkerLease{Name: reconciliationLeaseName, HolderID: "still-working", ExpiresAt: time.Now().Add(time.Minute).UnixMilli()},
			} {
				require.NoError(t, db.SavePoint("predecessor").Error)
				require.NoError(t, db.Create(row).Error)
				for range 2 {
					require.ErrorContains(t, app.checkIdleQueues(t.Context()), fmt.Sprintf("requires review of %T", row))
				}
				require.NoError(t, db.RollbackTo("predecessor").Error)
			}
			// A sleeping scheduler and saved page do not represent active work.
			require.NoError(t, db.Create(&model.AgencyWorkerLease{Name: reconciliationLeaseName, ExpiresAt: time.Now().Add(time.Minute).UnixMilli()}).Error)
			require.NoError(t, db.Create(&model.AgencyReconciliationRun{RunKey: scheduledRunPrefix + "paused", Trigger: "scheduled", Status: "running"}).Error)
			history := model.AgencyReconciliationRun{RunKey: "scheduled-202610011600", Trigger: "scheduled", Status: "running", StartedAtMS: 1000}
			require.NoError(t, db.Create(&history).Error)
			baseline := fmt.Sprintf("%d:1000:%s", history.ID, history.RunKey)
			for _, invalid := range []string{"", "*", baseline + ",", baseline + "0", baseline + "," + baseline} {
				require.ErrorContains(t, app.checkLegacyRuns(t.Context(), invalid), "differs")
			}
			t.Setenv("AGENCY_HUB_REVIEWED_LEGACY_RUNS", baseline)
			require.NoError(t, app.checkIdleQueues(t.Context()))
			for _, trigger := range []string{"scheduled", "daily"} {
				late := model.AgencyReconciliationRun{Trigger: trigger, RunKey: trigger + "-202612140901", StartedAtMS: 2000, Status: "running"}
				require.NoError(t, db.Create(&late).Error)
				require.Error(t, app.checkIdleQueues(t.Context()))
				if trigger == "daily" {
					require.Error(t, app.checkLegacyRuns(t.Context(), baseline+fmt.Sprintf(",%d:2000:%s", late.ID, late.RunKey)))
				}
				require.NoError(t, db.Model(&late).Update("status", "failed").Error)
			}
			require.NoError(t, app.checkIdleQueues(t.Context()))
		})
	}
}
