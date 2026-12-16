package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	taskdto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type agencyTerminalPollingAdaptor struct {
	result       relaycommon.TaskInfo
	fetchError   error
	responseBody string
}

func (a *agencyTerminalPollingAdaptor) Init(*relaycommon.RelayInfo) {}
func (a *agencyTerminalPollingAdaptor) FetchTask(string, string, *model.Task, string) (*http.Response, error) {
	if a.fetchError != nil {
		return nil, a.fetchError
	}
	body := a.responseBody
	if body == "" {
		body = `{"provider":true}`
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
}
func (a *agencyTerminalPollingAdaptor) ParseTaskResult(*model.Task, *http.Response, []byte) (*relaycommon.TaskInfo, error) {
	result := a.result
	return &result, nil
}
func (a *agencyTerminalPollingAdaptor) AdjustBillingOnComplete(*model.Task, *relaycommon.TaskInfo) int {
	return 999 // Durable task settlement must use the frozen engine, not this mutable legacy callback.
}

func TestAgencyTaskSunoPollingRequiresExplicitFailure(t *testing.T) {
	db, task, user, token, channel := agencyTerminalPollingFixture(t)
	priorMemoryCache, priorFactory := common.MemoryCacheEnabled, GetTaskAdaptorFunc
	common.MemoryCacheEnabled = false
	t.Cleanup(func() { common.MemoryCacheEnabled, GetTaskAdaptorFunc = priorMemoryCache, priorFactory })
	require.NoError(t, db.Model(&channel).Update("base_url", "https://unused.invalid").Error)
	response, err := common.Marshal(taskdto.TaskResponse[[]taskdto.SunoDataResponse]{Code: taskdto.TaskSuccessCode,
		Data: []taskdto.SunoDataResponse{{TaskID: task.GetUpstreamTaskID(), Status: model.TaskStatusInProgress, FailReason: "temporary provider warning"}}})
	require.NoError(t, err)
	adaptor := &agencyTerminalPollingAdaptor{responseBody: string(response)}
	GetTaskAdaptorFunc = func(constant.TaskPlatform) TaskPollingAdaptor { return adaptor }
	tasks := map[string]*model.Task{task.GetUpstreamTaskID(): task}
	ids := []string{task.GetUpstreamTaskID()}
	require.NoError(t, updateVideoSingleTask(context.Background(), adaptor, &channel, ids[0], tasks))
	require.NoError(t, db.First(task, task.ID).Error)
	assert.Equal(t, model.TaskStatus(model.TaskStatusInProgress), task.Status)
	assert.Equal(t, 100, task.Quota)
	adaptor.fetchError = errors.New("provider lookup transport interrupted")
	require.Error(t, updateVideoSingleTask(context.Background(), adaptor, &channel, ids[0], tasks))
	var journal model.AgencyBillingJournal
	require.NoError(t, db.Where("charge_id = ?", task.PrivateData.BillingContext.AgencyChargeID).First(&journal).Error)
	assert.Equal(t, "reconcile_required", journal.Status)
	assert.Equal(t, "provider_response_unknown", journal.LastError)
	require.NoError(t, db.First(&user, user.Id).Error)
	assert.Zero(t, user.Quota)
	response, err = common.Marshal(taskdto.TaskResponse[[]taskdto.SunoDataResponse]{Code: taskdto.TaskSuccessCode,
		Data: []taskdto.SunoDataResponse{{TaskID: task.GetUpstreamTaskID(), Status: model.TaskStatusFailure, FailReason: "generation failed"}}})
	require.NoError(t, err)
	adaptor.fetchError, adaptor.responseBody = nil, string(response)
	require.NoError(t, updateVideoSingleTask(context.Background(), adaptor, &channel, ids[0], tasks))
	require.NoError(t, db.First(&user, user.Id).Error)
	require.NoError(t, db.First(&token, token.Id).Error)
	require.NoError(t, db.First(&journal, journal.ID).Error)
	assert.Equal(t, 100, user.Quota)
	assert.Equal(t, 100, token.RemainQuota)
	assert.Equal(t, "cancelled", journal.Status)
	assert.Empty(t, journal.LastError)
}

func agencyTerminalPollingFixture(t *testing.T) (*gorm.DB, *model.Task, model.User, model.Token, model.Channel) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}, &model.Task{}, &model.Channel{}, &model.Log{}, &model.TaskBillingReconciliation{}))
	require.NoError(t, model.MigrateAgency(db))
	previousDB, previousLogDB := model.DB, model.LOG_DB
	model.DB, model.LOG_DB = db, db
	t.Cleanup(func() { model.DB, model.LOG_DB = previousDB, previousLogDB; require.NoError(t, pool.Close()) })
	user := model.User{Username: "terminal-poll-customer", Password: "password", Role: common.RoleCommonUser,
		Status: common.UserStatusEnabled, BillingMode: model.AgencyDurableBillingMode, FundingVersion: 1, Quota: 100, UsedQuota: 100, RequestCount: 1}
	require.NoError(t, db.Create(&user).Error)
	token := model.Token{UserId: user.Id, Key: "terminal-poll-key", Status: common.TokenStatusEnabled, RemainQuota: 100}
	require.NoError(t, db.Create(&token).Error)
	channel := model.Channel{Name: "terminal-poll-channel", Type: constant.ChannelTypeOpenAI, UsedQuota: 100}
	require.NoError(t, db.Create(&channel).Error)
	require.NoError(t, db.Create(&model.AgencyFundingAccount{UserID: int64(user.Id), Version: 1}).Error)
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		return model.RecordAgencyTopup(tx, int64(user.Id), "payment", "terminal-poll-payment", "payment_callback", 100, 0)
	}))
	pricing := agencycontract.PricingSnapshot{AgencyID: 7, BindingID: 9, CommissionEligible: true, SalesBPS: 8000, SettlementBPS: 5000,
		CurrencyCode: "TOKENS", QuotaPerUnit: "1", ExchangeRate: "1"}
	const chargeID = "terminal-poll-charge"
	_, err = model.TryReserveAgencyWalletAndTokenWithSnapshot(user.Id, token.Id, 100, token.Key, chargeID, 100, false, &pricing)
	require.NoError(t, err)
	require.NoError(t, model.FreezeAgencyTaskChargeBasis(user.Id, chargeID, model.AgencyTaskChargeBasis{Version: model.AgencyTaskChargeBasisVersion,
		ComponentBilling: true, Mode: "tokens", QuotaPerUnit: 10, ModelRatio: 1.25, OtherMultiplier: 2}))
	require.NoError(t, model.BeginAgencyTaskSubmission(user.Id, chargeID, "terminal-public-task", "request-hash", "/v1/videos"))
	require.NoError(t, model.RecordAgencyTaskSubmission(chargeID, "terminal-public-task", "terminal-provider-task"))
	task := &model.Task{TaskID: "terminal-public-task", UserId: user.Id, ChannelId: channel.Id, Quota: 100, Group: "default",
		Status: model.TaskStatusInProgress, Progress: "50%", SubmitTime: time.Now().Add(-2 * time.Hour).Unix(),
		PrivateData: model.TaskPrivateData{TokenId: token.Id, BillingSource: model.TaskBillingSourceWallet, UpstreamTaskID: "terminal-provider-task",
			BillingContext: &model.TaskBillingContext{AgencyChargeID: chargeID, AgencyPricing: &pricing}}}
	require.NoError(t, db.Create(task).Error)
	return db, task, user, token, channel
}

func TestAgencyTaskPollingTerminalCommitsFrozenFinancialFactsOnce(t *testing.T) {
	db, task, user, token, channel := agencyTerminalPollingFixture(t)
	adaptor := &agencyTerminalPollingAdaptor{result: relaycommon.TaskInfo{Status: model.TaskStatusSuccess, TotalTokens: 40, Url: "https://example.test/result.mp4"}}
	initial := *task
	ctx := context.Background()
	previousUnits := common.QuotaPerUnit
	common.QuotaPerUnit = 999_999
	t.Cleanup(func() { common.QuotaPerUnit = previousUnits })
	require.NoError(t, updateVideoSingleTask(ctx, adaptor, &channel, task.GetUpstreamTaskID(), map[string]*model.Task{task.GetUpstreamTaskID(): task}))
	require.NoError(t, updateVideoSingleTask(ctx, adaptor, &channel, initial.GetUpstreamTaskID(), map[string]*model.Task{initial.GetUpstreamTaskID(): &initial}))
	var persisted model.Task
	require.NoError(t, db.First(&persisted, task.ID).Error)
	require.NoError(t, db.First(&user, user.Id).Error)
	require.NoError(t, db.First(&token, token.Id).Error)
	require.NoError(t, db.First(&channel, channel.Id).Error)
	assert.EqualValues(t, model.TaskStatusSuccess, persisted.Status)
	assert.Equal(t, "https://example.test/result.mp4", persisted.PrivateData.ResultURL)
	assert.Equal(t, 80, persisted.Quota)
	assert.Equal(t, 20, user.Quota)
	assert.Equal(t, 80, user.UsedQuota)
	assert.Equal(t, int64(80), channel.UsedQuota)
	assert.Equal(t, 20, token.RemainQuota)
	assert.Equal(t, 80, token.UsedQuota)
	var operations, logs int64
	require.NoError(t, db.Model(&model.AgencyBillingOperation{}).Where("charge_id = ? AND operation = ?", task.PrivateData.BillingContext.AgencyChargeID, "finalize").Count(&operations).Error)
	require.NoError(t, db.Model(&model.Log{}).Where("user_id = ?", user.Id).Count(&logs).Error)
	assert.Equal(t, int64(1), operations)
	assert.Equal(t, int64(1), logs)
}

func TestAgencyTaskPollingUnknownAndTimeoutRetainReservation(t *testing.T) {
	db, task, user, token, channel := agencyTerminalPollingFixture(t)
	previousTimeout := constant.TaskTimeoutMinutes
	constant.TaskTimeoutMinutes = 1
	t.Cleanup(func() { constant.TaskTimeoutMinutes = previousTimeout })
	sweepTimedOutTasks(context.Background())
	var journal model.AgencyBillingJournal
	require.NoError(t, db.Where("charge_id = ?", task.PrivateData.BillingContext.AgencyChargeID).First(&journal).Error)
	assert.Equal(t, "reconcile_required", journal.Status)
	assert.Equal(t, "task_timeout", journal.LastError)
	adaptor := &agencyTerminalPollingAdaptor{fetchError: errors.New("upstream connection unavailable")}
	err := updateVideoSingleTask(context.Background(), adaptor, &channel, task.GetUpstreamTaskID(), map[string]*model.Task{task.GetUpstreamTaskID(): task})
	require.Error(t, err)
	require.NoError(t, db.First(&task, task.ID).Error)
	require.NoError(t, db.First(&user, user.Id).Error)
	require.NoError(t, db.First(&token, token.Id).Error)
	require.NoError(t, db.First(&journal, journal.ID).Error)
	assert.EqualValues(t, model.TaskStatusInProgress, task.Status)
	assert.Equal(t, 100, task.Quota)
	assert.Zero(t, user.Quota)
	assert.Equal(t, 100, token.UsedQuota)
	assert.Equal(t, "provider_response_unknown", journal.LastError)
	adaptor.fetchError = nil
	adaptor.result = relaycommon.TaskInfo{Status: model.TaskStatusFailure, Reason: "confirmed upstream failure"}
	require.NoError(t, updateVideoSingleTask(context.Background(), adaptor, &channel, task.GetUpstreamTaskID(), map[string]*model.Task{task.GetUpstreamTaskID(): task}))
	require.NoError(t, db.First(&user, user.Id).Error)
	require.NoError(t, db.First(&journal, journal.ID).Error)
	assert.Equal(t, 100, user.Quota)
	assert.Equal(t, "cancelled", journal.Status)
}

func TestEnsureAgencyTaskFinalUsageEmitsForwardFact(t *testing.T) {
	db, task, _, _, _ := agencyTerminalPollingFixture(t)
	ok := task.PrivateData.BillingContext != nil && task.PrivateData.BillingContext.AgencyPricing != nil
	require.True(t, ok)
	task.PrivateData.BillingContext.AgencyPricing.OriginModelName = "doubao-seedance-2-0-260128"
	// The polling path stores SUCCESS before the forward finalization runs, and
	// the canonical settlement only finalizes a successful task.
	task.Status = model.TaskStatusSuccess
	require.NoError(t, db.Model(&model.Task{}).Where("id = ?", task.ID).Update("status", model.TaskStatusSuccess).Error)
	// A terminal SUCCESS must finalize the reconcile_required journal into a
	// forward usage fact for async video tasks whose resolver cannot bill.
	require.NoError(t, ensureAgencyTaskFinalUsage(task, int64(task.Quota)))

	var journal model.AgencyBillingJournal
	require.NoError(t, db.Where("charge_id = ? AND segment_no = ?", task.PrivateData.BillingContext.AgencyChargeID, 0).First(&journal).Error)
	assert.Equal(t, "finalized", journal.Status)
	assert.Equal(t, "success", journal.BusinessStatus)

	// The canonical settlement writes the receipt, outbox event and delivery.
	// The agency hub projects the usage fact from that event, so the charge is
	// accepted instead of being rejected for missing operation identity.
	var outbox model.AgencyBillingOutbox
	require.NoError(t, db.Where("user_id = ?", task.UserId).Order("id desc").First(&outbox).Error)
	assert.NotEmpty(t, outbox.OperationID)
	assert.Greater(t, outbox.MoneySeq, int64(0))
	var finalize model.AgencyBillingOperation
	require.NoError(t, db.Where("charge_id = ? AND segment_no = ? AND operation = ?",
		task.PrivateData.BillingContext.AgencyChargeID, 0, "finalize").First(&finalize).Error)
	assert.Equal(t, outbox.OperationID, finalize.OperationID)
	// The event occurrence is the charge time, which keeps the agency usage
	// record aligned with the platform consumption log.
	assert.Equal(t, journal.CreatedAtMS, outbox.CreatedAtMS)

	// Idempotent: a second call must not add another receipt or event.
	require.NoError(t, ensureAgencyTaskFinalUsage(task, int64(task.Quota)))
	var finalizeCount int64
	db.Model(&model.AgencyBillingOperation{}).Where("charge_id = ? AND operation = ?",
		task.PrivateData.BillingContext.AgencyChargeID, "finalize").Count(&finalizeCount)
	assert.Equal(t, int64(1), finalizeCount)

	// Failure tasks that were cancelled are never overwritten.
	var cancelled model.AgencyBillingJournal
	require.NoError(t, db.Model(&model.AgencyBillingJournal{}).Where("id = ?", journal.ID).Update("status", "cancelled").Error)
	require.NoError(t, db.First(&cancelled, journal.ID).Error)
	require.NoError(t, ensureAgencyTaskFinalUsage(task, int64(task.Quota)))
	var cancelledAfter model.AgencyBillingJournal
	require.NoError(t, db.First(&cancelledAfter, journal.ID).Error)
	assert.Equal(t, "cancelled", cancelledAfter.Status)
}

func TestEnsureAgencyTaskFinalUsageNoopWithoutAgencyContext(t *testing.T) {
	plain := &model.Task{TaskID: "no-agency", PrivateData: model.TaskPrivateData{BillingContext: &model.TaskBillingContext{}}}
	require.NoError(t, ensureAgencyTaskFinalUsage(plain, 100))
	nilCtx := &model.Task{TaskID: "nil-ctx"}
	require.NoError(t, ensureAgencyTaskFinalUsage(nilCtx, 100))
}

func TestAgencyTieredPollingPublishesFinalFactsOnce(t *testing.T) {
	for _, test := range []struct {
		name, expr    string
		facts         map[string]any
		tokens, quota int
	}{
		{"partial-refund", `u("resolution")=="720p" ? tier("low",u("tokens") / 4) : tier("high",u("tokens") / 2)`, map[string]any{"tokens": float64(40), "resolution": "720p"}, 40, 80},
		{"immediate", `tier("base",u("tokens") / 4)`, map[string]any{"tokens": float64(45), "resolution": "720p"}, 45, 90},
		{"batch", `tier("base",u("tokens") / 4)`, map[string]any{"tokens": float64(42), "resolution": "720p"}, 42, 84},
		{"zero-delta", `tier("base",u("tokens") / 4)`, map[string]any{"tokens": float64(50), "resolution": "720p"}, 50, 100},
		{"duration", `tier("base",u("seconds")+u("input_images") / 2)`, map[string]any{"seconds": float64(10)}, 0, 88},
	} {
		t.Run(test.name, func(t *testing.T) {
			db, task, user, _, channel := agencyTerminalPollingFixture(t)
			hash := billingexpr.ExprHashString(test.expr)
			basis := model.AgencyTaskChargeBasis{Version: model.AgencyTaskChargeBasisVersion, ComponentBilling: true, Mode: "tiered_expr", ExpressionHash: hash, QuotaPerUnit: 10, OtherMultiplier: 1}
			encoded, err := common.Marshal(basis)
			require.NoError(t, err)
			require.NoError(t, db.Model(&model.AgencyBillingJournal{}).Where("charge_id = ?", task.PrivateData.BillingContext.AgencyChargeID).Update("billing_basis", string(encoded)).Error)
			task.PrivateData.BillingContext.TieredSnapshot = &billingexpr.BillingSnapshot{BillingMode: "tiered_expr", ModelName: "video", ExprString: test.expr, ExprHash: hash, ExprVersion: billingexpr.ExprVersion(test.expr), TaskUsageBilling: true, QuotaPerUnit: 10, GroupRatio: .8, UsageFacts: map[string]any{"tokens": 50, "resolution": "1080p", "seconds": 11.5, "input_images": 2}, EstimatedQuotaAfterGroup: 100}
			task.Properties.OriginModelName = "video"
			if test.name == "immediate" {
				task.Status = model.TaskStatusSuccess
			}
			require.NoError(t, db.Save(task).Error)
			initial := *task
			adaptor := &agencyTerminalPollingAdaptor{result: relaycommon.TaskInfo{Status: model.TaskStatusSuccess, TotalTokens: test.tokens, UsageFacts: test.facts}}
			for _, item := range []*model.Task{task, &initial} {
				ctx := context.Background()
				id := item.GetUpstreamTaskID()
				switch test.name {
				case "immediate":
					require.NoError(t, FinalizeImmediateAgencyTask(ctx, item, &adaptor.result))
				case "batch":
					adaptor.result.TaskID = id
					batch := &batchPollingAdaptor{results: map[string]*BatchTaskResult{id: {TaskInfo: adaptor.result}}}
					require.NoError(t, updateBatchTasks(ctx, batch, channel.Id, []string{id}, map[string]*model.Task{id: item}))
				default:
					require.NoError(t, updateVideoSingleTask(ctx, adaptor, &channel, id, map[string]*model.Task{id: item}))
				}
			}
			var logs []model.Log
			require.NoError(t, db.Where("user_id = ?", user.Id).Find(&logs).Error)
			require.Len(t, logs, 1)
			require.Equal(t, 100-test.quota, logs[0].Quota)
			var other map[string]any
			require.NoError(t, common.UnmarshalJsonStr(logs[0].Other, &other))
			require.Equal(t, "settle", other["settlement_stage"])
			require.EqualValues(t, test.quota, other["actual_quota"])
			usage := other["usage_facts"].(map[string]any)
			if test.tokens > 0 {
				require.EqualValues(t, test.tokens, other["billed_tokens"])
				require.Equal(t, "720p", usage["resolution"])
			} else {
				require.EqualValues(t, 10, usage["seconds"])
				require.EqualValues(t, 2, usage["input_images"])
				require.NotContains(t, other, "billed_tokens")
			}
		})
	}
}

func TestAgencyTieredPollingKeepsResultWithoutBillingEstimate(t *testing.T) {
	db, task, user, _, channel := agencyTerminalPollingFixture(t)
	const expr = `tier("video",u("tokens")/4)`
	hash := billingexpr.ExprHashString(expr)
	basis := model.AgencyTaskChargeBasis{Version: model.AgencyTaskChargeBasisVersion, Mode: "tiered_expr", ExpressionHash: hash, QuotaPerUnit: 10, OtherMultiplier: 1}
	encoded, err := common.Marshal(basis)
	require.NoError(t, err)
	require.NoError(t, db.Model(&model.AgencyBillingJournal{}).Where("charge_id = ?", task.PrivateData.BillingContext.AgencyChargeID).Update("billing_basis", string(encoded)).Error)
	task.PrivateData.BillingContext.TieredSnapshot = &billingexpr.BillingSnapshot{BillingMode: "tiered_expr", ModelName: "video", ExprString: expr, ExprHash: hash,
		ExprVersion: billingexpr.ExprVersion(expr), TaskUsageBilling: true, QuotaPerUnit: 10, GroupRatio: .8, UsageFacts: map[string]any{"tokens": 50}, EstimatedQuotaAfterGroup: 100}
	require.NoError(t, db.Save(task).Error)
	adaptor := &agencyTerminalPollingAdaptor{result: relaycommon.TaskInfo{Status: model.TaskStatusSuccess, Url: "https://example.test/result.mp4"}}
	id := task.GetUpstreamTaskID()
	require.ErrorIs(t, updateVideoSingleTask(context.Background(), adaptor, &channel, id, map[string]*model.Task{id: task}), model.ErrAgencyTaskExpression)
	var persisted model.Task
	require.NoError(t, db.First(&persisted, task.ID).Error)
	require.Equal(t, model.TaskStatus(model.TaskStatusSuccess), persisted.Status)
	require.Equal(t, adaptor.result.Url, persisted.PrivateData.ResultURL)
	require.Equal(t, 100, persisted.Quota)
	var journal model.AgencyBillingJournal
	require.NoError(t, db.First(&journal).Error)
	require.Equal(t, "reconcile_required", journal.Status)
	require.Equal(t, "expression_usage_invalid", journal.LastError)
	require.NoError(t, db.First(&user, user.Id).Error)
	require.Zero(t, user.Quota)
	var count int64
	require.NoError(t, db.Model(&model.Log{}).Count(&count).Error)
	require.Zero(t, count)
}
