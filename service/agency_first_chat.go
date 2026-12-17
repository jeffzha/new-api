package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/internal/agencyfirstchat"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service/opsbridge"
	"github.com/gin-gonic/gin"
)

// The ordinary agency reservation commits first. No bank/OPS call, database
// lock is held while waiting for a manual operator. An approved automatic
// policy uses a short, separate local transaction, never an inline OPS RPC.
func newAgencySessionWithFirstChatReview(c *gin.Context, info *relaycommon.RelayInfo, quota int) (*AgencyBillingSession, *types.NewAPIError) {
	s, problem := NewAgencyBillingSession(info, quota)
	if problem == nil && (os.Getenv(agencyfirstchat.DirectoryEnv) != "" || os.Getenv("AGENCY_DOMESTIC_AUTO_ADMIT") == "1") {
		offerFirstChat(c, info)
	}
	return s, problem
}

func offerFirstChat(c *gin.Context, info *relaycommon.RelayInfo) {
	const path = "/v1/chat/completions"
	if c == nil || c.Request == nil || c.Request.URL == nil || c.Request.Method != "POST" || c.Request.URL.RequestURI() != path ||
		info == nil || info.RequestURLPath != path || info.IsPlayground || info.IsChannelTest || info.TokenUnlimited || info.RetryIndex != 0 ||
		info.RelayFormat != types.RelayFormatOpenAI || info.RequestId == "" || c.GetString(common.RequestIdKey) != info.RequestId ||
		(info.AgencyMoneySeq != 2 && (info.AgencyMoneySeq < 4 || info.AgencyMoneySeq > 63)) || info.FinalPreConsumedQuota <= 0 || info.AgencyPaidAllocatedQuota != int64(info.FinalPreConsumedQuota) {
		return
	}
	q := info.AgencyPricing
	if q == nil || info.RequestId != q.FinancialChargeID || !q.CommissionEligible || q.CurrencyCode != "CNY" ||
		q.TokenID != int64(info.TokenId) || q.UserID != int64(info.UserId) || info.OriginModelName != q.OriginModelName ||
		len(q.Hierarchy) != 1 || q.Hierarchy[0].Depth != 1 || q.Hierarchy[0].AgencyID != q.AgencyID || q.Hierarchy[0].ParentAgencyID != nil ||
		model.DomesticCommissionPlanningEnabled() || common.GetEnvOrDefaultBool("AGENCY_COMPONENT_BILLING_ENABLED", false) ||
		model.DomesticCommissionChatScope() != fmt.Sprintf("%d:%d:%d", q.AgencyID, q.UserID, q.TokenID) {
		return
	}
	// Hash only the reviewed small JSON fixture. Never consume/seek the relay
	// stream, reserialize the DTO, or pass headers or body to the operator.
	raw, _ := c.Get(common.KeyBodyStorage)
	body, ok := raw.(common.BodyStorage)
	if !ok || body.IsDisk() || body.Size() <= 0 || body.Size() > 64<<10 || c.ContentType() != "application/json" {
		return
	}
	b, err := body.Bytes()
	if err != nil || int64(len(b)) != body.Size() {
		return
	}
	sum := sha256.Sum256(b)
	if os.Getenv("AGENCY_DOMESTIC_AUTO_ADMIT") == "1" {
		policy, err := model.DomesticAutoScope()
		dir := os.Getenv("AGENCY_DOMESTIC_CONFIRMED_DIR")
		if err != nil || !filepath.IsAbs(dir) || os.Getenv(agencyfirstchat.DirectoryEnv) != "" || policy.Model != q.OriginModelName || policy.Binding != q.BindingID {
			return
		}
		n, prefix, err := opsbridge.ReadAutomaticAdmission(dir, policy.Digest, info.AgencyMoneySeq)
		if err != nil {
			common.SysError("domestic automation paused: writer or previous confirmation missing")
			return
		}
		ctx, cancel := context.WithTimeout(c.Request.Context(), 500*time.Millisecond)
		defer cancel()
		if model.AutoEnrollDomesticChat(ctx, model.DB, info.RequestId, info.AgencyMoneySeq, hex.EncodeToString(sum[:]), n, prefix) != nil {
			common.SysError("domestic automatic plan not confirmed; inspect the original assignment")
		}
		return
	}
	if err = agencyfirstchat.OfferAt(info.AgencyMoneySeq, info.RequestId, hex.EncodeToString(sum[:])); err != nil {
		common.SysError("domestic first chat review not confirmed; check original plan and settlement; do not replay")
	}
}
