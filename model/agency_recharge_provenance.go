package model

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

// AgencyRechargeProvenance links a verified payment to an old opening lot.
// Accounting buckets and historical commission events remain immutable. The
// current lot buckets, not a frozen repair-time amount, drive invoice reports.
type AgencyRechargeProvenance struct {
	LotID        int64  `gorm:"primaryKey;autoIncrement:false"`
	TopUpID      int    `gorm:"not null;uniqueIndex:uidx_agency_recharge_provenance_topup"`
	UserID       int64  `gorm:"not null;index:idx_agency_recharge_provenance_user"`
	PaidQuota    int64  `gorm:"not null"`
	PaymentHash  string `gorm:"size:64;not null"`
	EvidenceHash string `gorm:"size:64;not null"`
	ActorID      int    `gorm:"not null"`
	Reason       string `gorm:"type:text;not null"`
	CreatedAtMS  int64  `gorm:"not null"`
}

func (AgencyRechargeProvenance) TableName() string { return AgencyTablePrefix + "recharge_provenance" }

var ErrRechargeProvenanceConflict = errors.New("recharge provenance requires verified, unchanged one-to-one evidence")

// PrepareRechargeProvenanceSchema owns only this additive primary-database
// table. Existing correctly defined indexes are reused, never rebuilt.
func PrepareRechargeProvenanceSchema(db *gorm.DB) error {
	if db.Migrator().HasTable(&AgencyRechargeProvenance{}) {
		if err := validateRechargeProvenanceIndexes(db, false); err != nil {
			return err
		}
	}
	if err := db.AutoMigrate(&AgencyRechargeProvenance{}); err != nil {
		return err
	}
	return validateRechargeProvenanceIndexes(db, true)
}

func validateRechargeProvenanceIndexes(db *gorm.DB, required bool) error {
	indexes, err := db.Migrator().GetIndexes(&AgencyRechargeProvenance{})
	if err != nil {
		return err
	}
	for _, expected := range []struct {
		name    string
		columns []string
		unique  bool
	}{
		{"uidx_agency_recharge_provenance_topup", []string{"top_up_id"}, true},
		{"idx_agency_recharge_provenance_user", []string{"user_id"}, false},
	} {
		found := false
		for _, index := range indexes {
			if index.Name() != expected.name {
				continue
			}
			found = true
			unique, known := index.Unique()
			if !known || unique != expected.unique || !slices.Equal(index.Columns(), expected.columns) {
				return ErrRechargeProvenanceConflict
			}
		}
		if required && !found {
			return ErrRechargeProvenanceConflict
		}
	}
	return nil
}

type RechargeProvenancePlan struct {
	UserID    int    `json:"user_id"`
	TopUpID   int    `json:"topup_id"`
	LotID     int64  `json:"lot_id"`
	Quota     int    `json:"wallet_quota"`
	UsedQuota int    `json:"used_quota"`
	PaidQuota int64  `json:"paid_quota"`
	Consumed  int64  `json:"consumed_quota"`
	Remaining int64  `json:"remaining_quota"`
	Hash      string `json:"evidence_hash"`
	Applied   bool   `json:"applied"`
}

func rechargePaymentHash(t TopUp) string {
	raw, _ := common.Marshal([]any{t.Id, t.UserId, t.TradeNo, t.Status, t.PaymentSnapshot, t.QuotaConversionSnapshot, t.CreditedQuota, normalizedTopUpFundingSource(&t), t.CompleteTime})
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}

// LinkOpeningRecharge never changes money, allocations, journals or commissions.
// An empty expectedHash is a read-only dry run. Applying requires the exact
// dry-run hash; concurrent spending invalidates it rather than pausing traffic.
func LinkOpeningRecharge(db *gorm.DB, userID, topupID int, lotID int64, actorID int, reason, expectedHash string) (RechargeProvenancePlan, error) {
	var plan RechargeProvenancePlan
	if db == nil || userID <= 0 || topupID <= 0 || lotID <= 0 || actorID <= 0 || strings.TrimSpace(reason) == "" {
		return plan, ErrRechargeProvenanceConflict
	}
	err := db.Transaction(func(tx *gorm.DB) error {
		var user User
		if err := lockForUpdate(tx).Select("id, quota, used_quota, billing_mode, funding_version").First(&user, userID).Error; err != nil {
			return err
		}
		var account AgencyFundingAccount
		if err := lockForUpdate(tx).First(&account, userID).Error; err != nil {
			return err
		}
		var topup TopUp
		if err := lockForUpdate(tx).Where("id = ? AND user_id = ?", topupID, userID).First(&topup).Error; err != nil {
			return err
		}
		var lot AgencyFundingLot
		if err := lockForUpdate(tx).Where("id = ? AND user_id = ?", lotID, userID).First(&lot).Error; err != nil {
			return err
		}
		_, _, paymentOK := invoicePaymentCents(&topup)
		quota, quotaOK := topup.settledQuota()
		source := normalizedTopUpFundingSource(&topup)
		if user.BillingMode != AgencyDurableBillingMode || account.ReconcileBlocked ||
			account.PaidAvailable < 0 || account.NonpaidAvailable < 0 || account.DebtQuota < 0 ||
			account.PaidAvailable > common.MaxWalletQuota-account.NonpaidAvailable ||
			int64(user.Quota) != account.PaidAvailable+account.NonpaidAvailable-account.DebtQuota ||
			!paymentOK || !quotaOK || quota <= 0 || quota > common.MaxWalletQuota ||
			(source != "payment_self" && source != "payment_assisted") ||
			topup.Status != common.TopUpStatusSuccess || topup.CompleteTime <= 0 || topup.CompleteTime > lot.CreatedAt ||
			lot.SourceKind != "provisioning_opening" || lot.CompletionSource != "provisioning" ||
			lot.BonusInitial != quota || lot.PaidInitial != 0 || lot.ExpiresAt != 0 {
			return ErrRechargeProvenanceConflict
		}
		for _, amount := range []int64{lot.PaidAvailable, lot.PaidReserved, lot.PaidConsumed, lot.PaidRevoked, lot.PaidDebtRepaid, lot.BonusReserved, lot.BonusRevoked, lot.BonusDebtRepaid, lot.BonusExpired} {
			if amount != 0 {
				return ErrRechargeProvenanceConflict
			}
		}
		if lot.BonusAvailable < 0 || lot.BonusConsumed < 0 || lot.BonusConsumed > quota ||
			lot.BonusAvailable != quota-lot.BonusConsumed || lot.BonusAvailable > account.NonpaidAvailable {
			return ErrRechargeProvenanceConflict
		}
		var duplicate int64
		if err := tx.Model(&AgencyFundingLot{}).Where("user_id = ? AND source_id = ? AND source_kind IN ?", userID, topup.TradeNo, []string{"payment_self", "payment_assisted"}).Count(&duplicate).Error; err != nil {
			return err
		}
		if duplicate != 0 {
			return ErrRechargeProvenanceConflict
		}
		// Equal amounts alone are not proof: reject mixed/ambiguous opening funds.
		var historical []TopUp
		if err := tx.Where("user_id = ? AND status = ? AND complete_time <= ?", userID, common.TopUpStatusSuccess, lot.CreatedAt).Limit(TopupTraceMaxUserRows + 1).Find(&historical).Error; err != nil {
			return err
		}
		if len(historical) != 1 || historical[0].Id != topupID {
			return ErrRechargeProvenanceConflict
		}
		var opening []AgencyFundingLedger
		if err := tx.Where("user_id = ? AND lot_id = ? AND source_kind = ?", userID, lotID, "provisioning_opening").Limit(2).Find(&opening).Error; err != nil {
			return err
		}
		if len(opening) != 1 || opening[0].NonpaidDelta != quota || opening[0].PaidDelta != 0 || opening[0].DebtDelta != 0 {
			return ErrRechargeProvenanceConflict
		}
		var actor User
		if err := tx.Select("id, role, status").First(&actor, actorID).Error; err != nil {
			return err
		}
		if actor.Role != common.RoleRootUser || actor.Status != common.UserStatusEnabled {
			return ErrRechargeProvenanceConflict
		}
		var allocations []AgencyFundingAllocation
		if err := lockForUpdate(tx).Where("lot_id = ?", lotID).Order("id").Find(&allocations).Error; err != nil {
			return err
		}
		left := lot.BonusConsumed
		for _, allocation := range allocations {
			if allocation.UserID != int64(userID) || allocation.NonpaidConsumed < 0 || allocation.NonpaidConsumed > left ||
				allocation.Consumed != 0 || allocation.Reserved != 0 || allocation.DebtConsumed != 0 ||
				allocation.Reversed != 0 || allocation.RevokedNonpaid != 0 || allocation.RevokedReservedDebt != 0 {
				return ErrRechargeProvenanceConflict
			}
			left -= allocation.NonpaidConsumed
		}
		if left != 0 {
			return ErrRechargeProvenanceConflict
		}
		plan = RechargeProvenancePlan{UserID: userID, TopUpID: topupID, LotID: lotID, Quota: user.Quota, UsedQuota: user.UsedQuota, PaidQuota: quota, Consumed: lot.BonusConsumed, Remaining: lot.BonusAvailable}
		var existing AgencyRechargeProvenance
		err := tx.Where("lot_id = ? OR top_up_id = ?", lotID, topupID).First(&existing).Error
		if err == nil {
			if existing.LotID != lotID || existing.TopUpID != topupID || existing.UserID != int64(userID) || existing.PaymentHash != rechargePaymentHash(topup) || existing.PaidQuota != quota {
				return ErrRechargeProvenanceConflict
			}
			plan.Hash, plan.Applied = existing.EvidenceHash, true
			if expectedHash != "" && expectedHash != plan.Hash {
				return ErrRechargeProvenanceConflict
			}
			return nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if topup.InvoiceIssuedCents != 0 || topup.InvoiceReservedCents != 0 {
			return ErrRechargeProvenanceConflict
		}
		raw, err := common.Marshal([]any{plan, account, lot, allocations, opening, rechargePaymentHash(topup)})
		if err != nil {
			return err
		}
		digest := sha256.Sum256(raw)
		plan.Hash = hex.EncodeToString(digest[:])
		if expectedHash == "" {
			return nil
		}
		if expectedHash != plan.Hash {
			return ErrRechargeProvenanceConflict
		}
		record := AgencyRechargeProvenance{LotID: lotID, TopUpID: topupID, UserID: int64(userID), PaidQuota: quota, PaymentHash: rechargePaymentHash(topup), EvidenceHash: plan.Hash, ActorID: actorID, Reason: strings.TrimSpace(reason), CreatedAtMS: time.Now().UnixMilli()}
		if err := tx.Create(&record).Error; err != nil {
			return err
		}
		after, err := common.Marshal(record)
		if err != nil {
			return err
		}
		if err := tx.Create(&AgencyAuditLog{EventID: fmt.Sprintf("recharge-provenance-%d", lotID), ActorType: "root", ActorID: int64(actorID), Action: "link_opening_recharge", ObjectType: "funding_lot", ObjectID: fmt.Sprint(lotID), RequestID: plan.Hash, Reason: record.Reason, BeforeJSON: string(raw), AfterJSON: string(after), CreatedAtMS: record.CreatedAtMS}).Error; err != nil {
			return err
		}
		plan.Applied = true
		return nil
	})
	return plan, err
}

type rechargeFundingTotal struct{ initial, consumed, remaining int64 }

func linkedRechargeFunding(db *gorm.DB, userID int, topups []TopUp) (map[string]rechargeFundingTotal, error) {
	totals := map[string]rechargeFundingTotal{}
	// Older gateways and databases remain usable until the additive table is prepared.
	if !db.Migrator().HasTable(&AgencyRechargeProvenance{}) {
		return totals, nil
	}
	var links []AgencyRechargeProvenance
	if err := db.Where("user_id = ?", userID).Find(&links).Error; err != nil {
		return nil, err
	}
	byID := make(map[int]TopUp, len(topups))
	for _, topup := range topups {
		byID[topup.Id] = topup
	}
	for _, link := range links {
		topup, included := byID[link.TopUpID]
		if !included {
			continue
		}
		var lot AgencyFundingLot
		if err := db.Where("id = ? AND user_id = ?", link.LotID, userID).First(&lot).Error; err != nil {
			return nil, err
		}
		quota, valid := topup.settledQuota()
		if !valid || link.PaymentHash != rechargePaymentHash(topup) || link.PaidQuota != quota || quota != lot.BonusInitial || lot.SourceKind != "provisioning_opening" || lot.PaidInitial != 0 {
			return nil, ErrInvoiceSourceUnavailable
		}
		left := quota
		for _, amount := range []int64{lot.BonusAvailable, lot.BonusReserved, lot.BonusConsumed, lot.BonusRevoked, lot.BonusDebtRepaid, lot.BonusExpired} {
			if amount < 0 || amount > left {
				return nil, ErrInvoiceSourceUnavailable
			}
			left -= amount
		}
		if left != 0 {
			return nil, ErrInvoiceSourceUnavailable
		}
		// Debt repayment is invoiceable only for actual model debt, never grants.
		var repaid int64
		if err := db.Model(&AgencyDebtRepayment{}).Select("COALESCE(SUM(quota - reversed_quota),0)").Where("funding_lot_id = ? AND source_kind = ?", lot.ID, "nonpaid").Where("debt_id IN (?)", db.Model(&AgencyFundingDebt{}).Select("id").Where("user_id = ? AND debt_kind = ?", userID, AgencyDebtKindModelCharge)).Scan(&repaid).Error; err != nil {
			return nil, err
		}
		if repaid < 0 || repaid > lot.BonusDebtRepaid || repaid > quota-lot.BonusConsumed {
			return nil, ErrInvoiceSourceUnavailable
		}
		totals[topup.TradeNo] = rechargeFundingTotal{initial: quota, consumed: lot.BonusConsumed + repaid, remaining: lot.BonusAvailable + lot.BonusReserved}
	}
	return totals, nil
}
