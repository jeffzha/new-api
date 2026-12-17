package main

import (
	"crypto/sha256"
	"fmt"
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
)

func TestCacheCreditPG(t *testing.T) {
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
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}, &model.Log{}, &model.OpsFee{}, &model.Channel{}))
	require.NoError(t, model.MigrateAgency(db))
	tx := db.Begin()
	defer tx.Rollback()
	prev := model.DB
	model.DB = tx
	defer func() { model.DB = prev }()
	u := model.User{Username: "credit-fixture", Password: "fixture", Quota: 10000, UsedQuota: 94, FundingVersion: 1, BillingMode: model.AgencyDurableBillingMode}
	require.NoError(t, tx.Create(&u).Error)
	uid := int64(u.Id)
	tk := model.Token{UserId: u.Id, Key: "credit-fixture", UnlimitedQuota: true}
	require.NoError(t, tx.Create(&tk).Error)
	tid := int64(tk.Id)
	require.NoError(t, tx.Create(&model.AgencyFundingAccount{UserID: uid, NonpaidAvailable: int64(u.Quota), Version: 1}).Error)
	require.NoError(t, tx.Create(&model.AgencyFundingLot{UserID: uid, SourceKind: "provisioning_opening", SourceID: "test", BonusInitial: int64(u.Quota), BonusAvailable: int64(u.Quota), Version: 1}).Error)
	before := u.Quota

	ch := model.Channel{Name: "credit", Key: "fixture", UsedQuota: 94}
	require.NoError(t, tx.Create(&ch).Error)
	cid := "test-cache"
	snap := agencycontract.PricingSnapshot{UserID: uid, TokenID: tid, FinancialChargeID: cid, AgencyID: 7, BindingID: 9, OriginModelName: "qwen3.8-max", CurrencyCode: "CNY", QuotaPerUnit: "500000", ExchangeRate: "7.3", SettlementBPS: 8800, SalesBPS: 9500, CommissionEligible: true}
	_, err = model.TryReserveAgencyWalletAndTokenWithSnapshot(u.Id, tk.Id, 150, tk.Key, cid, 150, true, &snap)
	require.NoError(t, err)
	_, err = model.AgencyCommitWalletChargeTx(tx, agencycontract.BillingEvent{UserID: uid, FinancialChargeID: cid, ChargedTotalQuota: 94, StandardQuota: 99, SettlementCostQuota: 87, CommissionableQuota: 94, TheoreticalCommissionQuota: 7, BusinessStatus: "success", InputTokens: 100, CacheReadTokens: 90}, tk.Key)
	require.NoError(t, err)
	var j model.AgencyBillingJournal
	require.NoError(t, tx.Where("charge_id=?", cid).Take(&j).Error)
	l := model.Log{UserId: u.Id, TokenId: tk.Id, ChannelId: ch.Id, ModelName: snap.OriginModelName, RequestId: cid, Type: 2, Quota: 94, PromptTokens: 100, Other: `{"group_ratio":0.95,"model_ratio":0.8219178082,"cache_tokens":90,"image_output":30,"cache_ratio":1,"image_ratio":1,"completion_ratio":3}`}
	require.NoError(t, tx.Create(&l).Error)
	v, w := "0.001372", "0.001140"
	require.NoError(t, tx.Create(&model.OpsFee{RequestID: cid, UserID: strconv.Itoa(u.Id), Model: l.ModelName, Connection: "fixture", Status: "available", Currency: "CNY", StationAmount: &v, Amount: &w}).Error)
	d := model.CacheCreditReview{Journal: j.ID, Token: tid, Expected: 94, Actual: 78, Standard: 82, Cost: 72, Log: int64(l.Id), ChargeHash: fmt.Sprintf("%x", sha256.Sum256([]byte(cid))), Backup: strings.Repeat("c", 64)}
	hash, _, err := model.ReviewCacheCreditTx(tx, uid, "fixture", d, "")
	require.NoError(t, err)
	apply := func(h string) error {
		return tx.Transaction(func(b *gorm.DB) error { _, _, e := model.ReviewCacheCreditTx(b, uid, "fixture", d, h); return e })
	}
	require.Error(t, apply("stale"))
	require.NoError(t, tx.Model(&ch).Update("used_quota", 0).Error)
	require.Error(t, apply(hash))
	require.NoError(t, tx.First(&u, u.Id).Error)
	require.Equal(t, before-94, u.Quota)
	require.NoError(t, tx.Model(&ch).Update("used_quota", 94).Error)
	require.NoError(t, apply(hash))
	require.Error(t, apply(hash))
	require.NoError(t, tx.First(&u, u.Id).Error)
	require.Equal(t, before-78, u.Quota)
	require.NoError(t, tx.First(&tk, tk.Id).Error)
	require.Equal(t, 78, tk.UsedQuota)
	var refunds []model.Log
	require.NoError(t, tx.Where("request_id=? and type=6", cid).Find(&refunds).Error)
	require.Len(t, refunds, 1)
	require.Equal(t, 16, refunds[0].Quota)
	var receipt model.AgencyBillingOperation
	require.NoError(t, tx.Where("charge_id=? and operation='correct'", cid).Take(&receipt).Error)
	var result agencycontract.BillingEvent
	require.NoError(t, common.UnmarshalJsonStr(receipt.CommittedResult, &result))
	require.Equal(t, int64(78), result.NonpaidAllocatedQuota)
	require.Zero(t, result.CommissionAmountMicros)
}
