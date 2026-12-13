package agencyhub

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// A tick can yield before the queue is empty. Subsequent ticks must keep
// advancing the durable queue without duplicating completed commissions.
func TestDrainConsumerBudgetResumesWithoutDuplicateCommission(t *testing.T) {
	app := newAgencyTestApp(t)
	app.config.CommissionEnabled = true
	now := time.Now().UnixMilli()
	agencyID := int64(30001)
	outboxes := make([]model.AgencyBillingOutbox, 0, 700)
	deliveries := make([]model.AgencyEventDelivery, 0, 700)
	for i := 0; i < 700; i++ {
		event := agencycontract.BillingEvent{
			SchemaVersion: agencycontract.SchemaVersion, EventID: fmt.Sprintf("drain-ev-%d", i),
			EventType: "agency.billing_finalized", OperationID: fmt.Sprintf("drain-op-%d", i),
			UserID: int64(1000000 + i), AgencyID: &agencyID, OriginModelName: "gpt-4o",
			CurrencyCode: "CNY", CommissionEligible: true, CommissionAmountMicros: 10, OccurredAtMS: now,
		}
		payload, err := common.Marshal(event)
		require.NoError(t, err)
		payloadHash, err := agencycontract.CanonicalHash(event)
		require.NoError(t, err)
		outboxes = append(outboxes, model.AgencyBillingOutbox{
			EventID: event.EventID, OperationID: event.OperationID, EventKind: event.EventType,
			UserID: event.UserID, MoneySeq: int64(i), Payload: string(payload), PayloadHash: payloadHash,
			SchemaVersion: event.SchemaVersion, CreatedAtMS: now,
		})
		deliveries = append(deliveries, model.AgencyEventDelivery{EventID: event.EventID, Status: "pending", NextRetryAt: 1, CreatedAt: now / 1000})
	}
	require.NoError(t, app.db.Create(&outboxes).Error)
	require.NoError(t, app.db.Create(&deliveries).Error)

	pending := int64(700)
	for range 7 {
		before := pending
		require.NoError(t, app.drainConsumerBudget(context.Background()))
		require.NoError(t, app.db.Model(&model.AgencyEventDelivery{}).Where("status <> ?", "done").Count(&pending).Error)
		require.Less(t, pending, before)
		if pending == 0 {
			break
		}
	}
	require.Zero(t, pending)

	// An empty queue must return immediately without erroring.
	require.NoError(t, app.drainConsumerBudget(context.Background()))
	var balance model.AgencyCommissionBalance
	require.NoError(t, app.db.Where("agency_id=?", agencyID).First(&balance).Error)
	require.EqualValues(t, 7000, balance.AvailableMicros)
}

// Force the handoff while an export is inside its claim. A billing-only join
// would acknowledge the drain early and a new worker could see an old file.
func TestConsumerDrainWaitsForExportAndLeavesNextJob(t *testing.T) {
	app := newAgencyTestApp(t)
	app.config.InstanceID = "new-full-worker"
	app.config.FactProjectionEnabled = true
	t.Setenv("OPS_GATEWAY_ID", "gateway-production")
	t.Setenv("OPS_DISTRIBUTOR_EVENTS_ENABLED", "false")
	app.config.ExportDir = t.TempDir()
	agencyID := int64(9)
	for range 2 {
		job := model.AgencyExportJob{ActorType: ActorTypeOperator, ActorID: 4, AgencyID: &agencyID, Kind: "usage", FilterJSON: "{}", Status: "queued", ExpiresAt: time.Now().Unix() + 3600, CreatedAtMS: 1}
		require.NoError(t, app.db.Create(&job).Error)
	}
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := sync.OnceFunc(func() { close(release) })
	name := "test:block-claimed-export"
	require.NoError(t, app.db.Callback().Update().After("gorm:update").Register(name, func(update *gorm.DB) {
		if values, ok := update.Statement.Dest.(map[string]any); ok && update.Statement.Table == (model.AgencyExportJob{}).TableName() && values["status"] == "processing" && update.RowsAffected == 1 {
			once.Do(func() { close(started); <-release })
		}
	}))
	ctx, cancel := context.WithCancel(t.Context())
	done, err := app.StartWorker(ctx)
	defer func() { cancel(); unblock(); <-done }()
	require.NoError(t, err)
	select {
	case <-started:
	case <-time.After(8 * time.Second):
		t.Fatal("export not claimed")
	}
	cancel()
	select {
	case <-done:
		t.Fatal("acknowledged drain while export still running")
	case <-time.After(200 * time.Millisecond):
	}
	unblock()
	select {
	case <-done:
	case <-time.After(8 * time.Second):
		t.Fatal("worker did not drain")
	}
	require.NoError(t, app.db.Callback().Update().Remove(name))
	var rows []model.AgencyExportJob
	require.NoError(t, app.db.Order("id").Find(&rows).Error)
	require.Len(t, rows, 2)
	require.Equal(t, "ready", rows[0].Status)
	require.Equal(t, "queued", rows[1].Status)
	count, err := app.ProcessExportJobs(2)
	require.NoError(t, err)
	require.Equal(t, 1, count)
}

func TestConsumerHandoffRequiresOriginalLedgerFence(t *testing.T) {
	app := newAgencyTestApp(t)
	app.config.InstanceID = "worker-blue"
	app.config.FactProjectionEnabled = true
	t.Setenv("OPS_GATEWAY_ID", "gateway-overseas")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, err := app.StartWorker(ctx)
	require.ErrorContains(t, err, "domestic handoff")
	t.Setenv("OPS_GATEWAY_ID", "gateway-production")
	require.NoError(t, app.db.Exec("DROP TRIGGER agency_dcc_block_ledger").Error)
	done, err := app.StartWorker(ctx)
	require.ErrorContains(t, err, "agency_dcc_block_ledger")
	select {
	case <-done:
	default:
		t.Fatal("part of the worker started before validation")
	}
}
