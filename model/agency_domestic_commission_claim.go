package model

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
	"gorm.io/gorm"
)

// DomesticCommissionClaim is a source-side assignment, not a payout receipt.
// The original event uniquely identifies a committed charge and segment. The
// immutable source payload supplies the exact payees, amounts and funding.
type DomesticCommissionClaim struct {
	EventID        string `gorm:"size:128;primaryKey"`
	ChargeID       string `gorm:"size:128;not null;uniqueIndex:uidx_agency_dcc_charge"`
	UserID         int64  `gorm:"not null"`
	SourceHash     string `gorm:"size:64;not null"`
	EvidenceHash   string `gorm:"size:64;not null"`
	CutoverVersion int64  `gorm:"not null"`
	EffectiveAtMS  int64  `gorm:"not null"`
}

func (DomesticCommissionClaim) TableName() string {
	return AgencyTablePrefix + "domestic_commission_claims"
}

// Older workers only lease pending/retry/claimed. Keep assigned work visible
// to compatible consumers without letting an old worker repeatedly lease it.
const (
	DomesticCommissionDeliveryPending = "commission_pending"
	DomesticCommissionDeliveryRetry   = "commission_retry"
	DomesticCommissionDeliveryClaimed = "commission_claimed"
)

func DomesticCommissionDeliveryStatus(tx *gorm.DB, event agencycontract.BillingEvent) (string, error) {
	assigned, err := DomesticCommissionAssigned(tx, event)
	if err != nil {
		return "", err
	}
	if assigned {
		return DomesticCommissionDeliveryPending, nil
	}
	return "pending", nil
}

// ReviewDomesticCommissionClaim is a read-only diagnostic for a finalized
// charge. Ownership is only assigned from a plan at settlement time.
func ReviewDomesticCommissionClaim(ctx context.Context, db *gorm.DB, claim DomesticCommissionClaim) error {
	if db == nil || os.Getenv("OPS_GATEWAY_ID") != "gateway-production" {
		return errors.New("domestic commission review is disabled")
	}
	if claim.EventID == "" || len(claim.EventID) > 128 || strings.TrimSpace(claim.EventID) != claim.EventID ||
		claim.ChargeID == "" || len(claim.ChargeID) > 128 || strings.TrimSpace(claim.ChargeID) != claim.ChargeID ||
		claim.UserID <= 0 || !validCommissionDigest(claim.SourceHash) ||
		!validCommissionDigest(claim.EvidenceHash) || claim.CutoverVersion <= 0 || claim.EffectiveAtMS <= 0 {
		return errors.New("invalid domestic commission claim")
	}
	if err := ValidateDomesticCommissionClaims(db.WithContext(ctx)); err != nil {
		return err
	}
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Delivery -> journal is also the lock order in the Hub consumer.
		var delivery AgencyEventDelivery
		if err := AgencyLockForUpdate(tx).Where("event_id = ?", claim.EventID).First(&delivery).Error; err != nil {
			return err
		}
		var journal AgencyBillingJournal
		if err := AgencyLockForUpdate(tx).Where("charge_id = ? AND segment_no = 0", claim.ChargeID).First(&journal).Error; err != nil {
			return err
		}
		var previous DomesticCommissionClaim
		err := AgencyLockForUpdate(tx).Where("event_id = ?", claim.EventID).Take(&previous).Error
		if err == nil {
			if previous != claim {
				return errors.New("domestic commission claim conflicts with committed ownership")
			}
			return nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if delivery.Status != "pending" || delivery.Attempts != 0 || journal.Status != "finalized" || journal.ChargeID != claim.ChargeID ||
			journal.UserID != claim.UserID || journal.CurrencyCode != "CNY" || journal.ReversedQuota != 0 {
			return errors.New("domestic charge already projected or not eligible for assignment")
		}
		var outbox AgencyBillingOutbox
		if err := tx.Where("event_id = ?", claim.EventID).Take(&outbox).Error; err != nil {
			return err
		}
		var event agencycontract.BillingEvent
		if err := common.Unmarshal([]byte(outbox.Payload), &event); err != nil {
			return err
		}
		if outbox.EventID != claim.EventID || outbox.PayloadHash != claim.SourceHash ||
			AgencyComponentKey(outbox.Payload) != claim.SourceHash || event.EventID != claim.EventID ||
			event.EventType != "agency.billing_finalized" || event.FinancialChargeID != claim.ChargeID ||
			event.SegmentNo != 0 || event.UserID != claim.UserID || event.CurrencyCode != "CNY" || !event.FinancialFinal ||
			event.AgencyID == nil || *event.AgencyID <= 0 || event.BillingStatus != "finalized" || event.BusinessStatus != "success" ||
			len(event.CommissionSplits) != 0 || // v2 multi-tier producer is outside this rehearsal.
			event.SchemaVersion != agencycontract.ComponentSchemaVersion || !event.CommissionEligible || event.CommissionAmountMicros <= 0 ||
			event.JournalRevision != journal.Revision || event.OccurredAtMS < claim.EffectiveAtMS ||
			outbox.OperationID != event.OperationID || outbox.EventKind != event.EventType || outbox.UserID != event.UserID ||
			event.MoneySeq <= 0 || outbox.MoneySeq != event.MoneySeq || event.EventCount != 1 || outbox.EventCount != 1 ||
			event.EventIndex != 0 || outbox.EventIndex != 0 {
			return errors.New("domestic commission claim does not match original settlement")
		}
		if err := agencycontract.ValidateBillingComponents(event); err != nil {
			return err
		}
		var operation AgencyBillingOperation
		if err := tx.Where("charge_id = ? AND segment_no = 0 AND revision = ? AND operation_id = ?",
			claim.ChargeID, event.JournalRevision, event.OperationID).Take(&operation).Error; err != nil {
			return err
		}
		if operation.Operation != "finalize" || operation.CommittedResult != outbox.Payload || operation.MoneySeq != event.MoneySeq || operation.EventCount != 1 {
			return errors.New("domestic commission claim does not match committed operation")
		}
		for _, table := range []any{&AgencySourceEvent{}, &AgencyCommissionJob{}, &AgencyCommissionLedger{}} {
			var count int64
			if err := tx.Model(table).Where("event_id = ?", claim.EventID).Count(&count).Error; err != nil {
				return err
			}
			if count != 0 {
				return fmt.Errorf("domestic commission already handled by Gateway: %T", table)
			}
		}
		return nil
	})
}

func validCommissionDigest(value string) bool {
	return len(value) == 64 && !strings.ContainsFunc(value, func(r rune) bool {
		return !(r >= 'a' && r <= 'f' || r >= '0' && r <= '9')
	})
}

// DomesticCommissionAssigned follows the original event for every refund.
// Do not gate the lookup with the enrollment configuration: the fence must
// survive removing the configuration and changing the current agency mapping.
func DomesticCommissionAssigned(tx *gorm.DB, event agencycontract.BillingEvent) (bool, error) {
	if event.CurrencyCode != "CNY" || event.SchemaVersion != agencycontract.ComponentSchemaVersion || event.SegmentNo != 0 {
		return false, nil
	}
	original := event.EventID
	if event.EventType != "agency.billing_finalized" {
		original = event.OriginalEventID
	}
	if original == "" {
		return false, nil
	}
	var claim DomesticCommissionClaim
	err := AgencyLockForUpdate(tx).Where("event_id = ?", original).Take(&claim).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if claim.EventID != original || claim.ChargeID != event.FinancialChargeID || claim.UserID != event.UserID {
		return false, errors.New("domestic commission event does not match original claim")
	}
	return true, nil
}
