package model

import (
	"context"
	"errors"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

// TopupTrace is a read-only projection. Unknown historical evidence is never
// replaced with current payment configuration or inferred from a log amount.
type TopupTrace struct {
	TopUpID              int    `json:"topup_id"`
	UserID               int    `json:"user_id"`
	TradeNo              string `json:"trade_no"`
	Provider             string `json:"provider"`
	Method               string `json:"method"`
	PaidAt               int64  `json:"paid_at"`
	PaymentReference     string `json:"payment_reference"`
	PaymentTransactionID string `json:"payment_transaction_id"`
	PaymentMerchantOrder string `json:"payment_merchant_order"`
	PaymentMerchantID    string `json:"payment_merchant_id"`
	WechatTransactionID  string `json:"wechat_transaction_id"`
	WechatMerchantOrder  string `json:"wechat_merchant_order"`
	WechatMerchantID     string `json:"wechat_merchant_id"`
	EvidenceStatus       string `json:"evidence_status"`
	Currency             string `json:"currency"`
	PaidCents            *int64 `json:"paid_cents"`
	ConsumedCents        *int64 `json:"consumed_cents"`
	RemainingCents       *int64 `json:"remaining_cents"`
	IssuedCents          int64  `json:"issued_cents"`
	ReservedCents        int64  `json:"reserved_cents"`
	UninvoicedCents      *int64 `json:"uninvoiced_cents"`
	AvailableCents       *int64 `json:"available_cents"`
	AllocationBasis      string `json:"allocation_basis"`
	AllocationIssue      string `json:"allocation_issue,omitempty"`
}

const TopupTraceMaxUserRows = 10000

var ErrTopupTraceTooLarge = errors.New("单个用户充值记录超过 10000 笔，请联系管理员分批核对，未生成不完整账单")

func NewTopupPaymentTrace(topup *TopUp) TopupTrace {
	trace := TopupTrace{TopUpID: topup.Id, UserID: topup.UserId, TradeNo: topup.TradeNo,
		Provider: topup.PaymentProvider, Method: topup.PaymentMethod, PaidAt: topup.CompleteTime,
		EvidenceStatus: "not_recorded"}
	var payment TopupPaymentSnapshot
	if strings.TrimSpace(topup.PaymentSnapshot) == "" {
		trace.AllocationIssue = "payment_snapshot_missing"
	} else if common.UnmarshalJsonStr(topup.PaymentSnapshot, &payment) != nil {
		trace.AllocationIssue = "payment_snapshot_invalid"
	} else {
		trace.PaymentReference, trace.Currency = payment.PaymentReference, payment.CurrencyCode
		switch {
		case strings.ToUpper(strings.TrimSpace(payment.CurrencyCode)) != "CNY":
			trace.AllocationIssue = "non_cny_payment"
		case strings.TrimSpace(payment.PaymentReference) == "":
			trace.AllocationIssue = "payment_reference_missing"
		default:
			trace.AllocationIssue = "payment_amount_invalid"
		}
	}
	if trace.Provider == PaymentProviderEpay && trace.Method == "wxpay" {
		trace.WechatMerchantOrder = trace.PaymentReference
	}
	if _, paid, verified := invoicePaymentCents(topup); verified {
		trace.PaidCents = &paid
		trace.AllocationIssue = ""
	}
	return trace
}

func GetTopupTraces(ctx context.Context, userID int) ([]TopupTrace, error) {
	var result []TopupTrace
	err := DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var user User
		if err := tx.Select("id, billing_mode").First(&user, userID).Error; err != nil {
			return err
		}
		var topups []TopUp
		if err := tx.Where("user_id = ? AND status = ?", userID, common.TopUpStatusSuccess).
			Order("id asc").Limit(TopupTraceMaxUserRows + 1).Find(&topups).Error; err != nil {
			return err
		}
		if len(topups) > TopupTraceMaxUserRows {
			return ErrTopupTraceTooLarge
		}
		eligible, err := invoiceEligibleCentsByTopUp(tx, userID, topups, false)
		if err != nil {
			return err
		}
		var lots []struct {
			SourceID                                                string
			Initial, Available, Reserved, Consumed, Revoked, Repaid int64
		}
		if user.BillingMode == AgencyDurableBillingMode {
			if err := tx.Model(&AgencyFundingLot{}).
				Select("source_id, SUM(paid_initial) AS initial, SUM(paid_available) AS available, SUM(paid_reserved) AS reserved, SUM(paid_consumed) AS consumed, SUM(paid_revoked) AS revoked, SUM(paid_debt_repaid) AS repaid").
				Where("user_id = ? AND source_kind IN ?", userID, []string{"payment_self", "payment_assisted"}).
				Group("source_id").Scan(&lots).Error; err != nil {
				return err
			}
		}
		remainingBySource := make(map[string]struct{ initial, remaining int64 }, len(lots))
		for _, lot := range lots {
			left := lot.Initial
			for _, value := range []int64{lot.Available, lot.Reserved, lot.Consumed, lot.Revoked, lot.Repaid} {
				if value < 0 || value > left {
					return ErrInvoiceSourceUnavailable
				}
				left -= value
			}
			if lot.Initial <= 0 || left != 0 {
				return ErrInvoiceSourceUnavailable
			}
			remainingBySource[lot.SourceID] = struct{ initial, remaining int64 }{lot.Initial, lot.Available + lot.Reserved}
		}
		if user.BillingMode == AgencyDurableBillingMode {
			linked, err := linkedRechargeFunding(tx, userID, topups)
			if err != nil {
				return err
			}
			for source, total := range linked {
				if _, duplicate := remainingBySource[source]; duplicate {
					return ErrInvoiceSourceUnavailable
				}
				remainingBySource[source] = struct{ initial, remaining int64 }{total.initial, total.remaining}
			}
		}
		result = make([]TopupTrace, 0, len(topups))
		for i := range topups {
			topup := &topups[i]
			trace := NewTopupPaymentTrace(topup)
			trace.IssuedCents, trace.ReservedCents = topup.InvoiceIssuedCents, topup.InvoiceReservedCents
			trace.AllocationBasis = "unavailable"
			if trace.PaidCents != nil {
				trace.AllocationIssue = "funding_record_missing"
				if _, valid := topup.settledQuota(); !valid {
					trace.AllocationIssue = "credited_quota_missing"
				}
				paid := *trace.PaidCents
				if consumed, ok := eligible[topup.Id]; ok {
					remaining := paid - consumed
					if user.BillingMode == AgencyDurableBillingMode {
						lot, found := remainingBySource[topup.TradeNo]
						if !found {
							return ErrInvoiceSourceUnavailable
						}
						var valid bool
						remaining, valid = invoiceProratedCents(paid, lot.remaining, lot.initial)
						if !valid {
							return ErrInvoiceSourceUnavailable
						}
					}
					// A later refund may reduce consumption below a previously issued
					// invoice. Keep historical evidence visible without granting credit.
					uninvoiced := max(consumed-trace.IssuedCents, 0)
					available := max(uninvoiced-trace.ReservedCents, 0)
					trace.ConsumedCents, trace.RemainingCents = &consumed, &remaining
					trace.AvailableCents, trace.UninvoicedCents = &available, &uninvoiced
					trace.AllocationBasis = "legacy_reconstruction"
					trace.AllocationIssue = ""
					if user.BillingMode == AgencyDurableBillingMode {
						trace.AllocationBasis = "funding_ledger"
					}
				}
			}
			result = append(result, trace)
		}
		return nil
	})
	return result, err
}

func GetTopupTrace(ctx context.Context, userID int, tradeNo string) (*TopupTrace, error) {
	traces, err := GetTopupTraces(ctx, userID)
	if err != nil {
		return nil, err
	}
	for i := range traces {
		if traces[i].TradeNo == tradeNo {
			return &traces[i], nil
		}
	}
	return nil, gorm.ErrRecordNotFound
}
