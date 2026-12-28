package controller

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	taskdto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
	"github.com/QuantumNous/new-api/relay"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestOPSReservationTaskFailureDoesNotRepeatUnknownWork(t *testing.T) {
	for _, status := range []int{400, 408, 409, 502} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			setupGenericTaskTest(t)
			require.NoError(t, model.DB.AutoMigrate(&model.Token{}))
			require.NoError(t, model.PrepareOPSHoldSchema(model.DB))
			key := model.Token{UserId: 7, Key: "reservation-failure-fixture", RemainQuota: 100, Status: common.TokenStatusEnabled, ExpiredTime: -1}
			require.NoError(t, model.DB.Create(&key).Error)
			var releases atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var in map[string]any
				if err := common.DecodeJson(r.Body, &in); err != nil {
					w.WriteHeader(400)
					return
				}
				state := "reserved"
				if in["operation"] == "release" {
					releases.Add(1)
					state = "released"
				}
				raw, _ := common.Marshal(map[string]any{"data": map[string]any{"requestId": in["requestId"], "state": state}})
				_, _ = w.Write(raw)
			}))
			defer server.Close()
			t.Setenv("OPS_BILLING_URL", server.URL)
			t.Setenv("OPS_BILLING_KEY_ID", "fixture-gateway")
			t.Setenv("OPS_BILLING_SECRET", "isolated-fixture-secret")
			t.Setenv("OPS_WALLET_RESERVATIONS", "true")
			t.Setenv("OPS_WALLET_AUTHORITY", "ops")
			c := taskSubmissionTestContext()
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/videos", strings.NewReader(`{}`))
			var channel model.Channel
			require.NoError(t, model.DB.First(&channel, 1).Error)
			info := &relaycommon.RelayInfo{UserId: 7, TokenId: key.Id, RequestId: "failure-fixture", OriginModelName: "sora-2", StartTime: time.Now(), TaskRelayInfo: &relaycommon.TaskRelayInfo{LockedChannel: &channel}}
			require.Nil(t, service.PreConsumeBilling(c, 50, info))
			calls := 0
			_, failure := executeTaskSubmissionWith(c, info, func(c *gin.Context, info *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *taskdto.TaskError) {
				calls++
				require.NoError(t, service.BeginOPSReservationDispatch(info))
				if status == 400 {
					c.Set("ops_task_rejected", true)
				} else {
					c.Set("ops_task_ambiguous", true)
				}
				err := service.TaskErrorWrapper(errors.New("controlled failure"), "provider_failure", status)
				err.NoRetry = status == 400
				return nil, err
			})
			require.NotNil(t, failure)
			assert.Equal(t, 1, calls)
			require.NoError(t, model.DB.First(&key, key.Id).Error)
			if status == 400 {
				assert.Equal(t, 100, key.RemainQuota)
				assert.EqualValues(t, 1, releases.Load())
			} else {
				assert.Equal(t, 50, key.RemainQuota)
				assert.Zero(t, releases.Load())
			}
		})
	}
}

// The real task controller and provider adapter must retain a reservation at
// HTTP acceptance. A successful provider submission is not financial success.
func TestAgencyTaskControllerAcceptanceRetainsReservationUntilTerminal(t *testing.T) {
	t.Run("stable", func(t *testing.T) { runAgencyTaskAcceptance(t, false) })
	t.Run("price_publication", func(t *testing.T) { runAgencyTaskAcceptance(t, true) })
}

func runAgencyTaskAcceptance(t *testing.T, reprice bool) {
	db, app := setupAgencyInviteControllerTest(t)
	seedControllerPlatformPricing(t, db, agencycontract.PlatformModelPrice{OriginModelName: "sora-2", AgencyCostBPS: 7500, DefaultSalesBPS: 9000})
	t.Setenv("AGENCY_COMPONENT_BILLING_ENABLED", "true")
	require.NoError(t, db.AutoMigrate(&model.Log{}, &model.Channel{}, &model.TaskBillingReconciliation{}))
	priorQuotaPerUnit, priorBatch := common.QuotaPerUnit, common.BatchUpdateEnabled
	priorModelPrices, priorGroupRatios := ratio_setting.ModelPrice2JSONString(), ratio_setting.GroupRatio2JSONString()
	common.QuotaPerUnit, common.BatchUpdateEnabled = 100, false
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{"sora-2":0.25}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":0.1}`))
	t.Cleanup(func() {
		common.QuotaPerUnit, common.BatchUpdateEnabled = priorQuotaPerUnit, priorBatch
		require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(priorModelPrices))
		require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(priorGroupRatios))
	})
	agency, _, err := app.CreateAgency(1, "Task Acceptance Agency", "task_acceptance_operator", agencyInviteTestPolicy())
	require.NoError(t, err)
	customerEmail := "task.customer@example.com"
	registered := postAgencyInviteRegister(t, fmt.Sprintf(`{"username":%q,"password":"password123","invite":%q}`, customerEmail, agency.InviteCode))
	require.Contains(t, registered.Body.String(), `"success":true`)
	var customer model.User
	var token model.Token
	require.NoError(t, db.Where("username = ?", customerEmail).First(&customer).Error)
	require.NoError(t, db.Where("user_id = ?", customer.Id).First(&token).Error)
	require.NoError(t, model.ApplyAgencyQuotaDelta(int64(customer.Id), 200, "admin_grant"))
	require.NoError(t, db.First(&customer, customer.Id).Error)
	var submissions atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		submissions.Add(1)
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/v1/videos", r.URL.Path)
		assert.Equal(t, "Bearer fixture-upstream-key", r.Header.Get("Authorization"))
		var body map[string]any
		if assert.NoError(t, common.DecodeJson(r.Body, &body)) {
			assert.Equal(t, "sora-2", body["model"])
			assert.Equal(t, "4", body["seconds"])
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"controller-provider-task","object":"video","model":"sora-2","status":"queued","progress":0,"seconds":"4","size":"720x1280"}`))
	}))
	t.Cleanup(upstream.Close)
	service.InitHttpClient()
	channel := model.Channel{Name: "controller-task-fixture", Type: constant.ChannelTypeOpenAI,
		Status: common.ChannelStatusEnabled, Key: "fixture-upstream-key", BaseURL: &upstream.URL}
	require.NoError(t, db.Create(&channel).Error)
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/videos", strings.NewReader(`{"model":"sora-2","prompt":"A static blue square","seconds":"4","size":"720x1280"}`))
	ctx.Request.Header.Set("Content-Type", "application/json")
	common.SetContextKey(ctx, constant.ContextKeyUserId, customer.Id)
	common.SetContextKey(ctx, constant.ContextKeyUserQuota, customer.Quota)
	common.SetContextKey(ctx, constant.ContextKeyUserGroup, "default")
	common.SetContextKey(ctx, constant.ContextKeyUsingGroup, "default")
	common.SetContextKey(ctx, constant.ContextKeyTokenGroup, "default")
	common.SetContextKey(ctx, constant.ContextKeyTokenId, token.Id)
	common.SetContextKey(ctx, constant.ContextKeyTokenKey, token.Key)
	common.SetContextKey(ctx, constant.ContextKeyTokenUnlimited, token.UnlimitedQuota)
	common.SetContextKey(ctx, constant.ContextKeyOriginalModel, "sora-2")
	common.SetContextKey(ctx, constant.ContextKeyUserSetting, dto.UserSetting{BillingPreference: "wallet_only"})
	common.SetContextKey(ctx, common.RequestIdKey, "controller-task-charge")
	require.Nil(t, middleware.SetupContextForSelectedChannel(ctx, &channel, "sora-2"))
	// Simulate the first unlocked quote seeing the old version. The financial
	// transaction reads the live version, as it would after waiting for a writer.
	wantQuota := 88 // truncate 0.25 * 100 * 0.9, then multiply by four seconds
	if reprice {
		old := agency
		policy := agencyInviteTestPolicy()
		policy.Revision = agency.PriceRevision + 1
		sales := 10000
		policy.ModelOverrides = []agencycontract.ModelOverride{{OriginModelName: "sora-2", SalesBPS: &sales, SalesSource: agencycontract.PriceSourceManual}}
		data, err := common.Marshal(policy)
		require.NoError(t, err)
		row := model.AgencyPricePolicyVersion{AgencyID: agency.ID, Revision: policy.Revision, PolicyJSON: string(data)}
		require.NoError(t, db.Create(&row).Error)
		require.NoError(t, db.Model(&agency).Updates(map[string]any{"current_policy_version_id": row.ID, "price_revision": row.Revision}).Error)
		var stale atomic.Bool
		require.NoError(t, db.Callback().Query().After("gorm:query").Register("fixture:stale_price", func(tx *gorm.DB) {
			if a, ok := tx.Statement.Dest.(*model.Agency); ok && a.ID == old.ID && stale.CompareAndSwap(false, true) {
				a.CurrentPolicyVersionID = old.CurrentPolicyVersionID
				a.PriceRevision = old.PriceRevision
			}
		}))
		t.Cleanup(func() { require.True(t, stale.Load()) })
		wantQuota = 100
	}
	RelayTask(ctx)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	assert.Equal(t, int32(1), submissions.Load())
	var task model.Task
	var journal model.AgencyBillingJournal
	require.NoError(t, db.Where("user_id = ?", customer.Id).First(&task).Error)
	require.NoError(t, db.Where("charge_id = ?", "controller-task-charge").First(&journal).Error)
	assert.Equal(t, "submitted", journal.Status)
	assert.Equal(t, "controller-provider-task", task.GetUpstreamTaskID())
	assert.Equal(t, wantQuota, task.Quota)
	assert.Equal(t, agency.PriceRevision, task.PrivateData.BillingContext.AgencyPricing.PolicyRevision)
	assert.Empty(t, task.PrivateData.BillingContext.AgencyBillingEventID)
	var finals int64
	require.NoError(t, db.Model(&model.AgencyBillingOutbox{}).Where("user_id = ? AND event_kind = ?", customer.Id, "agency.billing_finalized").Count(&finals).Error)
	assert.Zero(t, finals, "queued upstream response cannot create a finalized billing event")
	var frozen model.AgencyTaskChargeBasis
	require.NoError(t, common.UnmarshalJsonStr(journal.BillingBasis, &frozen))
	assert.Equal(t, model.AgencyTaskChargeBasisVersion, frozen.Version)
	assert.True(t, frozen.ComponentBilling)
	priorStatus := task.Status
	task.Status, task.Progress = model.TaskStatusSuccess, "100%"
	completed, err := model.CompleteAgencyTask(&task, priorStatus, 0)
	require.NoError(t, err)
	assert.True(t, completed.FinancialFinal)
	assert.True(t, completed.Changed)
	assert.Equal(t, wantQuota, task.Quota)
	require.NoError(t, db.First(&journal, journal.ID).Error)
	assert.Equal(t, "finalized", journal.Status)
	require.NoError(t, db.Model(&model.AgencyBillingOutbox{}).Where("user_id = ? AND event_kind = ?", customer.Id, "agency.billing_finalized").Count(&finals).Error)
	assert.Equal(t, int64(1), finals)
}
