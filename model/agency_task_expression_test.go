package model

import (
	"testing"

	"github.com/QuantumNous/new-api/pkg/agencycontract"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/stretchr/testify/require"
)

func TestAgencyTieredLegacySubmission(t *testing.T) {
	for _, engine := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(engine, func(t *testing.T) {
			db := agencyDialectDB(t, engine)
			if db == nil {
				t.Skip("isolated local database not configured")
			}
			pool, err := db.DB()
			require.NoError(t, err)
			defer pool.Close()
			require.NoError(t, db.AutoMigrate(&User{}, &Token{}, &Task{}, &TaskBillingReconciliation{}))
			require.NoError(t, MigrateAgency(db))
			tx := db.Begin()
			require.NoError(t, tx.Error)
			defer tx.Rollback()
			db, task, user, token := agencySubmittedTaskFixture(t, AgencyTaskChargeBasis{Version: AgencyTaskChargeBasisVersion, Mode: "tokens", QuotaPerUnit: 10, OtherMultiplier: 1}, 100, tx)
			expr := `u("resolution") == "720p" ? tier("low", u("tokens") / 4) : tier("high", u("tokens") / 2)`
			task.PrivateData.BillingContext.TieredSnapshot = &billingexpr.BillingSnapshot{BillingMode: "tiered_expr", ModelName: "video", ExprString: expr, ExprHash: billingexpr.ExprHashString(expr), ExprVersion: billingexpr.ExprVersion(expr), TaskUsageBilling: true, QuotaPerUnit: 10, GroupRatio: .8, UsageFacts: map[string]any{"tokens": 25, "resolution": "1080p"}, EstimatedQuotaAfterGroup: 100}
			task.Properties.OriginModelName = "video"
			require.NoError(t, db.Save(&task).Error)
			task.Status = TaskStatusSuccess
			task.Data = []byte(`{"usage":{"total_tokens":40},"resolution":"720p","duration":5}`)
			result, err := CompleteAgencyTaskWithUsage(&task, TaskStatusInProgress, 40, map[string]any{"resolution": "720p", "tokens": float64(40)})
			require.NoError(t, err)
			require.Equal(t, -20, result.QuotaDelta)
			require.NoError(t, db.First(&user, user.Id).Error)
			require.NoError(t, db.First(&token, token.Id).Error)
			require.Equal(t, 20, user.Quota)
			require.Equal(t, 20, token.RemainQuota)
			var journal AgencyBillingJournal
			require.NoError(t, db.First(&journal).Error)
			require.Equal(t, int64(50), journal.SettlementCostQuota)
			require.Equal(t, int64(15), journal.CommissionAmountMicros)

			require.Equal(t, int64(40), task.BillingLogFacts()["billed_tokens"])
			require.Equal(t, "720p", task.BillingLogFacts()["usage_facts"].(map[string]any)["resolution"])
			replay, err := CompleteAgencyTaskWithUsage(&task, TaskStatusSuccess, 40, map[string]any{"resolution": "720p", "tokens": float64(40)})
			require.NoError(t, err)
			require.False(t, replay.Changed)
			_, err = CompleteAgencyTaskWithUsage(&task, TaskStatusSuccess, 55, map[string]any{"resolution": "720p", "tokens": float64(55)})
			require.ErrorIs(t, err, ErrAgencyChargeConflict)
			var operations int64
			require.NoError(t, db.Model(&AgencyBillingOperation{}).Where("operation = ? AND charge_id = ?", "finalize", journal.ChargeID).Count(&operations).Error)
			require.Equal(t, int64(1), operations)
		})
	}
}

func TestAgencyTieredTaskRequiresActualTokens(t *testing.T) {
	expr := `tier("base", u("tokens") / 4)`
	hash := billingexpr.ExprHashString(expr)
	db, task, user, token := agencySubmittedTaskFixture(t, AgencyTaskChargeBasis{Version: AgencyTaskChargeBasisVersion, Mode: "tiered_expr", ExpressionHash: hash, QuotaPerUnit: 10, OtherMultiplier: 1}, 100)
	snap := &billingexpr.BillingSnapshot{BillingMode: "tiered_expr", ModelName: "video", ExprString: expr, ExprHash: hash, ExprVersion: billingexpr.ExprVersion(expr), TaskUsageBilling: true, QuotaPerUnit: 10, GroupRatio: .8, UsageFacts: map[string]any{"tokens": 50}, EstimatedQuotaAfterGroup: 100}
	task.PrivateData.BillingContext.TieredSnapshot = snap
	require.NoError(t, db.Save(&task).Error)
	task.Status = TaskStatusSuccess
	for _, facts := range []map[string]any{nil, {"tokens": "50"}, {"tokens": -1.0}, {"tokens": 1.2}, {"tokens": 0.0}} {
		_, err := CompleteAgencyTaskWithUsage(&task, TaskStatusInProgress, 0, facts)
		require.ErrorIs(t, err, ErrAgencyTaskExpression)
	}
	require.NoError(t, db.First(&user, user.Id).Error)
	require.Zero(t, user.Quota)
	require.NoError(t, db.First(&token, token.Id).Error)
	require.Zero(t, token.RemainQuota)
	snap.ExprString = `tier("changed", u("tokens") * 0)`
	task.Status = TaskStatusInProgress
	require.NoError(t, db.Save(&task).Error)
	task.Status = TaskStatusSuccess
	_, err := CompleteAgencyTaskWithUsage(&task, TaskStatusInProgress, 40, nil)
	require.ErrorIs(t, err, ErrAgencyTaskExpression)
	task.Status = TaskStatusFailure
	_, err = CompleteAgencyTask(&task, TaskStatusInProgress, 0)
	require.NoError(t, err)
	require.NoError(t, db.First(&user, user.Id).Error)
	require.Equal(t, 100, user.Quota)
}

func TestAgencyTieredVideoActualResolutionAndBillableTokens(t *testing.T) {
	const expr = `u("resolution") == "1080p" ? tier("high", u("tokens") * 77/7.3/1000000) : tier("base", u("tokens") * 70/7.3/1000000)`
	hash := billingexpr.ExprHashString(expr)
	snap := &billingexpr.BillingSnapshot{BillingMode: "tiered_expr", ModelName: "video", TaskUsageBilling: true,
		ExprString: expr, ExprHash: hash, ExprVersion: billingexpr.ExprVersion(expr), QuotaPerUnit: 500000, GroupRatio: .82,
		EstimatedQuotaAfterGroup: 1681427, UsageFacts: map[string]any{"tokens": 388800, "resolution": "1080p", "video_input": "none"}}
	task := Task{Platform: "doubao", Quota: 1681427, PrivateData: TaskPrivateData{BillingContext: &TaskBillingContext{TieredSnapshot: snap}}}
	basis := AgencyTaskChargeBasis{Version: AgencyTaskChargeBasisVersion, Mode: "tiered_expr", ExpressionHash: hash, QuotaPerUnit: 500000, OtherMultiplier: 1}
	pricing := agencycontract.PricingSnapshot{OriginModelName: "video", SalesBPS: 8200, SettlementBPS: 7500, CommissionEligible: true}
	tokens := int64(173701)
	require.ErrorIs(t, resolveAgencyTaskExpression(&task, &basis, pricing, &tokens, nil), ErrAgencyTaskExpression)
	require.NoError(t, resolveAgencyTaskExpression(&task, &basis, pricing, &tokens, map[string]any{"tokens": 173700.0, "resolution": "720p"}))
	event, err := AgencyTaskFinalCharge(basis, pricing, tokens, false)
	require.NoError(t, err)
	require.EqualValues(t, 173700, tokens)
	require.EqualValues(t, 682903, event.ChargedTotalQuota)
	require.EqualValues(t, 624606, event.SettlementCostQuota)
	require.EqualValues(t, 58297, event.TheoreticalCommissionQuota)
	require.Equal(t, "base", snap.EstimatedTier)
	require.Equal(t, "none", snap.UsageFacts["video_input"])
	// The hierarchy contract applies the rate to the integer standard quota.
	pricing.Hierarchy = make([]agencycontract.PricingTierNode, 2)
	unrounded := 100.55
	basis.ExpressionQuota = &unrounded
	event, err = AgencyTaskFinalCharge(basis, pricing, tokens, false)
	require.NoError(t, err)
	require.EqualValues(t, 101, event.StandardQuota)
	require.EqualValues(t, 83, event.ChargedTotalQuota)
	require.EqualValues(t, 76, event.SettlementCostQuota)
}

func TestAgencyTieredRecoveryConfirmsOnlyVerifiedHold(t *testing.T) {
	for _, tc := range []struct {
		name, expr string
		wantErr    error
	}{
		{"missing-tokens", `tier("base",u("tokens")/4)`, ErrAgencyTaskExpression},
		{"different-price", `tier("base",u("seconds"))`, ErrAgencyChargeConflict},
		{"matching-duration", `tier("base",u("seconds")*1.25)`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, task, user, token := agencySubmittedTaskFixture(t, AgencyTaskChargeBasis{Version: AgencyTaskChargeBasisVersion, Mode: "tokens", QuotaPerUnit: 10, OtherMultiplier: 1}, 100)
			task.Status = TaskStatusSuccess
			bc := task.PrivateData.BillingContext
			bc.AgencyPricing.OriginModelName = "video"
			bc.TieredSnapshot = &billingexpr.BillingSnapshot{BillingMode: "tiered_expr", ModelName: "video", TaskUsageBilling: true,
				ExprString: tc.expr, ExprHash: billingexpr.ExprHashString(tc.expr), ExprVersion: billingexpr.ExprVersion(tc.expr), QuotaPerUnit: 10, GroupRatio: .8,
				EstimatedQuotaAfterGroup: 100, UsageFacts: map[string]any{"seconds": 10.0, "tokens": 50.0}}
			require.NoError(t, db.Save(&task).Error)
			require.NoError(t, MarkAgencyTaskReconcileRequired(&task, "final_usage_pending"))
			for range 2 {
				require.ErrorIs(t, SettleAgencyTaskAtChargedQuota(&task, 100), tc.wantErr)
			}
			var journal AgencyBillingJournal
			require.NoError(t, db.First(&journal).Error)
			if tc.wantErr != nil {
				require.Equal(t, "reconcile_required", journal.Status)
			} else {
				require.Equal(t, "finalized", journal.Status)
			}
			require.NoError(t, db.First(&user, user.Id).Error)
			require.Zero(t, user.Quota)
			require.NoError(t, db.First(&token, token.Id).Error)
			require.Zero(t, token.RemainQuota)
		})
	}
}
