package agencycontract

import (
	"github.com/stretchr/testify/require"
	"testing"
)

func TestCalculateTieredCommissionConservesCustomerChargeLessPlatformCost(t *testing.T) {
	sales := 9000
	result, err := CalculateTieredCommission(10000, []TierNode{{AgencyID: 1, CostBPS: 7000}, {AgencyID: 2, CostBPS: 8000, SalesBPS: &sales}}, 6000, 500, 900, true)
	require.NoError(t, err)
	require.Equal(t, int64(9000), result.CustomerChargedQuota)
	require.Equal(t, int64(6000), result.PlatformCostQuota)
	require.Equal(t, int64(1000), result.PlatformMarginQuota)
	require.Len(t, result.Segments, 2)
	require.Equal(t, int64(1000), result.Segments[0].TheoreticalQuota)
	require.Equal(t, int64(1000), result.Segments[1].TheoreticalQuota)
	require.Equal(t, int64(2000), result.TotalCommissionQuota)
}

func TestCalculateTieredCommissionRejectsInvalidSpread(t *testing.T) {
	sales := 9000
	_, err := CalculateTieredCommission(10000, []TierNode{{AgencyID: 1, CostBPS: 7000}, {AgencyID: 2, CostBPS: 7200, SalesBPS: &sales}}, 6000, 500, 0, true)
	require.ErrorContains(t, err, "spread")
}

func TestCalculateTieredCommissionUsesStrictestNodeSpread(t *testing.T) {
	sales := 9500
	_, err := CalculateTieredCommission(10000, []TierNode{{AgencyID: 1, CostBPS: 7000, MinSpreadBPS: 500}, {AgencyID: 2, CostBPS: 7800, MinSpreadBPS: 1000, SalesBPS: &sales}}, 6000, 0, 0, true)
	require.ErrorContains(t, err, "spread")
}

func TestValidateCommissionSplitsRequiresEnvelopeTotals(t *testing.T) {
	event := BillingEvent{
		SchemaVersion:              ComponentSchemaVersion,
		EventType:                  "agency.billing_finalized",
		CommissionEligible:         true,
		TheoreticalCommissionQuota: 300,
		CommissionQuota:            270,
		CommissionAmountMicros:     270,
		CommissionSplits: []CommissionSplit{
			{AgencyID: 1, Depth: 1, CostBPS: 7000, TheoreticalQuota: 100, CommissionQuota: 90, CommissionAmountMicros: 90},
			{AgencyID: 2, Depth: 2, CostBPS: 8000, TheoreticalQuota: 200, CommissionQuota: 180, CommissionAmountMicros: 180},
		},
	}
	require.NoError(t, ValidateCommissionSplits(event))
	event.CommissionSplits[1].CommissionQuota++
	require.ErrorContains(t, ValidateCommissionSplits(event), "totals mismatch")
}

func TestTierSettlementRoundedUsageBoundaries(t *testing.T) {
	sale := 5200
	nodes := []TierNode{{AgencyID: 1, CostBPS: 4700}, {AgencyID: 2, CostBPS: 5200, SalesBPS: &sale}}
	for _, tc := range []struct{ standard, charged, root int64 }{{7712, 4010, 3625}, {1, 0, 0}, {3, 1, 1}, {26, 13, 12}, {24, 13, 11}} {
		result, err := SettleTieredCommission(tc.standard, nodes, 0, 0, tc.charged, tc.charged)
		require.NoError(t, err)
		require.Equal(t, tc.root, result.PlatformMarginQuota)
		require.Equal(t, tc.charged-tc.root, result.Segments[0].CommissionQuota)
		require.Zero(t, result.Segments[1].CommissionQuota)
	}
	for _, q := range []int64{51, 53, 54, -1} {
		_, err := SettleTieredCommission(100, nodes, 0, 0, 0, q)
		require.Error(t, err)
	}
	_, err := SettleTieredCommission(100, nodes, 0, 0, 53, 52)
	require.Error(t, err)
	sale = 7000
	result, err := SettleTieredCommission(35, nodes, 4000, 0, 0, 25)
	require.NoError(t, err)
	require.EqualValues(t, 25, result.PlatformCostQuota+result.PlatformMarginQuota+result.TotalCommissionQuota)
	require.Zero(t, result.Segments[0].CommissionQuota+result.Segments[1].CommissionQuota)
}

func TestTieredCommissionUsesActualPaymentAndRoundedPriceBoundaries(t *testing.T) {
	for _, tc := range []struct {
		base             int64
		sale             int
		paid, root, leaf int64
	}{
		{10000, 10886, 10886, 672, 1814}, {10004, 9526, 9530, 673, 454}, {200, 10886, 218, 13, 37}, {10000, 9526, 4763, 336, 227}, {10000, 10886, 0, 0, 0},
	} {
		tiers := []TierNode{{AgencyID: 1, CostBPS: 8400}, {AgencyID: 2, CostBPS: 9072, SalesBPS: &tc.sale}}
		result, err := CalculateTieredCommission(tc.base, tiers, 8000, 0, tc.paid, true)
		require.NoError(t, err)
		require.Equal(t, tc.root, result.Segments[0].CommissionQuota)
		require.Equal(t, tc.leaf, result.Segments[1].CommissionQuota)
		_, err = CalculateTieredCommission(tc.base, tiers, 8000, 0, result.CustomerChargedQuota+1, true)
		require.Error(t, err)
	}
}

func TestFrozenTierPricesAndCustomerAtCost(t *testing.T) {
	sale := 10886
	snap := PricingSnapshot{MinSpreadBPS: 200, PlatformCostBPS: 8000, Hierarchy: []PricingTierNode{{AgencyID: 1, CostBPS: 8400}, {AgencyID: 2, CostBPS: 9072, SalesBPS: &sale}}}
	event := BillingEvent{StandardQuota: 5006, StandardQuotaExact: "5005.5", ChargedTotalQuota: 5449, PaidAllocatedQuota: 5449}
	result, err := CalculateSnapshotCommission(event, snap)
	require.NoError(t, err)
	require.EqualValues(t, 336, result.Segments[0].CommissionQuota)
	require.EqualValues(t, 908, result.Segments[1].CommissionQuota)
	event.StandardQuotaExact = "5006.5"
	_, err = CalculateSnapshotCommission(event, snap)
	require.Error(t, err)
	event = BillingEvent{StandardQuota: 10000, ChargedTotalQuota: 9072, PaidAllocatedQuota: 9072}
	sale = 9072
	_, err = CalculateSnapshotCommission(event, snap)
	require.Error(t, err)
	snap.CustomerSalesOverrideBPS = &sale
	result, err = CalculateSnapshotCommission(event, snap)
	require.NoError(t, err)
	require.EqualValues(t, 672, result.Segments[0].CommissionQuota)
	require.Zero(t, result.Segments[1].CommissionQuota)
}
