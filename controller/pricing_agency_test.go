package controller

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/service/modelmarketplace"
	"github.com/QuantumNous/new-api/service/opspricing"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestOpsListPriceProjectionLeavesLocalCatalogAndChargePolicyUnchanged(t *testing.T) {
	db := agencyPricingCatalogFixture(t)
	bindAgencyPricingCustomer(t, db)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":{"version":"official-v1","station":{"quotaPerUnit":500000,"usdExchangeRate":"7.3"},"items":[{"model":"hy3","callType":"text","officialCny":{"input_per_million":"99","output_per_million":"199"}}]}}`))
	}))
	defer server.Close()
	reader := opspricing.New(opspricing.Config{BaseURL: server.URL, Timeout: time.Second, Interval: 5 * time.Minute})
	require.NoError(t, reader.Refresh(context.Background()))
	before, err := common.Marshal(model.GetPricing())
	require.NoError(t, err)
	quoteBefore, err := service.AgencyQuoteForUser(1, 0, "hy3", 1000)
	require.NoError(t, err)
	previous := opspricing.Default
	opspricing.Default = reader
	t.Cleanup(func() { opspricing.Default = previous })
	_, response := requestAgencyPricingCatalog(t, 1)
	require.Equal(t, "agency", response["pricing_scope"])
	require.Contains(t, response, "list_price_data")
	require.Equal(t, float64(2), response["group_ratio"].(map[string]any)["default"])
	for _, raw := range response["data"].([]any) {
		row := raw.(map[string]any)
		if row["model_name"] == "hy3" {
			require.Equal(t, float64(12500), row["sales_bps"])
		}
	}
	after, err := common.Marshal(model.GetPricing())
	require.NoError(t, err)
	require.Equal(t, string(before), string(after))
	quoteAfter, err := service.AgencyQuoteForUser(1, 0, "hy3", 1000)
	require.NoError(t, err)
	require.Equal(t, quoteBefore, quoteAfter)
	// The external marketplace consumes the same memory snapshot without a
	// remote call, even after the OPS fixture becomes unavailable.
	server.Close()
	engine := gin.New()
	engine.Use(func(c *gin.Context) { c.Set("id", 1); common.SetContextKey(c, constant.ContextKeyUserGroup, "default") })
	engine.GET("/v1/model-marketplace", ModelMarketplace)
	engine.GET("/v1/model-marketplace/detail", ModelMarketplace)
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, httptest.NewRequest("GET", "/v1/model-marketplace?q=hy3", nil))
	require.Equal(t, 200, w.Code, w.Body.String())
	var page modelmarketplace.Page
	require.NoError(t, common.Unmarshal(w.Body.Bytes(), &page))
	require.Len(t, page.Data, 2)
	for _, item := range page.Data {
		if item.ID == "hy3" {
			assert.Equal(t, "ops", item.Pricing.Source)
			assert.Equal(t, "CNY", item.Pricing.Currency)
			assert.Equal(t, "official-v1", item.Pricing.Version)
			assert.Contains(t, w.Body.String(), `"input_per_million":"99"`)
			assert.Nil(t, item.Pricing.Config)
		} else {
			assert.Equal(t, "gateway", item.Pricing.Source)
			assert.Equal(t, "USD", item.Pricing.Currency)
			assert.NotNil(t, item.Pricing.Config)
		}
	}
	require.Error(t, reader.Refresh(context.Background()))
	stale := httptest.NewRecorder()
	engine.ServeHTTP(stale, httptest.NewRequest("GET", "/v1/model-marketplace/detail?model=hy3", nil))
	require.Equal(t, 200, stale.Code, stale.Body.String())
	assert.Contains(t, stale.Body.String(), `"stale":true`)
	assert.Contains(t, stale.Body.String(), `"input_per_million":"99"`)
	assert.NotContains(t, stale.Body.String(), "sales_bps")
}

func agencyPricingCatalogFixture(t *testing.T) *gorm.DB {
	t.Helper()
	previousDB, previousRedis := model.DB, common.RedisEnabled
	previousGroups, previousRatios := setting.UserUsableGroups2JSONString(), ratio_setting.GroupRatio2JSONString()
	previousModels, previousPrices := ratio_setting.ModelRatio2JSONString(), ratio_setting.ModelPrice2JSONString()
	db, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	model.DB, common.RedisEnabled = db, false
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Channel{}, &model.Ability{}, &model.Model{}, &model.Vendor{}, &model.Agency{}, &model.AgencyActiveUserBinding{}, &model.AgencyUserBinding{}, &model.AgencyCustomerSalesOverride{}, &model.AgencyPricePolicyVersion{}, &model.AgencyPlatformPriceState{}, &model.AgencyPlatformPriceVersion{}))
	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"Default"}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":2}`))
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{"hy3":1,"Hy3":1,"free-model":1}`))
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{"per-call":2}`))
	for id := 1; id <= 2; id++ {
		require.NoError(t, db.Create(&model.User{Id: id, Username: fmt.Sprintf("pricing-user-%d", id), AffCode: fmt.Sprintf("prc%d", id), Password: "unused", Group: "default", Status: common.UserStatusEnabled}).Error)
	}
	require.NoError(t, db.Create(&model.Channel{Id: 1, Name: "pricing", Type: constant.ChannelTypeOpenAI, Key: "unused", Status: common.ChannelStatusEnabled}).Error)
	for _, name := range []string{"hy3", "Hy3", "free-model", "per-call"} {
		require.NoError(t, db.Create(&model.Ability{Group: "default", Model: name, ChannelId: 1, Enabled: true}).Error)
	}
	seedControllerPlatformPricing(t, db,
		agencycontract.PlatformModelPrice{OriginModelName: "hy3", DefaultSalesBPS: 9000},
		agencycontract.PlatformModelPrice{OriginModelName: "Hy3", DefaultSalesBPS: 9000},
		agencycontract.PlatformModelPrice{OriginModelName: "free-model"},
		agencycontract.PlatformModelPrice{OriginModelName: "per-call", DefaultSalesBPS: 9000},
	)
	model.InvalidatePricingCache()
	t.Cleanup(func() {
		model.InvalidatePricingCache()
		model.DB, common.RedisEnabled = previousDB, previousRedis
		require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(previousGroups))
		require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(previousRatios))
		require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(previousModels))
		require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(previousPrices))
		sqlDB, closeErr := db.DB()
		require.NoError(t, closeErr)
		require.NoError(t, sqlDB.Close())
	})
	return db
}

func seedControllerPlatformPricing(t *testing.T, db *gorm.DB, prices ...agencycontract.PlatformModelPrice) {
	t.Helper()
	policy := agencycontract.PlatformPolicy{Revision: 1, ModelPrices: prices}
	require.NoError(t, agencycontract.ValidatePlatformPolicy(policy))
	encoded, err := common.Marshal(policy)
	require.NoError(t, err)
	version := model.AgencyPlatformPriceVersion{Revision: 1, PolicyJSON: string(encoded), PolicyHash: "controller-confirmed-pricing", CreatedByID: 1, CreatedAtMS: 1}
	require.NoError(t, db.Create(&version).Error)
	require.NoError(t, db.Create(&model.AgencyPlatformPriceState{ID: 1, Revision: 1, CurrentVersionID: version.ID, UpdatedAtMS: 1}).Error)
}

func bindAgencyPricingCustomer(t *testing.T, db *gorm.DB) {
	t.Helper()
	zero, override := 0, 12500
	policy, err := common.Marshal(agencycontract.Policy{DefaultSettlementBPS: 0, DefaultSalesBPS: 9000, SalesCapBPS: 30000, ModelOverrides: []agencycontract.ModelOverride{{OriginModelName: "hy3", SalesBPS: &override}, {OriginModelName: "free-model", SalesBPS: &zero}}})
	require.NoError(t, err)
	require.NoError(t, db.Create(&model.Agency{ID: 1, Code: "agency-pricing", InviteCode: "pricing-invite", Status: "active", CurrentPolicyVersionID: 1}).Error)
	require.NoError(t, db.Create(&model.AgencyPricePolicyVersion{ID: 1, AgencyID: 1, Revision: 1, PolicyJSON: string(policy)}).Error)
	require.NoError(t, db.Create(&model.AgencyUserBinding{ID: 1, UserID: 1, AgencyID: 1, Revision: 1}).Error)
	require.NoError(t, db.Create(&model.AgencyActiveUserBinding{UserID: 1, BindingID: 1, AgencyID: 1, Revision: 1}).Error)
	require.NoError(t, db.Model(&model.User{}).Where("id = ?", 1).Update("billing_mode", model.AgencyDurableBillingMode).Error)
}

func requestAgencyPricingCatalog(t *testing.T, userID int) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	recorder := httptest.NewRecorder()
	context, _ := gin.CreateTestContext(recorder)
	context.Request = httptest.NewRequest(http.MethodGet, "/api/pricing", nil)
	if userID > 0 {
		context.Set("id", userID)
	}
	GetPricing(context)
	var response map[string]any
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	return recorder, response
}

func TestRetailCatalogProtectsGroupPricesAndCustomerIsolation(t *testing.T) {
	db := agencyPricingCatalogFixture(t)
	t.Setenv("OPS_WALLET_RESERVATIONS", "false")
	bindAgencyPricingCustomer(t, db)
	previous := ratio_setting.GroupGroupRatio2JSONString()
	t.Cleanup(func() { require.NoError(t, ratio_setting.UpdateGroupGroupRatioByJSONString(previous)) })
	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"Default","trial":"Trial"}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":2,"trial":0}`))
	require.NoError(t, ratio_setting.UpdateGroupGroupRatioByJSONString(`{"default":{"default":0.95,"hidden":0.5}}`))
	policy := agencycontract.PlatformPolicy{Revision: 2, DirectCustomers: []agencycontract.DirectCustomerPrice{{UserID: 2, Model: "hy3", BPS: 9300}}, ModelPrices: []agencycontract.PlatformModelPrice{
		{OriginModelName: "hy3", DefaultSalesBPS: 8800, DirectRetailBPS: 8800},
		{OriginModelName: "Hy3", DefaultSalesBPS: 8800},
	}}
	encoded, err := common.Marshal(policy)
	require.NoError(t, err)
	version := model.AgencyPlatformPriceVersion{Revision: 2, PolicyJSON: string(encoded), PolicyHash: "direct-catalog"}
	require.NoError(t, db.Create(&version).Error)
	require.NoError(t, db.Model(&model.AgencyPlatformPriceState{}).Where("id = 1").Updates(map[string]any{"revision": 2, "current_version_id": version.ID}).Error)
	for _, id := range []int{0, 1, 2} {
		recorder, response := requestAgencyPricingCatalog(t, id)
		require.Equal(t, http.StatusOK, recorder.Code)
		if id != 2 {
			assert.NotContains(t, recorder.Body.String(), "retail_bps")
			assert.NotContains(t, response, "retail_group_ratio")
			continue
		}
		require.Equal(t, map[string]any{"default": 0.95, "trial": float64(0)}, response["retail_group_ratio"])
		var found bool
		for _, item := range response["data"].([]any) {
			row := item.(map[string]any)
			if row["model_name"] == "hy3" {
				found = true
				assert.Equal(t, float64(9300), row["retail_bps"])
				assert.NotContains(t, recorder.Body.String(), "direct_customer_prices")
			} else {
				assert.NotContains(t, row, "retail_bps")
			}
		}
		require.True(t, found)
	}
}

func TestGetPricingUsesCustomerSalesWithoutMutatingStandardCatalog(t *testing.T) {
	db := agencyPricingCatalogFixture(t)
	bindAgencyPricingCustomer(t, db)
	modelKey, err := agencycontract.ModelKey("hy3")
	require.NoError(t, err)
	require.NoError(t, db.Create(&model.AgencyCustomerSalesOverride{
		AgencyID: 1, UserID: 1, ModelKey: modelKey, OriginModelName: "hy3", SalesBPS: 15000,
		Revision: 1, CreatedByType: "test", CreatedByID: 1, CreatedAtMS: 1, UpdatedAtMS: 1,
	}).Error)
	standard, err := common.Marshal(model.GetPricing())
	require.NoError(t, err)
	for _, state := range []string{"active", "disabled"} {
		t.Run(state, func(t *testing.T) {
			require.NoError(t, db.Model(&model.Agency{}).Where("id = ?", 1).Update("status", state).Error)
			recorder, response := requestAgencyPricingCatalog(t, 1)
			require.Equal(t, http.StatusOK, recorder.Code)
			assert.Equal(t, "private, no-store", recorder.Header().Get("Cache-Control"))
			assert.Equal(t, "agency", response["pricing_scope"])
			rows, ok := response["data"].([]any)
			require.True(t, ok)
			require.Len(t, rows, 4)
			want := map[string]int{"hy3": 15000, "Hy3": 9000, "free-model": 0, "per-call": 9000}
			for _, raw := range rows {
				row := raw.(map[string]any)
				name := row["model_name"].(string)
				assert.Equal(t, float64(want[name]), row["sales_bps"])
				quote, quoteErr := service.AgencyQuoteForUser(1, 0, name, 1)
				require.NoError(t, quoteErr)
				assert.Equal(t, float64(quote.SalesBPS), row["sales_bps"], "catalog must match actual gateway policy")
			}
			assert.NotContains(t, recorder.Body.String(), "settlement_bps")
			assert.NotContains(t, recorder.Body.String(), "commission")
			assert.NotContains(t, recorder.Body.String(), "policy_json")
		})
	}
	after, err := common.Marshal(model.GetPricing())
	require.NoError(t, err)
	assert.JSONEq(t, string(standard), string(after))
	for _, userID := range []int{0, 2} {
		recorder, response := requestAgencyPricingCatalog(t, userID)
		require.Equal(t, http.StatusOK, recorder.Code)
		assert.Equal(t, "standard", response["pricing_scope"])
		assert.NotContains(t, recorder.Body.String(), "sales_bps")
		assert.Equal(t, float64(2), response["group_ratio"].(map[string]any)["default"])
	}
	// A committed policy publication must affect the next catalog response;
	// the public model cache must not cache customer policy versions.
	nextSales := 11000
	nextPolicy, err := common.Marshal(agencycontract.Policy{DefaultSalesBPS: nextSales, SalesCapBPS: 30000, ModelOverrides: []agencycontract.ModelOverride{
		{OriginModelName: "hy3", SalesBPS: &nextSales},
		{OriginModelName: "Hy3", SalesBPS: &nextSales},
		{OriginModelName: "free-model", SalesBPS: &nextSales},
		{OriginModelName: "per-call", SalesBPS: &nextSales},
	}})
	require.NoError(t, err)
	require.NoError(t, db.Create(&model.AgencyPricePolicyVersion{ID: 2, AgencyID: 1, Revision: 2, PolicyJSON: string(nextPolicy)}).Error)
	require.NoError(t, db.Model(&model.Agency{}).Where("id = ?", 1).Update("current_policy_version_id", 2).Error)
	recorder, response := requestAgencyPricingCatalog(t, 1)
	require.Equal(t, http.StatusOK, recorder.Code)
	wantAfterPublication := map[string]int{"hy3": 15000, "Hy3": 11000, "free-model": 11000, "per-call": 11000}
	for _, raw := range response["data"].([]any) {
		row := raw.(map[string]any)
		assert.Equal(t, float64(wantAfterPublication[row["model_name"].(string)]), row["sales_bps"], "customer model override must survive an agency policy publication")
	}
}

func TestGetPricingFailsClosedForMissingOrInvalidDurablePolicy(t *testing.T) {
	for _, invalid := range []string{"missing-binding", "missing-policy", "wrong-agency-policy", "invalid-policy", "missing-schema"} {
		t.Run(invalid, func(t *testing.T) {
			db := agencyPricingCatalogFixture(t)
			bindAgencyPricingCustomer(t, db)
			switch invalid {
			case "missing-binding":
				require.NoError(t, db.Delete(&model.AgencyActiveUserBinding{}, "user_id = ?", 1).Error)
			case "missing-policy":
				require.NoError(t, db.Delete(&model.AgencyPricePolicyVersion{}, "id = ?", 1).Error)
			case "invalid-policy":
				require.NoError(t, db.Model(&model.AgencyPricePolicyVersion{}).Where("id = ?", 1).Update("policy_json", `{"default_sales_bps":-1}`).Error)
			case "wrong-agency-policy":
				require.NoError(t, db.Model(&model.AgencyPricePolicyVersion{}).Where("id = ?", 1).Update("agency_id", 9).Error)
			case "missing-schema":
				require.NoError(t, db.Migrator().DropTable(&model.AgencyActiveUserBinding{}))
			}
			recorder, response := requestAgencyPricingCatalog(t, 1)
			assert.Equal(t, http.StatusServiceUnavailable, recorder.Code)
			assert.Equal(t, false, response["success"])
			assert.NotContains(t, response, "data")
			assert.Equal(t, "private, no-store", recorder.Header().Get("Cache-Control"))
		})
	}
}

func TestGetPricingRetainsLegacyCatalogWithoutAgencyTables(t *testing.T) {
	db := agencyPricingCatalogFixture(t)
	require.NoError(t, db.Migrator().DropTable(&model.AgencyActiveUserBinding{}))
	recorder, response := requestAgencyPricingCatalog(t, 2)
	require.Equal(t, http.StatusOK, recorder.Code)
	assert.Equal(t, "standard", response["pricing_scope"])
	assert.NotContains(t, recorder.Body.String(), "sales_bps")
}

func TestFilterPricingByUsableGroupsHidesInternalMockGroup(t *testing.T) {
	usable := map[string]string{"default": "Default", "mock-default": "Mock"}
	pricing := []model.Pricing{
		{ModelName: "public-model", EnableGroup: []string{"default", "mock-default"}},
		{ModelName: "mock-only-model", EnableGroup: []string{"mock-default"}},
		{ModelName: "wildcard-model", EnableGroup: []string{"all"}},
	}

	filtered := filterPricingByUsableGroups(pricing, usable)

	require.Len(t, filtered, 2)
	assert.Equal(t, "public-model", filtered[0].ModelName)
	assert.Equal(t, []string{"default"}, filtered[0].EnableGroup, "public model must lose its internal routing group")
	assert.Equal(t, "wildcard-model", filtered[1].ModelName)
	assert.Equal(t, []string{"default"}, filtered[1].EnableGroup, "wildcard groups must never expand to internal groups")
}

func TestGetUserGroupsHidesInternalMockGroup(t *testing.T) {
	agencyPricingCatalogFixture(t)
	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"Default","mock-default":"Mock"}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":2,"mock-default":1}`))
	recorder := httptest.NewRecorder()
	context, _ := gin.CreateTestContext(recorder)
	context.Request = httptest.NewRequest(http.MethodGet, "/api/user/self/groups", nil)
	context.Set("id", 2)
	GetUserGroups(context)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	assert.Contains(t, recorder.Body.String(), "default")
	assert.NotContains(t, recorder.Body.String(), "mock-default")
}
