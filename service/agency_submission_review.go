package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"gorm.io/gorm"
)

// The existing single-owner system task scheduler handles retries and leasing.
// Inspect persisted acceptance evidence, including receipts arriving after a
// timeout. Do not submit another request or turn absence of evidence into cash.
type agencySubmissionReview struct{}

func (agencySubmissionReview) Type() string            { return "agency_submission_review" }
func (agencySubmissionReview) Interval() time.Duration { return 10 * time.Minute }
func (agencySubmissionReview) NewPayload() any         { return nil }
func (agencySubmissionReview) Enabled() bool {
	return os.Getenv("OPS_GATEWAY_ID") == "gateway-production"
}
func init() { RegisterSystemTaskHandler(agencySubmissionReview{}) }

type submissionReviewResult struct {
	Cursor      int64   `json:"cursor"`
	Checked     int     `json:"checked"`
	WithReceipt []int64 `json:"with_receipt"`
	Conflicts   []int64 `json:"conflicts"`
	Overdue     []int64 `json:"overdue"`
}

func (h agencySubmissionReview) Run(ctx context.Context, task *model.SystemTask, runner string) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	db := model.DB.WithContext(ctx)
	var prev model.SystemTask
	var last submissionReviewResult
	err := db.Select("result").Where("type=? AND status=?", h.Type(), model.SystemTaskStatusSucceeded).Order("id DESC").Take(&prev).Error
	if err == nil {
		err = common.UnmarshalJsonStr(prev.Result, &last)
	} else if errors.Is(err, gorm.ErrRecordNotFound) {
		err = nil
	}
	if err != nil {
		failSystemTask(task, runner, err)
		return
	}
	now := time.Now()
	rows, err := model.CheckPendingAgencySubmissions(db, last.Cursor, now.Add(-5*time.Minute).UnixMilli())
	if err != nil {
		failSystemTask(task, runner, err)
		return
	}
	result := submissionReviewResult{Checked: len(rows)}
	if len(rows) == 200 {
		result.Cursor = rows[len(rows)-1].JournalID
	}
	for _, r := range rows {
		if r.HasReceipt {
			result.WithReceipt = append(result.WithReceipt, r.AttemptID)
		}
		if r.HasConflict {
			result.Conflicts = append(result.Conflicts, r.AttemptID)
		}
		if r.CreatedAtMS <= now.Add(-30*time.Minute).UnixMilli() {
			result.Overdue = append(result.Overdue, r.AttemptID)
		}
	}
	if len(result.Overdue)+len(result.WithReceipt)+len(result.Conflicts) > 0 {
		logger.LogWarn(ctx, fmt.Sprintf("agency video review required: overdue_30m=%d receipt=%d conflict=%d task=%s; inspect attempt IDs in system task result", len(result.Overdue), len(result.WithReceipt), len(result.Conflicts), task.TaskID))
	}
	if err := model.FinishSystemTask(task.TaskID, runner, model.SystemTaskStatusSucceeded, result, ""); err != nil {
		logSystemTaskLockError(ctx, task, err)
	}
}
