package model

import (
	"errors"
	"strconv"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func agencySubmittedTaskFixture(t *testing.T, basis AgencyTaskChargeBasis, reserve int, databases ...*gorm.DB) (*gorm.DB, Task, User, Token) {
	t.Helper()
	var db *gorm.DB
	if len(databases) > 0 {
		db = databases[0]
	} else {
		db = agencyDialectDB(t, "sqlite")
		pool, err := db.DB()
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, pool.Close()) })
		require.NoError(t, db.AutoMigrate(&User{}, &Token{}, &Task{}, &TaskBillingReconciliation{}))
		require.NoError(t, MigrateAgency(db))
	}
	previous := DB
	DB = db
	t.Cleanup(func() { DB = previous })
	user := User{Username: "agency-task-customer", Password: "password", Role: common.RoleCommonUser,
		Status: common.UserStatusEnabled, BillingMode: AgencyDurableBillingMode, FundingVersion: 1, Quota: 100}
	require.NoError(t, db.Create(&user).Error)
	token := Token{UserId: user.Id, Key: "agency-task-token", Status: common.TokenStatusEnabled, RemainQuota: 100}
	require.NoError(t, db.Create(&token).Error)
	require.NoError(t, db.Create(&AgencyFundingAccount{UserID: int64(user.Id), Version: 1}).Error)
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		return RecordAgencyTopup(tx, int64(user.Id), "payment", "agency-task-payment", "payment_callback", 60, 40)
	}))
	pricing := &agencycontract.PricingSnapshot{AgencyID: 7, BindingID: 9, SalesBPS: 8000, SettlementBPS: 5000,
		CommissionEligible: true, CurrencyCode: "TOKENS", QuotaPerUnit: "1", ExchangeRate: "1"}
	const chargeID = "agency-submitted-task-charge"
	_, err := TryReserveAgencyWalletAndTokenWithSnapshot(user.Id, token.Id, reserve, token.Key, chargeID, int64(reserve), false, pricing)
	require.NoError(t, err)
	require.NoError(t, FreezeAgencyTaskChargeBasis(user.Id, chargeID, basis))
	require.NoError(t, BeginAgencyTaskSubmission(user.Id, chargeID, "agency-public-task", "request-hash", "/v1/videos"))
	require.NoError(t, RecordAgencyTaskSubmission(chargeID, "agency-public-task", "agency-provider-task"))
	task := Task{TaskID: "agency-public-task", UserId: user.Id, Status: TaskStatusInProgress, Progress: "50%", Quota: reserve,
		PrivateData: TaskPrivateData{TokenId: token.Id, BillingSource: TaskBillingSourceWallet, UpstreamTaskID: "agency-provider-task",
			BillingContext: &TaskBillingContext{AgencyChargeID: chargeID, AgencyPricing: pricing, ProviderBilling: basis.ProviderBilling}}}
	require.NoError(t, db.Create(&task).Error)
	return db, task, user, token
}

func TestAgencyTaskLifecycleAcrossDialects(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			connection := agencyDialectDB(t, dialect)
			if connection == nil {
				t.Skip("isolated external test database is not configured")
			}
			pool, err := connection.DB()
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, pool.Close()) })
			require.NoError(t, connection.AutoMigrate(&User{}, &Token{}, &Task{}, &TaskBillingReconciliation{}))
			require.NoError(t, MigrateAgency(connection))
			tx := connection.Begin()
			require.NoError(t, tx.Error)
			t.Cleanup(func() { require.NoError(t, tx.Rollback().Error) })
			db, task, user, token := agencySubmittedTaskFixture(t, AgencyTaskChargeBasis{Version: AgencyTaskChargeBasisVersion, ComponentBilling: true,
				Mode: "tokens", QuotaPerUnit: 10, ModelRatio: 1.25, OtherMultiplier: 2}, 100, tx)
			var journal AgencyBillingJournal
			require.NoError(t, db.Where("charge_id = ?", task.PrivateData.BillingContext.AgencyChargeID).First(&journal).Error)
			assert.Equal(t, "submitted", journal.Status)
			var finalized int64
			require.NoError(t, db.Model(&AgencyBillingOutbox{}).Where("user_id = ? AND event_kind = ?", user.Id, "agency.billing_finalized").Count(&finalized).Error)
			assert.Zero(t, finalized, "acceptance must not create commission")
			task.Status, task.Progress, task.PrivateData.ResultURL = TaskStatusSuccess, "100%", "https://example.test/video.mp4"
			result, err := CompleteAgencyTask(&task, TaskStatusInProgress, 40)
			require.NoError(t, err)
			assert.True(t, result.Changed)
			assert.True(t, result.FinancialFinal)
			assert.Equal(t, -20, result.QuotaDelta)
			require.NoError(t, db.First(&user, user.Id).Error)
			require.NoError(t, db.First(&token, token.Id).Error)
			require.NoError(t, db.First(&journal, journal.ID).Error)
			assert.Equal(t, 20, user.Quota)
			assert.Equal(t, 20, token.RemainQuota)
			assert.Equal(t, 80, token.UsedQuota)
			assert.Equal(t, "finalized", journal.Status)
			assert.Equal(t, int64(80), journal.ChargedTotalQuota)
			assert.Equal(t, int64(50), journal.SettlementCostQuota)
			assert.Equal(t, int64(15), journal.CommissionAmountMicros, "bonus quota is consumed first, leaving 40 paid quota of the final 80; Round(30*40/80)=15")
			var outbox AgencyBillingOutbox
			require.NoError(t, db.Where("event_id = ?", task.PrivateData.BillingContext.AgencyBillingEventID).First(&outbox).Error)
			var event agencycontract.BillingEvent
			require.NoError(t, common.UnmarshalJsonStr(outbox.Payload, &event))
			assert.Equal(t, agencycontract.ComponentSchemaVersion, event.SchemaVersion)
			assert.True(t, event.FinancialFinal)
			require.Len(t, event.Components, 1)
			assert.Equal(t, int64(100), event.StandardQuota)
			replay, err := CompleteAgencyTask(&task, TaskStatusInProgress, 40)
			require.NoError(t, err)
			assert.False(t, replay.Changed)
			_, err = CompleteAgencyTask(&task, TaskStatusSuccess, 50)
			assert.ErrorIs(t, err, ErrAgencyChargeConflict)
			contradictory := task
			contradictory.Status = TaskStatusFailure
			_, err = CompleteAgencyTask(&contradictory, TaskStatusInProgress, 0)
			assert.ErrorIs(t, err, ErrAgencyChargeConflict)
			require.NoError(t, db.Model(&AgencyBillingOutbox{}).Where("user_id = ? AND event_kind = ?", user.Id, "agency.billing_finalized").Count(&finalized).Error)
			assert.Equal(t, int64(1), finalized)
		})
	}
}

func TestAgencyTaskFixedAndFreeChargesFinalizeWithZeroDelta(t *testing.T) {
	for _, test := range []struct {
		name    string
		price   float64
		reserve int
	}{{"fixed", 12.5, 100}, {"free", 0, 0}} {
		t.Run(test.name, func(t *testing.T) {
			db, task, _, _ := agencySubmittedTaskFixture(t, AgencyTaskChargeBasis{Version: AgencyTaskChargeBasisVersion,
				Mode: "fixed", QuotaPerUnit: 10, ModelPrice: test.price, OtherMultiplier: 1}, test.reserve)
			task.Status = TaskStatusSuccess
			result, err := CompleteAgencyTask(&task, TaskStatusInProgress, 0)
			require.NoError(t, err)
			assert.True(t, result.Changed)
			assert.True(t, result.FinancialFinal)
			assert.Zero(t, result.QuotaDelta)
			var journal AgencyBillingJournal
			require.NoError(t, db.Where("charge_id = ?", task.PrivateData.BillingContext.AgencyChargeID).First(&journal).Error)
			assert.Equal(t, "finalized", journal.Status)
			assert.Equal(t, int64(test.reserve), journal.ChargedTotalQuota)
			assert.NotEmpty(t, task.PrivateData.BillingContext.AgencyBillingEventID)
		})
	}
}

func TestAgencyTaskConfirmedFailureCancelsOnce(t *testing.T) {
	db, task, user, token := agencySubmittedTaskFixture(t, AgencyTaskChargeBasis{Version: AgencyTaskChargeBasisVersion,
		Mode: "fixed", QuotaPerUnit: 10, ModelPrice: 12.5, OtherMultiplier: 1}, 100)
	task.Status, task.FailReason = TaskStatusFailure, "provider confirmed generation failure"
	result, err := CompleteAgencyTask(&task, TaskStatusInProgress, 0)
	require.NoError(t, err)
	assert.True(t, result.Changed)
	assert.Equal(t, -100, result.QuotaDelta)
	replay, err := CompleteAgencyTask(&task, TaskStatusInProgress, 0)
	require.NoError(t, err)
	assert.False(t, replay.Changed)
	require.NoError(t, db.First(&user, user.Id).Error)
	require.NoError(t, db.First(&token, token.Id).Error)
	assert.Equal(t, 100, user.Quota)
	assert.Equal(t, 100, token.RemainQuota)
	assert.Zero(t, token.UsedQuota)
	var journal AgencyBillingJournal
	require.NoError(t, db.Where("charge_id = ?", task.PrivateData.BillingContext.AgencyChargeID).First(&journal).Error)
	assert.Equal(t, "cancelled", journal.Status)
	assert.Zero(t, journal.CommissionAmountMicros)
	assert.Zero(t, journal.ChargedTotalQuota)
}

func TestAgencyTaskConfirmedFailureRestoresWalletAfterTokenDeletion(t *testing.T) {
	db, task, user, token := agencySubmittedTaskFixture(t, AgencyTaskChargeBasis{Version: AgencyTaskChargeBasisVersion,
		Mode: "fixed", QuotaPerUnit: 10, ModelPrice: 12.5, OtherMultiplier: 1}, 100)
	require.NoError(t, db.Delete(&token).Error)
	task.Status, task.FailReason = TaskStatusFailure, "provider confirmed failure after token deletion"
	result, err := CompleteAgencyTask(&task, TaskStatusInProgress, 0)
	require.NoError(t, err)
	assert.True(t, result.FinancialFinal)
	assert.Equal(t, -100, result.QuotaDelta)
	require.NoError(t, db.First(&user, user.Id).Error)
	assert.Equal(t, 100, user.Quota)
	var deleted Token
	require.NoError(t, db.Unscoped().First(&deleted, token.Id).Error)
	assert.True(t, deleted.DeletedAt.Valid)
	assert.Equal(t, 100, deleted.UsedQuota, "the historical deleted token remains unchanged")
	var journal AgencyBillingJournal
	require.NoError(t, db.Where("charge_id = ?", task.PrivateData.BillingContext.AgencyChargeID).First(&journal).Error)
	assert.Equal(t, "cancelled", journal.Status)
	require.NotNil(t, journal.TokenID)
	assert.Equal(t, int64(token.Id), *journal.TokenID)
	var lots []AgencyFundingLot
	require.NoError(t, db.Where("user_id = ?", user.Id).Find(&lots).Error)
	require.Len(t, lots, 1)
	assert.Equal(t, int64(60), lots[0].PaidAvailable)
	assert.Equal(t, int64(40), lots[0].BonusAvailable)
}

func TestAgencyTaskFreezesEventSchemaAcrossRolloutSwitch(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(strconv.FormatBool(enabled), func(t *testing.T) {
			db, task, _, _ := agencySubmittedTaskFixture(t, AgencyTaskChargeBasis{Version: AgencyTaskChargeBasisVersion,
				ComponentBilling: enabled, Mode: "fixed", QuotaPerUnit: 10, ModelPrice: 12.5, OtherMultiplier: 1}, 100)
			t.Setenv("AGENCY_COMPONENT_BILLING_ENABLED", strconv.FormatBool(!enabled))
			task.Status = TaskStatusSuccess
			_, err := CompleteAgencyTask(&task, TaskStatusInProgress, 0)
			require.NoError(t, err)
			var outbox AgencyBillingOutbox
			require.NoError(t, db.Where("event_id = ?", task.PrivateData.BillingContext.AgencyBillingEventID).First(&outbox).Error)
			var event agencycontract.BillingEvent
			require.NoError(t, common.UnmarshalJsonStr(outbox.Payload, &event))
			if enabled {
				assert.Equal(t, agencycontract.ComponentSchemaVersion, event.SchemaVersion)
				assert.Len(t, event.Components, 1)
			} else {
				assert.Equal(t, agencycontract.SchemaVersion, event.SchemaVersion)
				assert.Empty(t, event.Components)
			}
		})
	}
}

func TestAgencyTaskFinalizationFailureRollsBackTaskAndAllMoney(t *testing.T) {
	db, task, user, token := agencySubmittedTaskFixture(t, AgencyTaskChargeBasis{Version: AgencyTaskChargeBasisVersion,
		Mode: "tokens", QuotaPerUnit: 10, ModelRatio: 1.25, OtherMultiplier: 2}, 100)
	failure := errors.New("injected final outbox failure")
	const callback = "agency_test:task_terminal_outbox_failure"
	require.NoError(t, db.Callback().Create().Before("gorm:create").Register(callback, func(tx *gorm.DB) {
		if tx.Statement.Table == (AgencyBillingOutbox{}).TableName() {
			tx.AddError(failure)
		}
	}))
	t.Cleanup(func() { require.NoError(t, db.Callback().Create().Remove(callback)) })
	task.Status = TaskStatusSuccess
	_, err := CompleteAgencyTask(&task, TaskStatusInProgress, 40)
	require.ErrorIs(t, err, failure)
	var persisted Task
	var journal AgencyBillingJournal
	require.NoError(t, db.First(&persisted, task.ID).Error)
	require.NoError(t, db.First(&user, user.Id).Error)
	require.NoError(t, db.First(&token, token.Id).Error)
	require.NoError(t, db.Where("charge_id = ?", task.PrivateData.BillingContext.AgencyChargeID).First(&journal).Error)
	assert.Equal(t, TaskStatus(TaskStatusInProgress), persisted.Status)
	assert.Equal(t, 100, persisted.Quota)
	assert.Zero(t, user.Quota)
	assert.Equal(t, 100, token.UsedQuota)
	assert.Equal(t, "submitted", journal.Status)
	var components int64
	require.NoError(t, db.Model(&AgencyChargeComponent{}).Where("charge_id = ?", journal.ChargeID).Count(&components).Error)
	assert.Zero(t, components)
	require.NoError(t, db.Callback().Create().Remove(callback))
	result, err := CompleteAgencyTask(&task, TaskStatusInProgress, 40)
	require.NoError(t, err)
	assert.True(t, result.FinancialFinal)
}

func TestAgencyTaskProviderBillFinalizesFromFrozenBasis(t *testing.T) {
	provider := &TaskProviderBillingSnapshot{Provider: TaskBillingProviderSeedanceDomestic, Currency: "CNY",
		UnitPricePerMillionTokens: "2.5", CNYPerUSD: "5", GroupRatio: 0.8, AsyncReconciliationRequired: true}
	db, task, user, token := agencySubmittedTaskFixture(t, AgencyTaskChargeBasis{Version: AgencyTaskChargeBasisVersion,
		Mode: "cny_tokens", QuotaPerUnit: 1_000_000, OtherMultiplier: 1, ProviderBilling: provider}, 100)
	task.Status = TaskStatusSuccess
	accepted, err := CompleteAgencyTask(&task, TaskStatusInProgress, 0)
	require.NoError(t, err)
	assert.True(t, accepted.BillingPending)
	assert.False(t, accepted.FinancialFinal)
	var journal AgencyBillingJournal
	require.NoError(t, db.Where("charge_id = ?", task.PrivateData.BillingContext.AgencyChargeID).First(&journal).Error)
	assert.Equal(t, "submitted", journal.Status)
	var receipt TaskBillingReconciliation
	require.NoError(t, db.Where("task_id = ?", task.ID).First(&receipt).Error)
	claimed, err := ClaimTaskBillingReconciliation(receipt.ID)
	require.NoError(t, err)
	require.True(t, claimed)
	// A mutable resolver estimate is not allowed to replace the frozen units.
	input := TaskBillingReconciliationSettlement{ActualQuota: 777, TotalTokens: 200, SupplierAmountPaid: "0.0005"}
	settled, err := SettleTaskBillingReconciliation(receipt.ID, input)
	require.NoError(t, err)
	assert.True(t, settled.Applied)
	assert.Equal(t, -20, settled.QuotaDelta)
	assert.Equal(t, 80, settled.Task.Quota)
	replay, err := SettleTaskBillingReconciliation(receipt.ID, input)
	require.NoError(t, err)
	assert.False(t, replay.Applied)
	require.NoError(t, db.First(&user, user.Id).Error)
	require.NoError(t, db.First(&token, token.Id).Error)
	require.NoError(t, db.First(&journal, journal.ID).Error)
	require.NoError(t, db.First(&receipt, receipt.ID).Error)
	assert.Equal(t, 20, user.Quota)
	assert.Equal(t, 20, token.RemainQuota)
	assert.Equal(t, "finalized", journal.Status)
	assert.Equal(t, int64(50), journal.SettlementCostQuota)
	assert.Equal(t, int64(15), journal.CommissionAmountMicros)
	assert.Equal(t, 80, receipt.ActualQuota)
	assert.Equal(t, TaskBillingReconciliationSettled, receipt.Status)
	statusReplay, err := CompleteAgencyTask(&task, TaskStatusSuccess, 0)
	require.NoError(t, err)
	assert.False(t, statusReplay.Changed)
	assert.True(t, statusReplay.FinancialFinal)
	_, err = CompleteAgencyTask(&task, TaskStatusSuccess, 201)
	assert.ErrorIs(t, err, ErrAgencyChargeConflict)
}

func TestAgencyTaskProviderBillCanRoundToZero(t *testing.T) {
	provider := &TaskProviderBillingSnapshot{Provider: TaskBillingProviderSeedanceDomestic, Currency: "CNY",
		UnitPricePerMillionTokens: "2.5", CNYPerUSD: "5", GroupRatio: 0.8, AsyncReconciliationRequired: true}
	db, task, user, token := agencySubmittedTaskFixture(t, AgencyTaskChargeBasis{Version: AgencyTaskChargeBasisVersion,
		ComponentBilling: true, Mode: "cny_tokens", QuotaPerUnit: 1, OtherMultiplier: 1, ProviderBilling: provider}, 100)
	task.Status = TaskStatusSuccess
	_, err := CompleteAgencyTask(&task, TaskStatusInProgress, 0)
	require.NoError(t, err)
	var receipt TaskBillingReconciliation
	require.NoError(t, db.Where("task_id = ?", task.ID).First(&receipt).Error)
	claimed, err := ClaimTaskBillingReconciliation(receipt.ID)
	require.NoError(t, err)
	require.True(t, claimed)
	result, err := SettleTaskBillingReconciliation(receipt.ID, TaskBillingReconciliationSettlement{
		ActualQuota: 0, TotalTokens: 200, SupplierAmountPaid: "0.0005"})
	require.NoError(t, err)
	assert.True(t, result.Applied)
	assert.Equal(t, -100, result.QuotaDelta)
	assert.Zero(t, result.Task.Quota)
	require.NoError(t, db.First(&user, user.Id).Error)
	require.NoError(t, db.First(&token, token.Id).Error)
	require.NoError(t, db.First(&receipt, receipt.ID).Error)
	assert.Equal(t, 100, user.Quota)
	assert.Equal(t, 100, token.RemainQuota)
	assert.Equal(t, TaskBillingReconciliationSettled, receipt.Status)
	var journal AgencyBillingJournal
	require.NoError(t, db.Where("charge_id = ?", task.PrivateData.BillingContext.AgencyChargeID).First(&journal).Error)
	assert.Equal(t, "finalized", journal.Status)
	assert.Zero(t, journal.ChargedTotalQuota)
	assert.Zero(t, journal.CommissionAmountMicros)
}

func TestAgencyTaskFixedChargeKeepsIntermediateRounding(t *testing.T) {
	basis := AgencyTaskChargeBasis{Version: AgencyTaskChargeBasisVersion, ComponentBilling: true,
		Mode: "fixed", QuotaPerUnit: 10, ModelPrice: 0.19, OtherMultiplier: 3}
	event, err := AgencyTaskFinalCharge(basis, agencycontract.PricingSnapshot{
		SalesBPS: 8000, SettlementBPS: 5000, CommissionEligible: true}, 0, false)
	require.NoError(t, err)
	assert.Equal(t, int64(3), event.StandardQuota)
	assert.Equal(t, int64(3), event.ChargedTotalQuota)
	assert.Zero(t, event.SettlementCostQuota, "cost truncates 0.19 * 10 * 0.5 before applying multiplier 3")
	assert.Equal(t, int64(3), event.TheoreticalCommissionQuota)
}

func TestAgencyTaskChargedQuotaUsesFrozenStandardQuotaForTieredTask(t *testing.T) {
	pricing := agencycontract.PricingSnapshot{
		SalesBPS: 3000, SettlementBPS: 3000, CommissionEligible: true,
		Hierarchy: []agencycontract.PricingTierNode{
			{AgencyID: 1, Depth: 0, CostBPS: 2000},
			{AgencyID: 2, Depth: 1, CostBPS: 2500, SalesBPS: common.GetPointer(3000)},
		},
	}
	event, err := agencyTaskChargedQuotaEvent(&TaskBillingContext{AgencyStandardQuota: 869863}, pricing, 260959)
	require.NoError(t, err)
	assert.Equal(t, int64(869863), event.StandardQuota)
	assert.Equal(t, int64(260959), event.ChargedTotalQuota)
	assert.Equal(t, int64(260959), event.SettlementCostQuota)
	assert.Zero(t, event.TheoreticalCommissionQuota)
}

func TestAgencyTaskMissingUsageRemainsUnfinalized(t *testing.T) {
	db, task, user, token := agencySubmittedTaskFixture(t, AgencyTaskChargeBasis{Version: AgencyTaskChargeBasisVersion,
		Mode: "tokens", QuotaPerUnit: 10, ModelRatio: 1.25, OtherMultiplier: 2}, 100)
	task.Status = TaskStatusSuccess
	_, err := CompleteAgencyTask(&task, TaskStatusInProgress, 0)
	require.ErrorIs(t, err, ErrAgencyTaskUsagePending)
	require.NoError(t, MarkAgencyTaskReconcileRequired(&task, "final_usage_pending"))
	var persisted Task
	var journal AgencyBillingJournal
	require.NoError(t, db.First(&persisted, task.ID).Error)
	require.NoError(t, db.Where("charge_id = ?", task.PrivateData.BillingContext.AgencyChargeID).First(&journal).Error)
	require.NoError(t, db.First(&user, user.Id).Error)
	require.NoError(t, db.First(&token, token.Id).Error)
	assert.Equal(t, TaskStatus(TaskStatusInProgress), persisted.Status)
	assert.Equal(t, "reconcile_required", journal.Status)
	assert.Equal(t, "final_usage_pending", journal.LastError)
	assert.Zero(t, user.Quota)
	assert.Equal(t, 100, token.UsedQuota)
	result, err := CompleteAgencyTask(&task, TaskStatusInProgress, 40)
	require.NoError(t, err)
	assert.True(t, result.FinancialFinal, "later authoritative usage can resolve the retained reservation")
}

// A charge finalized by the pre-fix backfill carries a receipt without the
// operation identity the agency hub verifies, which left its delivery in a
// permanent retry loop and projected its usage fact at the repair time
// instead of the call time. Re-settling through the canonical writer must
// replace that receipt, keep the charge time and move no money.
func TestSettleAgencyTaskAtChargedQuotaRepairsLegacyFinalizeReceipt(t *testing.T) {
	basis := AgencyTaskChargeBasis{Version: AgencyTaskChargeBasisVersion, Mode: "cny_tokens", QuotaPerUnit: 500000,
		OtherMultiplier: 1, ProviderBilling: &TaskProviderBillingSnapshot{Provider: "openai_seedance", Currency: "CNY",
			UnitPricePerMillionTokens: "6.3", CNYPerUSD: "7.2", EstimatedTokens: 108680, AsyncReconciliationRequired: true}}
	db, task, user, _ := agencySubmittedTaskFixture(t, basis, 100)
	chargeID := task.PrivateData.BillingContext.AgencyChargeID
	var journal AgencyBillingJournal
	require.NoError(t, db.Where("charge_id = ?", chargeID).First(&journal).Error)
	require.NoError(t, db.First(&user, user.Id).Error)
	quotaBefore := user.Quota

	const legacyEventID = "agency-task-final-legacy-receipt"
	legacyPayload, err := common.Marshal(agencycontract.BillingEvent{SchemaVersion: agencycontract.SchemaVersion,
		EventID: legacyEventID, EventType: "agency.billing_finalized", FinancialChargeID: chargeID,
		UserID: int64(user.Id), BusinessStatus: "success", BillingStatus: "finalized", FinancialFinal: true})
	require.NoError(t, err)
	require.NoError(t, db.Create(&AgencyBillingOperation{ChargeID: chargeID, SegmentNo: 0, Revision: 1,
		Operation: "finalize", InputHash: "legacy", CommittedResult: string(legacyPayload), EventCount: 1,
		CreatedAtMS: journal.CreatedAtMS}).Error)
	require.NoError(t, db.Model(&AgencyBillingJournal{}).Where("id = ?", journal.ID).
		Updates(map[string]any{"status": "finalized", "business_status": "success", "delivery_status": "pending"}).Error)
	require.NoError(t, db.Create(&AgencyUsageFact{EventID: legacyEventID, ComponentID: "task",
		FinancialChargeID: chargeID, UserID: int64(user.Id), OriginModelName: "doubao-seedance-2-0-260128",
		ModelKey: "doubao-seedance-2-0-260128", BusinessStatus: "success",
		OccurredAtMS: journal.CreatedAtMS + 3_600_000}).Error)
	require.NoError(t, db.Create(&AgencyBillingOutbox{EventID: legacyEventID, OperationID: "agency-task-finalize-" + legacyEventID,
		EventCount: 1, EventKind: "agency.billing_finalized", UserID: int64(user.Id), Payload: string(legacyPayload),
		PayloadHash: "legacy", SchemaVersion: agencycontract.SchemaVersion, CreatedAtMS: journal.CreatedAtMS}).Error)
	require.NoError(t, db.Create(&AgencyEventDelivery{EventID: legacyEventID, Status: "retry", CreatedAt: 1}).Error)

	task.Status = TaskStatusSuccess
	task.PrivateData.BillingContext.AgencyPricing.OriginModelName = "doubao-seedance-2-0-260128"
	require.NoError(t, db.Model(&Task{}).Where("id = ?", task.ID).Update("status", TaskStatusSuccess).Error)
	require.NoError(t, SettleAgencyTaskAtChargedQuota(&task, int64(task.Quota)))

	// The canonical receipt carries the identity the hub verifies, at the
	// revision after the reservation instead of colliding with it.
	var receipts []AgencyBillingOperation
	require.NoError(t, db.Where("charge_id = ? AND operation = ?", chargeID, "finalize").Order("id").Find(&receipts).Error)
	require.Len(t, receipts, 1)
	assert.Equal(t, int64(2), receipts[0].Revision)
	assert.NotEmpty(t, receipts[0].OperationID)
	assert.Greater(t, receipts[0].MoneySeq, int64(0))

	// Legacy delivery artifacts are gone, so the stuck retry loop ends.
	for _, target := range []any{&AgencyUsageFact{}, &AgencyBillingOutbox{}, &AgencyEventDelivery{}} {
		var count int64
		require.NoError(t, db.Model(target).Where("event_id = ?", legacyEventID).Count(&count).Error)
		assert.Zero(t, count)
	}

	// The replacement event keeps the charge time, which is what the agency
	// center shows next to the platform consumption log.
	var outbox AgencyBillingOutbox
	require.NoError(t, db.Where("operation_id = ?", receipts[0].OperationID).First(&outbox).Error)
	assert.Equal(t, journal.CreatedAtMS, outbox.CreatedAtMS)
	var settled AgencyBillingJournal
	require.NoError(t, db.First(&settled, journal.ID).Error)
	assert.Equal(t, "finalized", settled.Status)
	assert.Equal(t, "success", settled.BusinessStatus)

	// Re-settling at the already charged quota must not move money, and a
	// second attempt stays inert.
	require.NoError(t, db.First(&user, user.Id).Error)
	assert.Equal(t, quotaBefore, user.Quota)
	require.NoError(t, SettleAgencyTaskAtChargedQuota(&task, int64(task.Quota)))
	var finalizeCount int64
	require.NoError(t, db.Model(&AgencyBillingOperation{}).Where("charge_id = ? AND operation = ?", chargeID, "finalize").Count(&finalizeCount).Error)
	assert.Equal(t, int64(1), finalizeCount)
}
func TestAgencyTaskPerRequestProviderBillFinalizesWithoutUsageTokens(t *testing.T) {
	provider := &TaskProviderBillingSnapshot{Provider: TaskBillingProviderSeedanceDomestic, Currency: "CNY", BillingUnit: "request", UnitPricePerRequest: "23", CNYPerUSD: "1", GroupRatio: 1}
	basis := AgencyTaskChargeBasis{Version: AgencyTaskChargeBasisVersion, Mode: "cny_request", QuotaPerUnit: 1, OtherMultiplier: 1, ProviderBilling: provider}
	db, task, user, token := agencySubmittedTaskFixture(t, basis, 100)
	task.Status = TaskStatusSuccess
	result, err := CompleteAgencyTask(&task, TaskStatusInProgress, 0)
	require.NoError(t, err)
	assert.True(t, result.Changed)
	assert.True(t, result.FinancialFinal)
	assert.Equal(t, -82, result.QuotaDelta)
	assert.Equal(t, 18, result.Task.Quota)
	require.NoError(t, db.First(&user, user.Id).Error)
	require.NoError(t, db.First(&token, token.Id).Error)
	assert.Equal(t, 82, user.Quota)
	assert.Equal(t, 82, token.RemainQuota)
	var journal AgencyBillingJournal
	require.NoError(t, db.Where("charge_id = ?", task.PrivateData.BillingContext.AgencyChargeID).First(&journal).Error)
	assert.Equal(t, "finalized", journal.Status)
	assert.Equal(t, int64(18), journal.ChargedTotalQuota)
	var operation AgencyBillingOperation
	require.NoError(t, db.Where("charge_id = ? AND operation = ?", task.PrivateData.BillingContext.AgencyChargeID, "finalize").First(&operation).Error)
	var event agencycontract.BillingEvent
	require.NoError(t, common.Unmarshal([]byte(operation.CommittedResult), &event))
	assert.Equal(t, int64(23), event.StandardQuota)
	assert.Equal(t, int64(18), event.ChargedTotalQuota)
	assert.True(t, event.FinancialFinal)
}

func TestAgencyTaskPerRequestProviderBillMatchesProductionPricing(t *testing.T) {
	provider := &TaskProviderBillingSnapshot{
		Provider:            "openai_seedance",
		Currency:            "CNY",
		BillingUnit:         "request",
		UnitPricePerRequest: "23",
		CNYPerUSD:           "7.3",
		GroupRatio:          0.9,
	}
	basis := AgencyTaskChargeBasis{
		Version:         AgencyTaskChargeBasisVersion,
		Mode:            "cny_request",
		QuotaPerUnit:    500000,
		OtherMultiplier: 1,
		ProviderBilling: provider,
	}
	pricing := agencycontract.PricingSnapshot{
		SalesBPS:           9000,
		SettlementBPS:      8800,
		CommissionEligible: true,
	}

	event, err := AgencyTaskFinalCharge(basis, pricing, 40594, false)
	require.NoError(t, err)
	assert.Equal(t, int64(1575342), event.StandardQuota)
	assert.Equal(t, int64(1417808), event.ChargedTotalQuota)
	assert.Equal(t, int64(1386301), event.SettlementCostQuota)
	assert.Equal(t, int64(31507), event.TheoreticalCommissionQuota)
	assert.True(t, event.FinancialFinal)
}

func TestUnconfirmedSubmissionCannotCollectDebt(t *testing.T) {
	for _, engine := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(engine, func(t *testing.T) {
			db := agencyDialectDB(t, engine)
			if db == nil {
				t.Skip("isolated database not configured")
			}
			pool, err := db.DB()
			require.NoError(t, err)
			defer pool.Close()
			require.NoError(t, db.AutoMigrate(&User{}, &Token{}, &Task{}, &UpstreamLogReference{}, &UpstreamEventOutbox{}, &OpsRequestEvent{}))
			require.NoError(t, MigrateAgency(db))
			tx := db.Begin()
			require.NoError(t, tx.Error)
			defer tx.Rollback()
			prev := DB
			DB = tx
			defer func() { DB = prev }()
			u := User{Username: "held-credit", Password: "fixture", BillingMode: AgencyDurableBillingMode, FundingVersion: 1, Quota: 100}
			require.NoError(t, tx.Create(&u).Error)
			uid := int64(u.Id)
			tk := Token{UserId: u.Id, Key: "held-credit", RemainQuota: 100}
			require.NoError(t, tx.Create(&tk).Error)
			require.NoError(t, tx.Create(&AgencyFundingAccount{UserID: uid, Version: 1}).Error)
			for _, charge := range []string{"unknown", "delivered"} {
				snap := agencycontract.PricingSnapshot{AgencyID: 7, BindingID: 9, OriginModelName: "video", CurrencyCode: "CNY", QuotaPerUnit: "500000", ExchangeRate: "7.3", SettlementBPS: 5000, SalesBPS: 8000}
				_, err = TryReserveAgencyWalletAndTokenWithSnapshot(u.Id, tk.Id, 40, tk.Key, charge, 40, false, &snap)
				require.NoError(t, err)
				if charge == "delivered" {
					_, err = AgencyCommitWalletCharge(agencycontract.BillingEvent{UserID: uid, FinancialChargeID: charge, BusinessStatus: "success", ChargedTotalQuota: 40}, tk.Key)
					require.NoError(t, err)
					continue
				}
				require.NoError(t, FreezeAgencyTaskChargeBasis(u.Id, charge, AgencyTaskChargeBasis{Version: AgencyTaskChargeBasisVersion, Mode: "tokens", QuotaPerUnit: 1, ModelRatio: 1, OtherMultiplier: 1}))
				require.NoError(t, BeginAgencyTaskSubmission(u.Id, charge, "held-public", "body-hash", "/v1/videos"))
				require.NoError(t, ResolveAgencyTaskSubmissionFailure(charge, false, "upstream_status_unknown"))
			}
			o, err := GetAgencyCreditOverview(uid)
			require.NoError(t, err)
			assert.Equal(t, int64(40), o.UsedQuota)
			assert.Equal(t, int64(40), o.PendingQuota)
			require.ErrorIs(t, SettleAgencyCreditDebtTx(tx, uid, 41, "too-much"), ErrAgencyCreditSettlementExceedsDebt)
			require.NoError(t, SettleAgencyCreditDebtTx(tx, uid, 10, "approved"))
			require.NoError(t, RecordAgencyTopup(tx, uid, "payment", "later-payment", "payment_callback", 50, 0))
			var a AgencyFundingAccount
			require.NoError(t, tx.Where("user_id=?", uid).Take(&a).Error)
			assert.Equal(t, int64(40), a.DebtQuota)
			assert.Equal(t, int64(20), a.PaidAvailable)
			var debts []AgencyFundingDebt
			require.NoError(t, tx.Where("user_id=?", uid).Order("id").Find(&debts).Error)
			require.Len(t, debts, 2)
			assert.Equal(t, int64(40), debts[0].OutstandingQuota)
			assert.Zero(t, debts[1].OutstandingQuota)
			checks, err := CheckPendingAgencySubmissions(tx, 0, 1<<62)
			require.NoError(t, err)
			require.Len(t, checks, 1)
			assert.False(t, checks[0].HasReceipt)
			d := AgencySubmissionDecision{AttemptID: checks[0].AttemptID, UserID: uid, ChargeID: "unknown", ReserveQuota: 40, EvidenceSHA256: "8b54f645ea0564ba280478d8e61cb9db06585d465c86cb5293af9479873c5ce0", Reviewer: "operator", NotCharged: true}
			_, _, err = ReviewAgencySubmissionTx(tx, d, "")
			require.ErrorIs(t, err, ErrAgencyChargeConflict)
			require.NoError(t, tx.SavePoint("before_absorb").Error)
			writeoff := d
			writeoff.AssumeRiskJournalID = checks[0].JournalID
			writeoff.NotCharged = false
			_, _, err = ReviewAgencySubmissionTx(tx, writeoff, "")
			require.ErrorIs(t, err, ErrAgencyChargeConflict)
			require.NoError(t, tx.Create(&OpsRequestEvent{RequestID: d.ChargeID, UserID: u.Id, TokenID: tk.Id, TaskID: "held-public", ChannelID: 40, ModelName: "video", StatusCode: 500, ErrorCode: "fail_to_fetch_task"}).Error)
			hash, _, err := ReviewAgencySubmissionTx(tx, writeoff, "")
			require.NoError(t, err)
			changed := writeoff
			changed.Reviewer = "other"
			_, _, err = ReviewAgencySubmissionTx(tx, changed, hash)
			require.ErrorIs(t, err, ErrAgencyChargeConflict)
			require.NoError(t, tx.SavePoint("before_repay").Error)
			require.NoError(t, tx.Model(&debts[0]).Update("outstanding_quota", 39).Error)
			_, _, err = ReviewAgencySubmissionTx(tx, writeoff, hash)
			require.ErrorIs(t, err, ErrAgencyChargeConflict)
			require.NoError(t, tx.RollbackTo("before_repay").Error)
			_, _, err = ReviewAgencySubmissionTx(tx, writeoff, hash)
			require.NoError(t, err)
			_, _, err = ReviewAgencySubmissionTx(tx, writeoff, hash)
			require.ErrorIs(t, err, ErrAgencyChargeConflict)
			var after AgencyFundingAccount
			require.NoError(t, tx.Where("user_id=?", uid).Take(&after).Error)
			require.Zero(t, after.DebtQuota)
			require.Equal(t, a.PaidAvailable, after.PaidAvailable)
			require.NoError(t, tx.RollbackTo("before_absorb").Error)
			d.NotGenerated = true
			preview, _, err := ReviewAgencySubmissionTx(tx, d, "")
			require.NoError(t, err)
			require.Len(t, preview, 64)
			_, _, err = ReviewAgencySubmissionTx(tx, d, "stale")
			require.ErrorIs(t, err, ErrAgencyChargeConflict)
			require.NoError(t, tx.SavePoint("before_review").Error)
			require.NoError(t, tx.Create(&UpstreamEventOutbox{RequestID: "unknown", UpstreamTaskID: "accepted"}).Error)
			_, _, err = ReviewAgencySubmissionTx(tx, d, preview)
			require.ErrorIs(t, err, ErrAgencyChargeConflict)
			require.NoError(t, tx.RollbackTo("before_review").Error)
			_, _, err = ReviewAgencySubmissionTx(tx, d, preview)
			require.NoError(t, err)
			_, _, err = ReviewAgencySubmissionTx(tx, d, preview)
			require.ErrorIs(t, err, ErrAgencyChargeConflict)
			require.NoError(t, tx.Where("user_id=?", uid).Take(&a).Error)
			assert.Zero(t, a.DebtQuota)
			assert.Equal(t, int64(20), a.PaidAvailable)
			require.NoError(t, tx.First(&tk, tk.Id).Error)
			assert.Equal(t, 60, tk.RemainQuota)
			// A separate non-expiring grant must return to its original lot, never to paid funds.
			require.NoError(t, RecordAgencyTopup(tx, uid, "payment", "bonus-only", "payment_callback", 0, 50))
			snap := agencycontract.PricingSnapshot{AgencyID: 7, BindingID: 9, OriginModelName: "video", CurrencyCode: "CNY", QuotaPerUnit: "500000", ExchangeRate: "7.3", SettlementBPS: 5000, SalesBPS: 8000}
			_, err = TryReserveAgencyWalletAndTokenWithSnapshot(u.Id, tk.Id, 40, tk.Key, "bonus-hold", 40, false, &snap)
			require.NoError(t, err)
			require.NoError(t, FreezeAgencyTaskChargeBasis(u.Id, "bonus-hold", AgencyTaskChargeBasis{Version: AgencyTaskChargeBasisVersion, Mode: "tokens", QuotaPerUnit: 1, ModelRatio: 1, OtherMultiplier: 1}))
			require.NoError(t, BeginAgencyTaskSubmission(u.Id, "bonus-hold", "bonus-public", "body-hash", "/v1/videos"))
			require.NoError(t, ResolveAgencyTaskSubmissionFailure("bonus-hold", false, "upstream_status_unknown"))
			require.NoError(t, tx.Create(&OpsRequestEvent{RequestID: "bonus-hold", UserID: u.Id, TokenID: tk.Id, TaskID: "bonus-public", ChannelID: 40, ModelName: "video", StatusCode: 500, ErrorCode: "fail_to_fetch_task"}).Error)
			checks, err = CheckPendingAgencySubmissions(tx, 0, 1<<62)
			require.NoError(t, err)
			require.Len(t, checks, 1)
			writeoff.ChargeID = "bonus-hold"
			writeoff.AssumeRiskJournalID = checks[0].JournalID
			writeoff.AttemptID = checks[0].AttemptID
			hash, _, err = ReviewAgencySubmissionTx(tx, writeoff, "")
			require.NoError(t, err)
			require.NoError(t, tx.SavePoint("lot_changed").Error)
			require.NoError(t, tx.Model(&AgencyFundingLot{}).Where("user_id=?", uid).Update("bonus_revoked", 1).Error)
			_, _, err = ReviewAgencySubmissionTx(tx, writeoff, hash)
			require.ErrorIs(t, err, ErrAgencyChargeConflict)
			require.NoError(t, tx.RollbackTo("lot_changed").Error)
			_, _, err = ReviewAgencySubmissionTx(tx, writeoff, hash)
			require.NoError(t, err)
			_, _, err = ReviewAgencySubmissionTx(tx, writeoff, hash)
			require.ErrorIs(t, err, ErrAgencyChargeConflict)
			require.NoError(t, tx.Where("user_id=?", uid).Take(&a).Error)
			require.EqualValues(t, 50, a.NonpaidAvailable)
			require.EqualValues(t, 20, a.PaidAvailable)
			var lot AgencyFundingLot
			require.NoError(t, tx.Where("user_id=? AND source_id=?", uid, "bonus-only").Take(&lot).Error)
			require.EqualValues(t, 50, lot.BonusAvailable)
			require.Zero(t, lot.BonusConsumed)
		})
	}
}

func TestLargeAgencyWalletSettlement(t *testing.T) {
	for _, engine := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(engine, func(t *testing.T) {
			db := agencyDialectDB(t, engine)
			if db == nil {
				t.Skip("isolated database not configured")
			}
			pool, err := db.DB()
			require.NoError(t, err)
			defer pool.Close()
			require.NoError(t, db.AutoMigrate(&User{}, &Token{}))
			require.NoError(t, MigrateAgency(db))
			tx := db.Begin()
			require.NoError(t, tx.Error)
			defer tx.Rollback()
			prev := DB
			DB = tx
			defer func() { DB = prev }()
			const start = common.MaxQuota + 50000
			u := User{Username: "large-wallet", Password: "fixture", BillingMode: AgencyDurableBillingMode, FundingVersion: 1, Quota: start}
			require.NoError(t, tx.Create(&u).Error)
			uid := int64(u.Id)
			tk := Token{UserId: u.Id, Key: "large-credit", RemainQuota: 300}
			require.NoError(t, tx.Create(&tk).Error)
			require.NoError(t, tx.Create(&AgencyFundingAccount{UserID: uid, Version: 1}).Error)
			require.NoError(t, RecordAgencyTopup(tx, uid, "payment", "opening-large", "payment_callback", 0, common.MaxQuota))
			require.NoError(t, RecordAgencyTopup(tx, uid, "payment", "second-credit", "payment_callback", 0, 50000))
			snap := agencycontract.PricingSnapshot{AgencyID: 7, BindingID: 9, OriginModelName: "chat", CurrencyCode: "CNY", QuotaPerUnit: "500000", ExchangeRate: "7.3", SettlementBPS: 5000, SalesBPS: 8000}
			total := 0
			for _, cost := range []int{10, 60, 0} {
				charge := "large-" + strconv.Itoa(cost)
				_, err = TryReserveAgencyWalletAndTokenWithSnapshot(u.Id, tk.Id, 40, tk.Key, charge, 40, false, &snap)
				require.NoError(t, err)
				status := "success"
				if cost == 0 {
					status = "cancelled"
				}
				event := agencycontract.BillingEvent{UserID: uid, FinancialChargeID: charge, BusinessStatus: status, ChargedTotalQuota: int64(cost)}
				for i := 0; i < 2; i++ {
					_, err = AgencyCommitWalletCharge(event, tk.Key)
					require.NoError(t, err)
				}
				total += cost
				var a AgencyFundingAccount
				require.NoError(t, tx.Where("user_id=?", uid).Take(&a).Error)
				require.NoError(t, tx.First(&u, u.Id).Error)
				require.NoError(t, tx.First(&tk, tk.Id).Error)
				require.EqualValues(t, start-total, a.NonpaidAvailable)
				require.Equal(t, start-total, u.Quota)
				require.Equal(t, 300-total, tk.RemainQuota)
			}
			require.Error(t, AdjustAgencyChargeTx(tx, u.Id, 1, "unsafe", common.MaxQuota+1))
			require.NoError(t, tx.Model(&u).Update("quota", common.MaxWalletQuota).Error)
			require.Error(t, AdjustAgencyChargeTx(tx, u.Id, -1, "large-10", 9))
		})
	}
}
