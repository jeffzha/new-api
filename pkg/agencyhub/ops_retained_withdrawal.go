package agencyhub

import (
	"errors"
	"os"
	"strconv"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"gorm.io/gorm"
)

func retainedOpsWithdrawalsEnabled() bool {
	return os.Getenv("AGENCY_HUB_RETAINED_WITHDRAWALS_ENABLED") == "true" && os.Getenv("OPS_GATEWAY_ID") == "gateway-production"
}

// requireRetainedOpsWithdrawal only authorizes continuing a source order.
// The bridge still applies the original version, lease, evidence and payment
// checks. It must not be used to enable writes in the browser or create orders.
func requireRetainedOpsWithdrawal(tx *gorm.DB, writer model.AgencyOpsWriterState, w model.AgencyWithdrawal) error {
	denied := errors.New("source financial writer inactive for this withdrawal")
	if !retainedOpsWithdrawalsEnabled() ||
		writer.Mode != model.AgencyWriterOpsSingle || writer.LastCommandID == "" || w.CurrencyCode != "CNY" || w.AmountMicros <= 0 {
		return denied
	}
	switch w.Status {
	case "submitted", "reviewing", "approved", "paying", "payment_unknown", "on_hold":
	default:
		return denied
	}
	var receipt model.AgencyOpsWriterTransition
	if err := tx.Where("command_id = ? AND target_mode = ? AND resulting_fence_version = ?", writer.LastCommandID, writer.Mode, writer.FenceVersion).First(&receipt).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return denied
		}
		return err
	}
	if w.CreatedAtMS <= 0 || w.CreatedAtMS >= receipt.CreatedAtMS {
		return denied
	}
	var evidence struct {
		RetainedWithdrawals map[string]struct {
			AgencyID     string `json:"agencyId"`
			RequestNo    string `json:"requestNo"`
			Currency     string `json:"currency"`
			AmountMicros string `json:"amountMicros"`
		} `json:"retainedWithdrawalsV1"`
	}
	if err := common.UnmarshalJsonStr(receipt.EvidenceJSON, &evidence); err != nil {
		return denied
	}
	order, ok := evidence.RetainedWithdrawals[strconv.FormatInt(w.ID, 10)]
	if !ok || order.AgencyID != strconv.FormatInt(w.AgencyID, 10) || w.RequestNo == "" || order.RequestNo != w.RequestNo ||
		order.Currency != w.CurrencyCode || order.AmountMicros != strconv.FormatInt(w.AmountMicros, 10) {
		return denied
	}
	var balance model.AgencyCommissionBalance
	if err := model.AgencyLockForUpdate(tx).Where("agency_id = ? AND currency_code = ?", w.AgencyID, w.CurrencyCode).First(&balance).Error; err != nil {
		return err
	}
	// Verify the reserved amount still covers the original orders in this
	// currency. Other withdrawals cannot make an unfunded order eligible.
	var orderAmounts []int64
	if err := tx.Model(&model.AgencyWithdrawal{}).Where("agency_id = ? AND currency_code = ? AND status IN ?", w.AgencyID, w.CurrencyCode,
		[]string{"submitted", "reviewing", "approved", "paying", "payment_unknown", "on_hold"}).Limit(1001).Pluck("amount_micros", &orderAmounts).Error; err != nil {
		return err
	}
	if len(orderAmounts) == 0 || len(orderAmounts) > 1000 {
		return denied
	}
	remaining := balance.LockedMicros
	for _, amount := range orderAmounts {
		if amount <= 0 || remaining < amount {
			return denied
		}
		remaining -= amount
	}
	if remaining != 0 {
		return denied
	}
	return nil
}
