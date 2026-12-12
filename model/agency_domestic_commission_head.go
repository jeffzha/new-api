package model

import (
	"context"
	"errors"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
	"gorm.io/gorm"
)

// DomesticCommissionHead covers committed source operations, including a
// refund still waiting for its OPS delivery. It is not a payment instruction.
type DomesticCommissionHead struct {
	Claim        DomesticCommissionClaim
	Revision     int64
	TimelineHash string
}

// WithDomesticCommissionHead keeps the source journal locked until check
// returns. The caller must finish its local decision before returning. SQLite
// lacks a row lock, so this entry point is intentionally unavailable there.
// Neither this check nor its lock constitutes a bank payment guarantee.
func WithDomesticCommissionHead(ctx context.Context, db *gorm.DB, eventID string, check func(DomesticCommissionHead) error) error {
	if db == nil || (db.Dialector.Name() != "postgres" && db.Dialector.Name() != "mysql") || check == nil || eventID == "" {
		return errors.New("domestic commission head requires a locking source transaction")
	}
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var head DomesticCommissionHead
		if err := tx.Where("event_id = ?", eventID).Take(&head.Claim).Error; err != nil {
			return err
		}
		var journal AgencyBillingJournal
		if err := AgencyLockForUpdate(tx).Where("charge_id = ? AND segment_no = 0", head.Claim.ChargeID).Take(&journal).Error; err != nil {
			return err
		}
		if journal.UserID != head.Claim.UserID || journal.CurrencyCode != "CNY" ||
			(journal.Status != "finalized" && journal.Status != "partially_reversed" && journal.Status != "reversed") {
			return errors.New("domestic commission journal does not match assignment")
		}
		// Current reads on MySQL matter: the immutable claim was fetched before
		// taking the journal lock, potentially establishing an earlier snapshot.
		var operations []AgencyBillingOperation
		if err := AgencyLockForUpdate(tx).Where("charge_id = ? AND segment_no = 0 AND operation IN ?", head.Claim.ChargeID,
			[]string{"finalize", "reverse"}).Order("revision ASC").Limit(65).Find(&operations).Error; err != nil {
			return err
		}
		if len(operations) == 0 || len(operations) > 64 {
			return errors.New("domestic commission source timeline requires review")
		}
		var hashes strings.Builder
		for i, operation := range operations {
			var event agencycontract.BillingEvent
			if err := common.Unmarshal([]byte(operation.CommittedResult), &event); err != nil {
				return err
			}
			hash := AgencyComponentKey(operation.CommittedResult)
			if event.SchemaVersion != agencycontract.ComponentSchemaVersion || event.CurrencyCode != "CNY" ||
				event.FinancialChargeID != head.Claim.ChargeID || event.UserID != head.Claim.UserID || event.SegmentNo != 0 ||
				event.OperationID != operation.OperationID || event.JournalRevision != operation.Revision ||
				event.EventCount != 1 || operation.EventCount != 1 || event.EventIndex != 0 || event.MoneySeq != operation.MoneySeq ||
				(i == 0 && (operation.Operation != "finalize" || event.EventType != "agency.billing_finalized" || event.EventID != head.Claim.EventID || hash != head.Claim.SourceHash)) ||
				(i > 0 && (head.Revision != operation.Revision-1 || operation.Operation != "reverse" || event.EventType != "agency.billing_reversed" || event.OriginalEventID != head.Claim.EventID)) {
				return errors.New("domestic commission source timeline is inconsistent")
			}
			hashes.WriteString(hash)
			head.Revision = operation.Revision
		}
		if head.Revision != journal.Revision {
			return errors.New("domestic commission source timeline is incomplete")
		}
		head.TimelineHash = AgencyComponentKey(hashes.String())
		return check(head)
	})
}
