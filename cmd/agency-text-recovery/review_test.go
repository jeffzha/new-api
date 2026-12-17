package main

import (
	"encoding/base64"
	"errors"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestReviewedRecovery(t *testing.T) {
	prevRedis := common.RedisEnabled
	common.RedisEnabled = false
	defer func() { common.RedisEnabled = prevRedis }()
	dsn := os.Getenv("AGENCY_HUB_TEST_POSTGRES_DSN")
	if os.Getenv("AGENCY_HUB_RUN_EXTERNAL_DB_TESTS") != "1" || dsn == "" {
		t.Skip("isolated PG only")
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	defer pool.Close()
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}, &model.Log{}, &model.OpsFee{}, &model.OpsRequestEvent{}, &model.OpsUpstreamAttempt{}))
	require.NoError(t, model.MigrateAgency(db))
	tx := db.Begin()
	defer tx.Rollback()
	prev := model.DB
	model.DB = tx
	defer func() { model.DB = prev }()
	u := model.User{Username: "large-recovery", Password: "fixture", Quota: common.MaxQuota + 9999, FundingVersion: 1, BillingMode: model.AgencyDurableBillingMode}
	require.NoError(t, tx.Create(&u).Error)
	uid := int64(u.Id)
	tk := model.Token{UserId: u.Id, Key: "large-recovery", UnlimitedQuota: true}
	require.NoError(t, tx.Create(&tk).Error)
	tid := int64(tk.Id)
	require.NoError(t, tx.Create(&model.AgencyFundingAccount{UserID: uid, NonpaidAvailable: int64(u.Quota), Version: 1}).Error)
	require.NoError(t, tx.Create(&model.AgencyFundingLot{UserID: uid, SourceKind: "provisioning_opening", SourceID: "test", BonusInitial: int64(u.Quota), BonusAvailable: int64(u.Quota), Version: 1}).Error)
	before := u.Quota
	for i, success := range []bool{true, false} {
		cid := "test-" + strconv.Itoa(i)
		snap := agencycontract.PricingSnapshot{UserID: uid, TokenID: tid, FinancialChargeID: cid, AgencyID: 7, BindingID: 9, OriginModelName: "qwen3.8-max", CurrencyCode: "CNY", QuotaPerUnit: "500000", ExchangeRate: "7.3", SettlementBPS: 8800, SalesBPS: 9500, CommissionEligible: true}
		_, err = model.TryReserveAgencyWalletAndTokenWithSnapshot(u.Id, tk.Id, 150, tk.Key, cid, 150, true, &snap)
		require.NoError(t, err)
		var j model.AgencyBillingJournal
		require.NoError(t, tx.Where("charge_id=?", cid).Take(&j).Error)
		at := time.Now().Add(-time.Hour).UnixMilli()
		require.NoError(t, tx.Model(&j).Update("created_at_ms", at).Error)
		e := model.OpsRequestEvent{RequestID: cid, UserID: u.Id, TokenID: tk.Id, ChannelID: 2, ModelName: snap.OriginModelName, Path: "/v1/chat/completions", Success: success, CompletedAtMs: at + 10}
		l := model.Log{UserId: u.Id, TokenId: tk.Id, ChannelId: 2, ModelName: snap.OriginModelName, RequestId: cid, Type: 5}
		d := item{Journal: j.ID, Token: tid, Reserve: 150, ChargeHash: digest([]byte(cid)), Backup: strings.Repeat("c", 64)}
		if success {
			e.StatusCode = 200
			e.InputTokens = 10
			e.CacheReadTokens = 90
			l.Type = 2
			l.Quota = 94
			l.PromptTokens = 100
			l.Other = `{"group_ratio":0.95,"model_ratio":0.8219178082,"cache_tokens":90,"image_output":30,"cache_ratio":1,"image_ratio":1,"completion_ratio":3}`
			d.Expected = 94
			d.Actual = 78
			d.Standard = 82
			d.Cost = 72
			v := "0.001372"
			require.NoError(t, tx.Create(&model.OpsFee{RequestID: cid, UserID: strconv.Itoa(u.Id), Model: e.ModelName, Connection: "fixture", Status: "available", Currency: "CNY", StationAmount: &v}).Error)
		} else {
			e.StatusCode = 503
			e.UpstreamStatusCode = 503
			e.ErrorCode = "service_unavailable"
		}
		require.NoError(t, tx.Create(&e).Error)
		require.NoError(t, tx.Create(&l).Error)
		reject := func() {
			t.Helper()
			for _, approval := range []string{"", strings.Repeat("a", 64)} {
				_, _, err := review(tx, uid, "fixture", d, approval)
				require.ErrorIs(t, err, model.ErrAgencyChargeConflict)
			}
			var hold model.AgencyBillingJournal
			require.NoError(t, tx.First(&hold, j.ID).Error)
			require.Equal(t, "reserved", hold.Status)
			require.EqualValues(t, 150, hold.ReserveQuota)
		}
		if !success {
			reject() // 503, no local usage
			require.NoError(t, tx.Model(&e).Updates(map[string]any{"status_code": 404, "upstream_status_code": 404, "error_code": "bad_response_status_code", "switch_count": 1, "retry_count": 1}).Error)
			require.NoError(t, tx.Create(&model.OpsUpstreamAttempt{RequestID: cid, ChannelID: 1, StatusCode: 500}).Error)
			require.NoError(t, tx.Create(&model.OpsUpstreamAttempt{RequestID: cid, ChannelID: 2, AttemptIndex: 1, StatusCode: 404, SwitchedChannel: true}).Error)
			reject() // 404 after an uncertain first attempt
			require.NoError(t, tx.First(&u, u.Id).Error)
			require.Equal(t, before-78-150, u.Quota)
			continue
		}
		d.Log = int64(l.Id)
		reject() // missing attempt evidence
		attempt := model.OpsUpstreamAttempt{RequestID: cid, ChannelID: 2, ModelName: e.ModelName, StatusCode: 200, Success: true, StartedAtMs: at + 1, CompletedAtMs: at + 9}
		require.NoError(t, tx.Create(&attempt).Error)
		require.NoError(t, tx.Model(&e).Update("is_stream", true).Error)
		reject() // inconsistent event and log
		require.NoError(t, tx.Model(&l).Update("is_stream", true).Error)
		reject() // no stream end marker
		base := strings.TrimSuffix(l.Other, "}")
		setStream := func(data string) {
			t.Helper()
			require.NoError(t, tx.Model(&l).Update("other", base+`,"stream_status":`+data+`}`).Error)
		}
		setStream(`{"status":"error","end_reason":"client_gone","end_error":"context canceled"}`)
		reject()
		setStream(`{"status":"ok","end_reason":"done","error_count":1}`)
		reject()
		setStream(`{"status":"ok","end_reason":"done"}`)
		stale, _, err := review(tx, uid, "fixture", d, "")
		require.NoError(t, err)
		require.NoError(t, tx.Model(&attempt).Update("completed_at_ms", at+8).Error)
		_, _, err = review(tx, uid, "fixture", d, stale)
		require.ErrorIs(t, err, model.ErrAgencyChargeConflict)
		preview, _, err := review(tx, uid, "fixture", d, "")
		require.NoError(t, err)
		_, _, err = review(tx, uid, "fixture", d, "stale")
		require.Error(t, err)
		_, _, err = review(tx, uid, "fixture", d, preview)
		require.NoError(t, err)
		_, _, err = review(tx, uid, "fixture", d, preview)
		require.Error(t, err)
		require.NoError(t, tx.First(&u, u.Id).Error)
		require.Equal(t, before-78, u.Quota)
	}
}

func TestTierRecoveryPreservesPaidFunds(t *testing.T) {
	prevRedis := common.RedisEnabled
	common.RedisEnabled = false
	defer func() { common.RedisEnabled = prevRedis }()
	dsn := os.Getenv("AGENCY_HUB_TEST_POSTGRES_DSN")
	if os.Getenv("AGENCY_HUB_RUN_EXTERNAL_DB_TESTS") != "1" || dsn == "" {
		t.Skip("isolated PG only")
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	defer pool.Close()
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}, &model.Log{}, &model.OpsFee{}, &model.OpsRequestEvent{}, &model.OpsUpstreamAttempt{}))
	require.NoError(t, model.MigrateAgency(db))
	tx := db.Begin()
	defer tx.Rollback()
	prev := model.DB
	model.DB = tx
	defer func() { model.DB = prev }()

	t.Setenv("OPS_CN_FINANCE_V2_ENABLED", "true")
	t.Setenv("OPS_GATEWAY_ID", "gateway-production")
	require.NoError(t, model.MigrateCNFinance(tx, "gateway-production"))
	u := model.User{Username: "tier-recovery", Password: "fixture", Quota: 10000, BillingMode: model.AgencyDurableBillingMode, FundingVersion: 1}
	require.NoError(t, tx.Create(&u).Error)
	uid := int64(u.Id)
	tk := model.Token{UserId: u.Id, Key: "tier-recovery", UnlimitedQuota: true}
	require.NoError(t, tx.Create(&tk).Error)
	tid := int64(tk.Id)
	require.NoError(t, tx.Create(&model.AgencyFundingAccount{UserID: uid, Version: 1}).Error)
	for _, k := range []string{"a", "b"} {
		require.NoError(t, model.RecordAgencyTopup(tx, uid, "payment_self", k, "payment_callback", 5000, 0, &model.TopupFundingSnapshot{Payment: &model.TopupPaymentSnapshot{PaymentReference: k, ActualMoney: "0.073", CurrencyCode: "CNY"}}))
	}
	parent := int64(7)
	sale := 5200
	cid := "tier-test"
	snap := agencycontract.PricingSnapshot{UserID: uid, TokenID: tid, FinancialChargeID: cid, AgencyID: 8, BindingID: 9, OriginModelName: "deepseek-v4-1-flash-1017", CurrencyCode: "CNY", QuotaPerUnit: "500000", ExchangeRate: "7.3", SettlementBPS: sale, SalesBPS: sale, CommissionEligible: true, Hierarchy: []agencycontract.PricingTierNode{{AgencyID: parent, Depth: 1, CostBPS: 4700}, {AgencyID: 8, Depth: 2, ParentAgencyID: &parent, CostBPS: sale, SalesBPS: &sale}}}
	_, err = model.TryReserveAgencyWalletAndTokenWithSnapshot(u.Id, tk.Id, 6132, tk.Key, cid, 6132, true, &snap)
	require.NoError(t, err)
	var j model.AgencyBillingJournal
	require.NoError(t, tx.Where("charge_id=?", cid).Take(&j).Error)
	at := time.Now().Add(-time.Hour).UnixMilli()
	require.NoError(t, tx.Model(&j).Update("created_at_ms", at).Error)
	e := model.OpsRequestEvent{RequestID: cid, UserID: u.Id, TokenID: tk.Id, ChannelID: 2, ModelName: snap.OriginModelName, Path: "/v1/chat/completions", Success: true, StatusCode: 200, InputTokens: 51532, OutputTokens: 1191, CompletedAtMs: at + 10}
	require.NoError(t, tx.Create(&e).Error)
	require.NoError(t, tx.Create(&model.OpsUpstreamAttempt{RequestID: cid, ChannelID: 2, ModelName: e.ModelName, StatusCode: 200, Success: true, StartedAtMs: at + 1, CompletedAtMs: at + 9}).Error)
	expr := base64.StdEncoding.EncodeToString([]byte(`tier("base", p * 0.273972602739726 + cr * 0.00547945205479452 + c * 1.095890410958904)`))
	l := model.Log{UserId: u.Id, TokenId: tk.Id, ChannelId: 2, ModelName: snap.OriginModelName, RequestId: cid, Type: 2, Quota: 4010, PromptTokens: 51532, CompletionTokens: 1191, Other: `{"group_ratio":0.52,"matched_tier":"base","expr_b64":"` + expr + `"}`}
	require.NoError(t, tx.Create(&l).Error)
	station := "0.058546"
	require.NoError(t, tx.Create(&model.OpsFee{RequestID: cid, UserID: strconv.Itoa(u.Id), Model: e.ModelName, Connection: "fixture", Status: "available", Currency: "CNY", StationAmount: &station}).Error)
	d := item{Journal: j.ID, Token: tid, Log: int64(l.Id), Reserve: 6132, Expected: 4010, Actual: 4010, Standard: 7712, Cost: 4010, ChargeHash: digest([]byte(cid)), Backup: strings.Repeat("c", 64)}
	p, _, err := reviewMode(tx, uid, "fixture", d, "", true)
	require.NoError(t, err)
	err = tx.Transaction(func(q *gorm.DB) error {
		require.NoError(t, q.Create(&model.OpsUpstreamAttempt{RequestID: cid, ChannelID: 1, StatusCode: 500}).Error)
		for _, approval := range []string{"", p} {
			_, _, err := reviewMode(q, uid, "fixture", d, approval, true)
			require.ErrorIs(t, err, model.ErrAgencyChargeConflict)
		}
		return errors.New("restore single attempt")
	})
	require.EqualError(t, err, "restore single attempt")
	_, _, err = reviewMode(tx, uid, "fixture", d, "changed", true)
	require.Error(t, err)
	roll := errors.New("rollback test")
	err = tx.Transaction(func(q *gorm.DB) error {
		_, _, err := reviewMode(q, uid, "fixture", d, p, true)
		if err != nil {
			return err
		}
		return roll
	})
	require.ErrorIs(t, err, roll)
	require.NoError(t, tx.First(&u, u.Id).Error)
	require.Equal(t, 3868, u.Quota)
	_, _, err = reviewMode(tx, uid, "fixture", d, p, true)
	require.NoError(t, err)
	_, _, err = reviewMode(tx, uid, "fixture", d, p, true)
	require.Error(t, err)
	require.NoError(t, tx.First(&u, u.Id).Error)
	require.Equal(t, 5990, u.Quota)
	var lots []model.AgencyFundingLot
	require.NoError(t, tx.Where("user_id=?", uid).Order("id").Find(&lots).Error)
	require.Len(t, lots, 2)
	require.EqualValues(t, 990, lots[0].PaidAvailable)
	require.EqualValues(t, 5000, lots[1].PaidAvailable)
}
