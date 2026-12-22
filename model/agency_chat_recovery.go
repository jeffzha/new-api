package model

import (
	"errors"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
	"gorm.io/gorm"
)

const (
	chatSettlementPending       = "chat_settlement:"
	AgencySettlementReceiptTask = "agency_chat_settlement_receipt"
)

type deferredChatCharge struct {
	Input        agencycontract.BillingEvent `json:"input"`
	Components   bool                        `json:"components"`
	SnapshotHash string                      `json:"snapshot_hash"`
}

// DeferAgencyChatSettlement saves only the actual, redacted billing input. A
// consume log or an abandoned reservation alone can never authorize a debit.
func DeferAgencyChatSettlement(input agencycontract.BillingEvent) error {
	if input.Endpoint != "/v1/chat/completions" || input.BusinessStatus != "success" || input.SegmentNo != 0 || input.CurrencyCode != "CNY" || input.TokenID == nil || *input.TokenID <= 0 || input.OccurredAtMS <= 0 || input.UserID <= 0 || input.FinancialChargeID == "" || input.ChargedTotalQuota < 0 || input.ChargedTotalQuota > int64(common.MaxQuota) {
		return ErrAgencyChargeConflict
	}
	hash, err := agencyOperationInputHash(input)
	if err != nil {
		return err
	}
	return runAgencyFundingTransaction(func(tx *gorm.DB) error {
		var j AgencyBillingJournal
		if err := AgencyLockForUpdate(tx).Where("charge_id = ? AND segment_no = 0", input.FinancialChargeID).First(&j).Error; err != nil {
			return err
		}
		if j.TaskID != nil || j.TokenID == nil || *j.TokenID != *input.TokenID || j.UserID != input.UserID || j.ChargeID != input.FinancialChargeID {
			return ErrAgencyChargeConflict
		}
		if j.Status == "reconcile_required" && j.LastError == chatSettlementPending+hash {
			return nil
		}
		if j.Status == "finalized" || j.Status == "partially_reversed" || j.Status == "reversed" {
			// Ambiguous commit: request acknowledgement may have failed after commit.
			var op AgencyBillingOperation
			if err := tx.Where("charge_id = ? AND segment_no = 0 AND operation = ?", j.ChargeID, "finalize").First(&op).Error; err != nil {
				return err
			}
			if op.InputHash != hash {
				return ErrAgencyChargeConflict
			}
			return queueSettlementReceipt(tx, op.OperationID, j.ChargeID)
		}
		var snap agencycontract.PricingSnapshot
		if j.Status != "reserved" || j.Revision <= 0 || j.CurrencyCode != "CNY" || common.UnmarshalJsonStr(j.PricingSnapshot, &snap) != nil || snap.FinancialChargeID != j.ChargeID || snap.UserID != j.UserID || snap.TokenID != *j.TokenID || snap.OriginModelName != input.OriginModelName {
			return ErrAgencyChargeConflict
		}
		components := len(input.Components) > 0 || common.GetEnvOrDefaultBool("AGENCY_COMPONENT_BILLING_ENABLED", false)
		if !components {
			usePlan, err := domesticCommissionChatComponentsTx(tx, &j, snap, input)
			if err != nil {
				return err
			}
			components = usePlan
		}
		snapshotHash, err := agencycontract.CanonicalHash(snap)
		if err != nil {
			return err
		}
		d := deferredChatCharge{input, components, snapshotHash}
		encoded, err := common.Marshal(d)
		if err != nil {
			return err
		}
		if len(encoded) > 65535 {
			return ErrAgencyChargeConflict
		}
		change := tx.Model(&AgencyBillingJournal{}).Where("id = ? AND version = ? AND status = ?", j.ID, j.Version, "reserved").Updates(map[string]any{"status": "reconcile_required", "last_error": chatSettlementPending + hash, "billing_basis": string(encoded), "updated_at_ms": time.Now().UnixMilli(), "version": j.Version + 1})
		if change.Error != nil {
			return change.Error
		}
		if change.RowsAffected != 1 {
			return ErrAgencyChargeConflict
		}
		return nil
	})
}

// Only the gateway's existing background wallet owner runs this pass. Locking,
// funding, commission and idempotency are shared with synchronous settlement.
func RecoverAgencyChatSettlements(limit int) error {
	var journals []AgencyBillingJournal
	if err := DB.Where("status = ? AND segment_no = 0 AND task_id IS NULL AND last_error LIKE ?", "reconcile_required", chatSettlementPending+"%").Order("updated_at_ms, id").Limit(max(1, min(limit, 50))).Find(&journals).Error; err != nil {
		return err
	}
	var failures []error
	for _, j := range journals {
		if err := recoverAgencyChatCharge(j); err != nil {
			failures = append(failures, err)
			// Move a blocked item behind other waiting work. A competing commit wins.
			res := DB.Model(&AgencyBillingJournal{}).Where("id = ? AND version = ? AND status = ?", j.ID, j.Version, "reconcile_required").UpdateColumn("updated_at_ms", time.Now().UnixMilli())
			if res.Error != nil {
				failures = append(failures, res.Error)
			}
		}
	}
	return errors.Join(failures...)
}

func recoverAgencyChatCharge(j AgencyBillingJournal) error {
	var d deferredChatCharge
	if !strings.HasPrefix(j.LastError, chatSettlementPending) || common.UnmarshalJsonStr(j.BillingBasis, &d) != nil || d.Input.FinancialChargeID != j.ChargeID || d.Input.UserID != j.UserID || d.Input.TokenID == nil || j.TokenID == nil || *j.TokenID != *d.Input.TokenID || d.Input.BusinessStatus != "success" || d.Input.Endpoint != "/v1/chat/completions" {
		return ErrAgencyChargeConflict
	}
	hash, err := agencyOperationInputHash(d.Input)
	if err != nil || j.LastError != chatSettlementPending+hash {
		return ErrAgencyChargeConflict
	}
	var token Token
	err = DB.Where("id = ?", *j.TokenID).Take(&token).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	if err == nil && (int64(token.UserId) != j.UserID || token.Key == "") {
		return ErrAgencyChargeConflict
	}
	_, err = commitAgencyWalletCharge(d.Input, token.Key, &j)
	return err
}

func queueSettlementReceipt(tx *gorm.DB, opID, chargeID string) error {
	id := strings.TrimPrefix(opID, "agency-op-")
	if len(id) != 64 {
		return ErrAgencyChargeConflict
	}
	var old SystemTask
	err := tx.Where("task_id = ?", id).Take(&old).Error
	if err == nil {
		if old.Type != AgencySettlementReceiptTask || old.Payload != chargeID {
			return ErrAgencyChargeConflict
		}
		return nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	return tx.Create(&SystemTask{TaskID: id, Type: AgencySettlementReceiptTask, Status: SystemTaskStatusPending, Payload: chargeID}).Error
}
