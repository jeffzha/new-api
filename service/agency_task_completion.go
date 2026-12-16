package service

import (
	"context"
	"errors"
	"fmt"

	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
)

func isAgencyExpressionTask(task *model.Task) bool {
	bc := task.PrivateData.BillingContext
	return task.CNBillingKey == "" && bc != nil && bc.AgencyPricing != nil && bc.ProviderBilling == nil && bc.TieredSnapshot != nil && bc.TieredSnapshot.TaskUsageBilling
}

// FinalizeImmediateAgencyTask follows the same receipt path as a terminal poll.
func FinalizeImmediateAgencyTask(ctx context.Context, task *model.Task, result *relaycommon.TaskInfo) error {
	if task == nil || result == nil || (task.Status != model.TaskStatusSuccess && task.Status != model.TaskStatusFailure) || !isAgencyExpressionTask(task) || !model.IsAgencyDurableUser(task.UserId) {
		return nil
	}
	return completeAgencyTaskBilling(ctx, task, task.Status, int64(result.TotalTokens), result.UsageFacts)
}

func completeAgencyTaskBilling(ctx context.Context, task *model.Task, expectedStatus model.TaskStatus, totalTokens int64, facts map[string]any) error {
	result, err := model.CompleteAgencyTaskWithUsage(task, expectedStatus, totalTokens, facts)
	if err != nil {
		// Legacy providers without final usage may settle at the held quota.
		// Invalid or incomplete expressions deliberately never use this fallback.
		tiered := task.PrivateData.BillingContext != nil && task.PrivateData.BillingContext.TieredSnapshot != nil
		if !tiered && errors.Is(err, model.ErrAgencyTaskUsagePending) && task.Status == model.TaskStatusSuccess {
			if settleErr := ensureAgencyTaskFinalUsage(task, int64(task.Quota)); settleErr == nil {
				logger.LogInfo(ctx, fmt.Sprintf("agency task %s finalized at charged quota without provider usage", task.TaskID))
				return nil
			} else {
				chargeID := ""
				if task.PrivateData.BillingContext != nil {
					chargeID = task.PrivateData.BillingContext.AgencyChargeID
				}
				logger.LogError(ctx, fmt.Sprintf("agency task settlement failed task=%s charge=%s path=charged-quota journal_status=unknown error=%v", task.TaskID, chargeID, settleErr))
			}
		}
		reason := "terminal_settlement_failed"
		if errors.Is(err, model.ErrAgencyTaskExpression) {
			reason = "expression_usage_invalid"
			// Preserve the provider result for the customer even when its usage
			// cannot be valued. Never turn missing usage into a free success.
			if expectedStatus != task.Status && isAgencyExpressionTask(task) {
				won, saveErr := task.UpdateWithStatus(expectedStatus)
				if saveErr != nil {
					return saveErr
				}
				if !won {
					return err
				}
				finalizeOpsTaskReservation(task)
			}
		} else if errors.Is(err, model.ErrAgencyTaskUsagePending) {
			reason = "final_usage_pending"
		} else if errors.Is(err, model.ErrAgencyChargeConflict) {
			reason = "terminal_conflict"
		}
		if markErr := model.MarkAgencyTaskReconcileRequired(task, reason); markErr != nil {
			logger.LogError(ctx, fmt.Sprintf("agency task %s reconciliation marker failed: %v", task.TaskID, markErr))
		}
		chargeID := ""
		if task.PrivateData.BillingContext != nil {
			chargeID = task.PrivateData.BillingContext.AgencyChargeID
		}
		logger.LogError(ctx, fmt.Sprintf("agency task settlement failed task=%s charge=%s path=normal expected_status=%s error=%v", task.TaskID, chargeID, expectedStatus, err))
		return err
	}
	if result.Changed && expectedStatus != task.Status && isAgencyExpressionTask(task) {
		recordTaskUpstreamBalanceFailure(task)
		finalizeOpsTaskReservation(task)
	}
	if result.Changed && result.QuotaDelta != 0 {
		recordTaskQuotaAdjustment(ctx, task, result.PreConsumedQuota, task.Quota, "agency task terminal settlement")
	}
	if result.Changed && result.FinancialFinal && result.QuotaDelta == 0 && task.Status == model.TaskStatusSuccess && task.PrivateData.BillingContext.TieredSnapshot != nil {
		recordTaskSettlementEvidence(ctx, task)
	}
	// Async video/provider-billing tasks (e.g. seedance) may never produce a
	// final provider bill our resolver can reconcile (openai_seedance upstreams
	// commonly omit token usage), so the successful charge would otherwise never
	// surface as an agency usage fact. Finalize it at the charged quota through
	// the canonical settlement path instead. The call is a no-op when a
	// canonical terminal event already exists, so the billing-reconciliation
	// path (e.g. seedance_domestic) stays authoritative and nothing is
	// finalized twice.
	if expectedStatus == model.TaskStatusSuccess && !result.FinancialFinal {
		// The provider-bill reconciler for the domestic Seedance channel stays
		// authoritative: it replaces the pre-charged quota with the exact
		// provider bill, which may be higher than the estimate. Every other
		// async provider is finalized here when it never reports usage.
		provider := ""
		if bc := task.PrivateData.BillingContext; bc != nil && bc.ProviderBilling != nil {
			provider = bc.ProviderBilling.Provider
		}
		// A provider bill that is still pending stays authoritative: its
		// reconciler finalizes the charge at the exact amount, including the
		// reconciliation delta the platform already moved through the wallet.
		// Finalizing here would freeze the estimate and desynchronise the
		// agency usage/commission from the platform consumption log.
		billPending := task.PrivateData.BillingContext != nil && task.PrivateData.BillingContext.ProviderBilling != nil &&
			task.PrivateData.BillingContext.ProviderBilling.AsyncReconciliationRequired
		if provider != model.TaskBillingProviderSeedanceDomestic && !billPending {
			if finErr := ensureAgencyTaskFinalUsage(task, int64(task.Quota)); finErr != nil {
				logger.LogError(ctx, fmt.Sprintf("record agency task final usage %s failed: %v", task.TaskID, finErr))
			}
		}
	}
	return nil
}

// ensureAgencyTaskFinalUsage finalizes an asynchronous task whose provider bill
// cannot be resolved at the quota already removed from the wallet. It delegates
// to the canonical model settlement so the emitted agency.billing_finalized
// event carries the operation identity, money sequence and charge-time
// occurrence the agency hub verifies before projecting usage and commission
// facts. It moves no money: a charge whose wallet allocation does not match the
// requested quota is refused and left for reconciliation.
func ensureAgencyTaskFinalUsage(task *model.Task, finalQuota int64) error {
	if task == nil || task.PrivateData.BillingContext == nil || task.PrivateData.BillingContext.AgencyPricing == nil {
		return nil
	}
	return model.SettleAgencyTaskAtChargedQuota(task, finalQuota)
}
