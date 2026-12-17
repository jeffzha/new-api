package agencycontract

import "errors"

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
	return calculateTiered(standardQuota, nodes, platformCostBPS, minSpreadBPS, paidAllocatedQuota, round, nil)
}

// SettleTieredCommission uses the final charge rounded directly from actual
// usage. Applying BPS to the already rounded standard quota may differ by one
// quota unit. Reject wider drift rather than silently altering the sale.
func SettleTieredCommission(standardQuota int64, nodes []TierNode, platformCostBPS, minSpreadBPS int, paidAllocatedQuota, actual int64) (TierCommissionResult, error) {
	return calculateTiered(standardQuota, nodes, platformCostBPS, minSpreadBPS, paidAllocatedQuota, true, &actual)
}

func calculateTiered(standardQuota int64, nodes []TierNode, platformCostBPS, minSpreadBPS int, paidAllocatedQuota int64, round bool, actual *int64) (TierCommissionResult, error) {
	if standardQuota < 0 || platformCostBPS < 0 || minSpreadBPS < 0 || paidAllocatedQuota < 0 || len(nodes) == 0 || paidAllocatedQuota > standardQuota {
		return TierCommissionResult{}, errors.New("invalid tiered commission inputs")
	}
	if platformCostBPS > MaxCoefficientBPS || minSpreadBPS > MaxCoefficientBPS {
		return TierCommissionResult{}, errors.New("invalid tiered commission coefficient")
	}
	effectiveSpread := minSpreadBPS
	for _, node := range nodes {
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
	if leaf.SalesBPS == nil || *leaf.SalesBPS < leaf.CostBPS+effectiveSpread || *leaf.SalesBPS > MaxCoefficientBPS {
		return TierCommissionResult{}, errors.New("leaf sales coefficient is invalid")
	}
	charged, err := applyBPS(standardQuota, *leaf.SalesBPS, round)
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
		q, err := applyBPS(standardQuota, bps, round)
		return min(q, charged), err
	}
	if platformCostBPS > nodes[0].CostBPS {
		return TierCommissionResult{}, errors.New("platform cost exceeds root agency cost")
	}
	platformCost, err := boundary(platformCostBPS)
	if err != nil {
		return TierCommissionResult{}, err
	}
	lower, err := boundary(nodes[0].CostBPS)
	if err != nil {
		return TierCommissionResult{}, err
	}
	platformMargin := lower - platformCost
	segments := make([]TierCommissionSegment, 0, len(nodes))
	allocated := int64(0)
	for i, node := range nodes {
		upper := charged
		if i+1 < len(nodes) {
			upper, err = boundary(nodes[i+1].CostBPS)
			if err != nil {
				return TierCommissionResult{}, err
			}
		}
		quota := upper - lower
		lower = upper
		if quota < 0 {
			return TierCommissionResult{}, errors.New("negative tier commission")
		}
		paid, err := CommissionForPaid(quota, paidAllocatedQuota, charged, round)
		if err != nil {
			return TierCommissionResult{}, err
		}
		segments = append(segments, TierCommissionSegment{AgencyID: node.AgencyID, TheoreticalQuota: quota, PaidAllocatedQuota: paid, CommissionQuota: paid})
		allocated += quota
	}
	if allocated+platformMargin+platformCost != charged {
		return TierCommissionResult{}, errors.New("tier commission conservation failed")
	}
	return TierCommissionResult{CustomerChargedQuota: charged, PlatformCostQuota: platformCost, PlatformMarginQuota: platformMargin, Segments: segments, TotalCommissionQuota: allocated}, nil
}
