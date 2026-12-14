package agencyhub

import (
	"errors"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func deferredCommission(t *testing.T, db *gorm.DB, event agencycontract.BillingEvent) model.AgencyCommissionJob {
	t.Helper()
	app := New(db, db, Config{FactProjectionEnabled: true, InstanceID: "prior"})
	commitComponentBillingFixture(t, db, event)
	require.NoError(t, app.RunConsumerOnce(t.Context(), 10))
	var job model.AgencyCommissionJob
	require.NoError(t, db.Where("event_id = ?", event.EventID).First(&job).Error)
	claimed, _, err := app.claimCommissionJob(job.ID, time.Now().Unix())
	require.NoError(t, err)
	require.True(t, claimed)
	require.NoError(t, db.First(&job, job.ID).Error)
	return job
}

func TestDomesticPreviousCommissionRecoveryAcrossDialects(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			t.Setenv("OPS_GATEWAY_ID", "gateway-production")
			db := reconciliationConcurrentDB(t, dialect).Begin()
			require.NoError(t, db.Error)
			t.Cleanup(func() { require.NoError(t, db.Rollback().Error) })
			app := New(db, db, Config{FactProjectionEnabled: true, CommissionEnabled: true, InstanceID: "next"})
			event := componentBillingFixture()
			job := deferredCommission(t, db, event)
			unchanged := func() {
				t.Helper()
				var current model.AgencyCommissionJob
				require.NoError(t, db.First(&current, job.ID).Error)
				require.Equal(t, job, current)
				var n int64
				require.NoError(t, db.Model(&model.AgencyCommissionLedger{}).Where("event_id = ?", event.EventID).Count(&n).Error)
				require.Zero(t, n)
			}
			_, err := app.recoverPreviousCommission(t.Context(), "prior", 0)
			require.NoError(t, err)
			unchanged()
			job.LeaseUntil = time.Now().Unix() - 1
			require.NoError(t, db.Model(&job).Update("lease_until", job.LeaseUntil).Error)
			require.NoError(t, app.drainCommissionJobs(t.Context()))
			_, err = app.recoverPreviousCommission(t.Context(), "other", 0)
			require.NoError(t, err)
			t.Setenv("OPS_GATEWAY_ID", "gateway-overseas")
			_, err = app.recoverPreviousCommission(t.Context(), "prior", 0)
			require.Error(t, err)
			t.Setenv("OPS_GATEWAY_ID", "gateway-production")
			stale := job
			stale.LeaseToken--
			require.ErrorIs(t, app.recoverCommissionLease(t.Context(), "prior", stale), gorm.ErrRecordNotFound)
			unchanged()
			rollback := errors.New("rehearse rollback")
			for _, change := range []func(*gorm.DB) error{
				func(tx *gorm.DB) error {
					return tx.Model(&model.AgencySourceEvent{}).Where("event_id = ?", job.EventID).Update("payload_hash", "changed").Error
				},
				func(tx *gorm.DB) error {
					return tx.Model(&model.AgencyBillingOutbox{}).Where("event_id = ?", job.EventID).Update("user_id", job.UserID+1).Error
				},
				func(tx *gorm.DB) error {
					return tx.Model(&model.AgencyBillingOperation{}).Where("operation_id = ?", event.OperationID).Update("committed_result", "{}").Error
				},
				func(tx *gorm.DB) error {
					return tx.Model(&model.AgencyEventDelivery{}).Where("event_id = ?", job.EventID).Update("status", "retry").Error
				},
				func(tx *gorm.DB) error {
					return tx.Create(&model.AgencyCommissionLedger{EventID: job.EventID, ComponentID: "prior-entry", AgencyID: *event.AgencyID, EntryType: "earned", CurrencyCode: "CNY", AmountMicros: 1}).Error
				},
				func(tx *gorm.DB) error {
					return tx.Create(&model.DomesticCommissionClaim{EventID: job.EventID, ChargeID: event.FinancialChargeID, UserID: job.UserID, SourceHash: job.PayloadHash, EvidenceHash: job.PayloadHash, CutoverVersion: 1, EffectiveAtMS: 1}).Error
				},
			} {
				require.ErrorIs(t, db.Transaction(func(tx *gorm.DB) error {
					require.NoError(t, change(tx))
					candidate := New(tx, tx, app.config)
					_, err := candidate.recoverPreviousCommission(t.Context(), "prior", 0)
					require.Error(t, err)
					var current model.AgencyCommissionJob
					require.NoError(t, tx.First(&current, job.ID).Error)
					require.Equal(t, job, current)
					return rollback
				}), rollback)
				unchanged()
			}
			require.ErrorIs(t, db.Transaction(func(tx *gorm.DB) error {
				require.NoError(t, New(tx, tx, app.config).recoverCommissionLease(t.Context(), "prior", job))
				return rollback
			}), rollback)
			unchanged()
			refund := componentRefundFixture(event)
			commitComponentBillingFixture(t, db, refund)
			require.ErrorIs(t, app.ProcessBillingEvent(refund), errPriorMoneySequence)
			recoverOnce := func(pending model.AgencyCommissionJob) {
				t.Helper()
				id, err := app.recoverPreviousCommission(t.Context(), "prior", 0)
				require.NoError(t, err)
				require.Equal(t, pending.ID, id)
				var current model.AgencyCommissionJob
				require.NoError(t, db.First(&current, id).Error)
				require.Equal(t, "done", current.Status)
				require.Equal(t, "next", current.LeaseOwner)
				require.NotEqual(t, pending.LeaseToken, current.LeaseToken)
				require.Zero(t, current.LeaseUntil)
				require.ErrorIs(t, app.recoverCommissionLease(t.Context(), "prior", pending), gorm.ErrRecordNotFound)
			}
			recoverOnce(job)
			prior := New(db, db, Config{FactProjectionEnabled: true, InstanceID: "prior"})
			require.NoError(t, prior.RunConsumerOnce(t.Context(), 10))
			var reversal model.AgencyCommissionJob
			require.NoError(t, db.Where("event_id = ?", refund.EventID).First(&reversal).Error)
			claimed, _, err := prior.claimCommissionJob(reversal.ID, time.Now().Unix())
			require.NoError(t, err)
			require.True(t, claimed)
			require.NoError(t, db.Model(&reversal).Update("lease_until", job.LeaseUntil).Error)
			require.NoError(t, db.First(&reversal, reversal.ID).Error)
			require.NoError(t, app.ProcessBillingEvent(refund))
			recoverOnce(reversal)
			var balance model.AgencyCommissionBalance
			require.NoError(t, db.Where("agency_id = ?", *event.AgencyID).First(&balance).Error)
			require.EqualValues(t, 150, balance.AvailableMicros)
			var stat model.AgencyDailyStat
			require.NoError(t, db.Where("agency_id = ?", *event.AgencyID).First(&stat).Error)
			require.EqualValues(t, 1, stat.Calls)
			require.EqualValues(t, 180, stat.ChargedQuota)
			require.EqualValues(t, 200, stat.CommissionMicros)
			require.EqualValues(t, 50, stat.ReversalMicros)
		})
	}
}

func TestDomesticDeferredCommissionDuplicateDoesNotStealLease(t *testing.T) {
	t.Setenv("OPS_GATEWAY_ID", "gateway-production")
	db := reconciliationConcurrentDB(t, "sqlite")
	app := New(db, db, Config{InstanceID: "next"})
	event := componentBillingFixture()
	job := deferredCommission(t, app.db, event)
	for _, enabled := range []bool{false, true} {
		app.config.FactProjectionEnabled, app.config.CommissionEnabled = true, enabled
		require.NoError(t, app.ProcessBillingEvent(event))
		var current model.AgencyCommissionJob
		require.NoError(t, app.db.First(&current, job.ID).Error)
		require.Equal(t, job, current)
		var stat model.AgencyDailyStat
		require.NoError(t, app.db.First(&stat).Error)
		require.EqualValues(t, 1, stat.Calls)
		var n int64
		require.NoError(t, app.db.Model(&model.AgencyCommissionLedger{}).Count(&n).Error)
		require.Zero(t, n)
	}
}
