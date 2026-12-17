package service

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/internal/agencyfirstchat"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
)

// The ordinary agency reservation commits first. No bank/OPS call, database
// lock or enrollment permission is added to the gateway. Only a protected
// local operator may register the exact order before dispatch.
func newAgencySessionWithFirstChatReview(c *gin.Context, info *relaycommon.RelayInfo, quota int) (*AgencyBillingSession, *types.NewAPIError) {
	s, problem := NewAgencyBillingSession(info, quota)
	if problem == nil && os.Getenv(agencyfirstchat.DirectoryEnv) != "" {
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
	if err = agencyfirstchat.OfferAt(info.AgencyMoneySeq, info.RequestId, hex.EncodeToString(sum[:])); err != nil {
		common.SysError("domestic first chat review not confirmed; check original plan and settlement; do not replay")
	}
}
