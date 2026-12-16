package model

import (
	"errors"
	"fmt"
	"maps"
	"math"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
)

// Distinct from ErrAgencyTaskUsagePending: an unsafe expression must never
// fall through to the legacy settle-at-reservation repair worker.
var ErrAgencyTaskExpression = errors.New("invalid agency task expression or completion usage")

// EvaluateTaskCompletionUsage overlays validated completion facts without
// modifying the submission estimate. Settlement and display share this engine.
func EvaluateTaskCompletionUsage(snap *billingexpr.BillingSnapshot, facts map[string]any) (billingexpr.TieredResult, map[string]any, error) {
	if snap == nil {
		return billingexpr.TieredResult{}, nil, fmt.Errorf("task billing snapshot is missing")
	}
	usage := make(map[string]any, len(snap.UsageFacts)+len(facts))
	maps.Copy(usage, snap.UsageFacts)
	maps.Copy(usage, facts)
	result, err := billingexpr.ComputeTieredQuotaWithRequest(snap, billingexpr.TokenParams{}, billingexpr.RequestInput{Usage: usage})
	if err == nil && (result.ActualQuotaBeforeGroup < 0 || math.IsNaN(result.ActualQuotaBeforeGroup) || math.IsInf(result.ActualQuotaBeforeGroup, 0)) {
		err = fmt.Errorf("task completion expression produced an invalid cost")
	}
	return result, usage, err
}

// Legacy tiered submissions used the zero-valued default token ratio. Only
// upgrade that shape if the task itself has the matching frozen snapshot.
func resolveAgencyTaskExpression(task *Task, basis *AgencyTaskChargeBasis, pricing agencycontract.PricingSnapshot, totalTokens *int64, facts map[string]any) error {
	bc := task.PrivateData.BillingContext
	legacy := basis.Mode == "tokens" && basis.ModelRatio == 0
	if !legacy && basis.Mode != "tiered_expr" {
		return nil
	}
	if bc == nil || bc.TieredSnapshot == nil {
		if legacy && task.Quota == 0 {
			return nil
		}
		return ErrAgencyTaskExpression
	}
	snap := bc.TieredSnapshot
	if !snap.TaskUsageBilling || snap.BillingMode != "tiered_expr" || snap.ExprString == "" ||
		snap.ExprVersion != billingexpr.ExprVersion(snap.ExprString) || snap.ExprHash != billingexpr.ExprHashString(snap.ExprString) ||
		snap.QuotaPerUnit != basis.QuotaPerUnit || (!legacy && basis.ExpressionHash != snap.ExprHash) ||
		(pricing.OriginModelName != "" && pricing.OriginModelName != snap.ModelName) || snap.GroupRatio != float64(pricing.SalesBPS)/10000 {
		return ErrAgencyTaskExpression
	}
	keys := billingexpr.UsedUsageKeys(snap.ExprString)
	actual := make(map[string]any, len(facts)+1)
	maps.Copy(actual, facts)
	// Never use the estimated token quantity as evidence of a successful bill.
	for _, key := range []string{"tokens", "total_tokens", "billed_tokens"} {
		if !keys[key] {
			continue
		}
		if task.Platform == "doubao" && keys["resolution"] {
			switch actual["resolution"] {
			case "480p", "720p", "1080p", "4k":
			default:
				return ErrAgencyTaskExpression
			}
		}
		if value, exists := facts[key]; exists {
			// The adaptor's billable quantity can exclude input tokens that
			// are part of the provider's aggregate total_tokens.
			var n float64
			switch v := value.(type) {
			case float64:
				n = v
			case int:
				n = float64(v)
			case int64:
				n = float64(v)
			default:
				return ErrAgencyTaskExpression
			}
			if n <= 0 || n > float64(common.MaxQuota) || n != math.Trunc(n) {
				return ErrAgencyTaskExpression
			}
			*totalTokens = int64(n)
		}
		if *totalTokens <= 0 || *totalTokens > int64(common.MaxQuota) {
			return ErrAgencyTaskExpression
		}
		actual[key] = float64(*totalTokens)
		task.PrivateData.SettledTokens = *totalTokens
	}
	result, usage, err := EvaluateTaskCompletionUsage(snap, actual)
	if err != nil || result.Clamp != nil || (result.ActualQuotaBeforeGroup == 0 && snap.EstimatedQuotaAfterGroup > 0) {
		return ErrAgencyTaskExpression
	}
	basis.Mode, basis.ExpressionHash, basis.ExpressionQuota = "tiered_expr", snap.ExprHash, &result.ActualQuotaBeforeGroup
	// The preconsume log keeps the estimate; the task and terminal log own
	// the final, provider-confirmed values even if the quota delta is zero.
	snap.UsageFacts, snap.EstimatedTier = usage, result.MatchedTier
	standard, err := common.QuotaRoundStrict(result.ActualQuotaBeforeGroup)
	if err != nil {
		return ErrAgencyTaskExpression
	}
	bc.AgencyStandardQuota = int64(standard)
	return nil
}
