package main

import (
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
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}, &model.Log{}, &model.OpsFee{}, &model.OpsRequestEvent{}))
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
		if success {
			d.Log = int64(l.Id)
		}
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
