package agencycontract

import (
	"errors"

	"github.com/QuantumNous/new-api/common"
	"github.com/shopspring/decimal"
)

// TierNode is one immutable root-to-leaf cost boundary. SalesBPS is used only
// by the leaf that directly serves the customer.
type TierNode struct {
	AgencyID     int64
	CostBPS      int
	MinSpreadBPS int
	SalesBPS     *int
}

type TierCommissionSegment struct {
	AgencyID           int64
	TheoreticalQuota   int64
	PaidAllocatedQuota int64
	CommissionQuota    int64
}

type TierCommissionResult struct {
	CustomerChargedQuota int64
	PlatformCostQuota    int64
	PlatformMarginQuota  int64
	Segments             []TierCommissionSegment
	TotalCommissionQuota int64
}

// CalculateTieredCommission computes the conserved commission split for a
// root-to-leaf chain. Nodes must be ordered root to leaf. Each parent keeps
// the difference between its child's cost and its own cost; the leaf keeps
// sales minus its cost. Platform cost is the root-side lower boundary.
func CalculateTieredCommission(standardQuota int64, nodes []TierNode, platformCostBPS, minSpreadBPS int, paidAllocatedQuota int64, round bool) (TierCommissionResult, error) {
	return calculateTiered(standardQuota, nodes, platformCostBPS, minSpreadBPS, paidAllocatedQuota, round, nil, nil, func(bps int) (int64, error) { return applyBPS(standardQuota, bps, round) })
}

// SettleTieredCommission uses the final charge rounded directly from actual
// usage. Applying BPS to the already rounded standard quota may differ by one
// quota unit. Reject wider drift rather than silently altering the sale.
func SettleTieredCommission(standardQuota int64, nodes []TierNode, platformCostBPS, minSpreadBPS int, paidAllocatedQuota, actual int64) (TierCommissionResult, error) {
	return calculateTiered(standardQuota, nodes, platformCostBPS, minSpreadBPS, paidAllocatedQuota, true, nil, &actual, func(bps int) (int64, error) { return applyBPS(standardQuota, bps, true) })
}

// CalculateSnapshotCommission uses the original, unrounded usage basis when
// available. Both the standard amount and the sale must match the receipt.
func CalculateSnapshotCommission(event BillingEvent, snapshot PricingSnapshot) (TierCommissionResult, error) {
	nodes := make([]TierNode, len(snapshot.Hierarchy))
	for i, node := range snapshot.Hierarchy {
		nodes[i] = TierNode{AgencyID: node.AgencyID, CostBPS: node.CostBPS, MinSpreadBPS: node.MinSpreadBPS, SalesBPS: node.SalesBPS}
	}
	var exact decimal.Decimal
	if event.StandardQuotaExact != "" {
		text := event.StandardQuotaExact
		if len(text) > 96 {
			return TierCommissionResult{}, errors.New("invalid standard quota precision")
		}
		for _, c := range text {
			if (c < '0' || c > '9') && c != '.' {
				return TierCommissionResult{}, errors.New("invalid standard quota value")
			}
		}
		var err error
		exact, err = decimal.NewFromString(text)
		if err != nil || !exact.IsPositive() {
			return TierCommissionResult{}, errors.New("invalid standard quota")
		}
		standard, err := common.QuotaFromDecimalStrict(exact)
		if err != nil || int64(max(standard, 1)) != event.StandardQuota {
			return TierCommissionResult{}, errors.New("tiered standard quota mismatch")
		}
	}
	price := func(bps int) (int64, error) {
		if event.StandardQuotaExact == "" {
			return applyBPS(event.StandardQuota, bps, true)
		}
		amount, err := common.QuotaFromDecimalStrict(exact.Mul(decimal.New(int64(bps), -4)))
		if bps > 0 && amount == 0 && event.ChargedTotalQuota > 0 {
			amount = 1
		}
		return int64(amount), err
	}
	// Only legacy receipts without exact usage may use the neighbouring rounding interval.
	var roundedActual *int64
	if event.StandardQuotaExact == "" {
		roundedActual = &event.ChargedTotalQuota
	}
	result, err := calculateTiered(event.StandardQuota, nodes, snapshot.PlatformCostBPS, snapshot.MinSpreadBPS, event.PaidAllocatedQuota, true, snapshot.CustomerSalesOverrideBPS, roundedActual, price)
	if err == nil && result.CustomerChargedQuota != event.ChargedTotalQuota {
		return TierCommissionResult{}, errors.New("tiered commission charge mismatch")
	}
	return result, err
}

func calculateTiered(standardQuota int64, nodes []TierNode, platformCostBPS, minSpreadBPS int, paidAllocatedQuota int64, round bool, override *int, actual *int64, price func(int) (int64, error)) (TierCommissionResult, error) {
	if standardQuota < 0 || platformCostBPS < 0 || minSpreadBPS < 0 || paidAllocatedQuota < 0 || len(nodes) == 0 {
		return TierCommissionResult{}, errors.New("invalid tiered commission inputs")
	}
	if platformCostBPS > MaxCoefficientBPS || minSpreadBPS > MaxCoefficientBPS {
		return TierCommissionResult{}, errors.New("invalid tiered commission coefficient")
	}
	effectiveSpread := minSpreadBPS
	for _, node := range nodes {
		if node.MinSpreadBPS < 0 || node.MinSpreadBPS > MaxCoefficientBPS {
			return TierCommissionResult{}, errors.New("invalid tier minimum spread")
		}
		if node.MinSpreadBPS > effectiveSpread {
			effectiveSpread = node.MinSpreadBPS
		}
	}
	for i, node := range nodes {
		if node.AgencyID <= 0 || node.CostBPS < 0 || node.CostBPS > MaxCoefficientBPS {
			return TierCommissionResult{}, errors.New("invalid tier node")
		}
		if i > 0 && node.CostBPS < nodes[i-1].CostBPS+effectiveSpread {
			return TierCommissionResult{}, errors.New("tier cost spread is below minimum")
		}
		if i < len(nodes)-1 && node.SalesBPS != nil {
			return TierCommissionResult{}, errors.New("only leaf tier may define sales coefficient")
		}
	}
	leaf := nodes[len(nodes)-1]
	atCost := override != nil && leaf.SalesBPS != nil && *override == *leaf.SalesBPS && *override == leaf.CostBPS
	if leaf.SalesBPS == nil || (!atCost && *leaf.SalesBPS < leaf.CostBPS+effectiveSpread) || *leaf.SalesBPS > MaxCoefficientBPS {
		return TierCommissionResult{}, errors.New("leaf sales coefficient is invalid")
	}
	charged, err := price(*leaf.SalesBPS)
	if err != nil {
		return TierCommissionResult{}, err
	}
	if actual != nil && *actual != charged {
		// The unrounded standard quota lies in [standard-.5,standard+.5).
		// Only accept a neighbouring integer when its rounding interval
		// overlaps that range at the frozen sale rate. Reduce before multiplying.
		rate := int64(*leaf.SalesBPS)
		fraction := standardQuota % 10000 * rate % 10000
		up := *actual > charged && *actual-charged == 1 && fraction < 5000 && 2*fraction+rate > 10000
		down := *actual >= 0 && charged-*actual == 1 && fraction >= 5000 && 2*fraction-rate < 10000
		if standardQuota == 0 || (!up && !down) {
			return TierCommissionResult{}, errors.New("tiered commission charge mismatch")
		}
		charged = *actual
	}
	if paidAllocatedQuota > charged {
		return TierCommissionResult{}, errors.New("paid allocation exceeds charged quota")
	}
	// Round each shared boundary once. Rounding each BPS difference
	// independently can create or lose a unit. A sale at cost has no spread.
	boundary := func(bps int) (int64, error) {
		if bps == *leaf.SalesBPS {
			return charged, nil
		}
		q, err := price(bps)
		return min(q, charged), err
	}
	if platformCostBPS > nodes[0].CostBPS {
		return TierCommissionResult{}, errors.New("platform cost exceeds root agency cost")
	}
	platformCost, err := boundary(platformCostBPS)
	if err != nil {
		return TierCommissionResult{}, err
	}
	rootCost, err := boundary(nodes[0].CostBPS)
	if err != nil {
		return TierCommissionResult{}, err
	}
	platformMargin := rootCost - platformCost
	segments := make([]TierCommissionSegment, 0, len(nodes))
	// Round each price boundary once. Rounding each spread independently can
	// lose or invent a unit between adjacent tiers.
	allocated, lower := int64(0), rootCost
	paidTotal, err := CommissionForPaid(charged-rootCost, paidAllocatedQuota, charged, round)
	if err != nil {
		return TierCommissionResult{}, err
	}
	remaining := charged - rootCost
	for i, node := range nodes {
		upper := charged
		if i+1 < len(nodes) {
			upper, err = boundary(nodes[i+1].CostBPS)
			if err != nil {
				return TierCommissionResult{}, err
			}
		}
		quota := upper - lower
		if quota < 0 || quota > remaining {
			return TierCommissionResult{}, errors.New("negative tier commission")
		}
		paid := int64(0)
		if remaining > 0 {
			paid = conditionalRefundShare(paidTotal, quota, remaining)
		}
		segments = append(segments, TierCommissionSegment{AgencyID: node.AgencyID, TheoreticalQuota: quota, PaidAllocatedQuota: paid, CommissionQuota: paid})
		allocated += quota
		lower = upper
		remaining -= quota
		paidTotal -= paid
	}
	if allocated+platformMargin+platformCost != charged {
		return TierCommissionResult{}, errors.New("tier commission conservation failed")
	}
	return TierCommissionResult{CustomerChargedQuota: charged, PlatformCostQuota: platformCost, PlatformMarginQuota: platformMargin, Segments: segments, TotalCommissionQuota: allocated}, nil
}
