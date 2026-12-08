package agencyhub

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewAgencyOperatorRequiresEmailOnBothCreationPaths(t *testing.T) {
	for _, child := range []bool{false, true} {
		for _, email := range []string{"", "operator", "operator@", "Name <operator@example.test>", strings.Repeat("a", 192) + "@example.test"} {
			t.Run(fmt.Sprintf("child=%t/email=%q", child, email), func(t *testing.T) {
				client := newFinanceRootClient(t)
				body, err := common.Marshal(map[string]any{"display_name": "Rejected agency", "operator_username": email})
				require.NoError(t, err)
				response := httptest.NewRecorder()
				if child {
					c, _ := gin.CreateTestContext(response)
					c.Request = httptest.NewRequest(http.MethodPost, "/agency/api/v1/children", strings.NewReader(string(body)))
					c.Request.Header.Set("Content-Type", "application/json")
					parentID := int64(19)
					c.Set("agency_identity", &Identity{ActorType: ActorTypeOperator, ActorID: 1, AgencyID: &parentID})
					client.app.createChildAgencyHTTP(c)
				} else {
					proof := client.proof(t, string(body), "agency.create", "agency:new", "email-invalid")
					response = client.post("/agency/api/v1/root/agencies", string(body), "email-invalid", proof)
				}
				require.Equal(t, http.StatusUnprocessableEntity, response.Code, response.Body.String())
				assert.Contains(t, response.Body.String(), "invalid_agency")
				var count int64
				require.NoError(t, client.app.db.Model(&model.Agency{}).Count(&count).Error)
				assert.Zero(t, count, "invalid email must not leave an agency without an operator")
				require.NoError(t, client.app.db.Model(&model.AgencyOperatorAccount{}).Count(&count).Error)
				assert.Zero(t, count)
			})
		}
	}
}

func TestNewAgencyEmailNormalizationDuplicateAndLegacyLogin(t *testing.T) {
	client := newFinanceRootClient(t)
	t.Setenv("AGENCY_HUB_DELIVERY_KEY", strings.Repeat("01", 32))
	t.Setenv("AGENCY_HUB_DELIVERY_KEY_FILE", "")
	body := `{"display_name":"Email agency","operator_username":"  New.Operator@Example.test  "}`
	created := client.post("/agency/api/v1/root/agencies", body, "email-valid", client.proof(t, body, "agency.create", "agency:new", "email-valid"))
	require.Equal(t, http.StatusCreated, created.Code, created.Body.String())
	var account model.AgencyOperatorAccount
	require.NoError(t, client.app.db.Where("normalized_username = ?", "new.operator@example.test").First(&account).Error)
	assert.Equal(t, "new.operator@example.test", account.Username)
	body = `{"display_name":"Duplicate email","operator_username":"NEW.OPERATOR@example.test"}`
	duplicate := client.post("/agency/api/v1/root/agencies", body, "email-duplicate", client.proof(t, body, "agency.create", "agency:new", "email-duplicate"))
	assert.NotEqual(t, http.StatusCreated, duplicate.Code)
	var count int64
	require.NoError(t, client.app.db.Model(&model.Agency{}).Count(&count).Error)
	assert.Equal(t, int64(1), count, "duplicate identity rolls back the whole creation")

	_, password, err := client.app.CreateAgency(client.rootID, "Legacy agency", "legacy-operator", agencycontract.Policy{DefaultSalesBPS: 10000, SalesCapBPS: 30000})
	require.NoError(t, err)
	loginBody, err := common.Marshal(map[string]any{"username": "LEGACY-OPERATOR", "password": password, "nonce": "local-fixture-nonce"})
	require.NoError(t, err)
	response := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(response)
	c.Request = httptest.NewRequest(http.MethodPost, "/agency/api/v1/auth/login", strings.NewReader(string(loginBody)))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request.AddCookie(&http.Cookie{Name: "agency_login_nonce", Value: "local-fixture-nonce"})
	client.app.login(c)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.Contains(t, response.Body.String(), "must_change_password")
}

func TestCreateAgencySalesDefaultPreservesExplicitPolicyAndExistingAgency(t *testing.T) {
	for _, test := range []struct {
		name       string
		pricing    string
		wantStatus int
		wantSales  int
	}{
		{"omitted_sales", `{"default_settlement_bps":7500}`, http.StatusCreated, 10000},
		{"explicit_discount", `{"default_settlement_bps":7500,"default_sales_bps":9000}`, http.StatusCreated, 9000},
		{"explicit_zero_valid", `{"default_settlement_bps":0,"default_sales_bps":0,"min_spread_bps":0}`, http.StatusCreated, 0},
		{"explicit_zero_below_settlement", `{"default_settlement_bps":7500,"default_sales_bps":0}`, http.StatusUnprocessableEntity, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := newFinanceRootClient(t)
			t.Setenv("AGENCY_HUB_DELIVERY_KEY", strings.Repeat("01", 32))
			t.Setenv("AGENCY_HUB_DELIVERY_KEY_FILE", "")
			existing, _, err := client.app.CreateAgency(client.rootID, "Existing agency", "existing_operator", agencycontract.Policy{
				DefaultSettlementBPS: 7500, DefaultSalesBPS: 9000, MinSpreadBPS: 500, SalesCapBPS: 30000,
			})
			require.NoError(t, err)
			var originalPolicy model.AgencyPricePolicyVersion
			require.NoError(t, client.app.db.First(&originalPolicy, existing.CurrentPolicyVersionID).Error)

			body := fmt.Sprintf(`{"display_name":"New agency","operator_username":"new-operator@example.test","pricing":%s}`, test.pricing)
			proof := client.proof(t, body, "agency.create", "agency:new", "create-sales-default")
			response := client.post("/agency/api/v1/root/agencies", body, "create-sales-default", proof)
			require.Equal(t, test.wantStatus, response.Code, response.Body.String())
			if test.wantStatus == http.StatusCreated {
				var created model.Agency
				require.NoError(t, client.app.db.Where("display_name = ?", "New agency").First(&created).Error)
				_, policy, err := client.app.loadAgencyPolicy(created.ID)
				require.NoError(t, err)
				assert.Equal(t, test.wantSales, policy.DefaultSalesBPS)
			} else {
				assert.Contains(t, response.Body.String(), "invalid_pricing")
				var newAgencies int64
				require.NoError(t, client.app.db.Model(&model.Agency{}).Where("display_name = ?", "New agency").Count(&newAgencies).Error)
				assert.Zero(t, newAgencies)
			}

			var persistedExisting model.Agency
			var persistedPolicy model.AgencyPricePolicyVersion
			require.NoError(t, client.app.db.First(&persistedExisting, existing.ID).Error)
			require.NoError(t, client.app.db.First(&persistedPolicy, originalPolicy.ID).Error)
			assert.Equal(t, existing.CurrentPolicyVersionID, persistedExisting.CurrentPolicyVersionID)
			assert.Equal(t, existing.PriceRevision, persistedExisting.PriceRevision)
			assert.Equal(t, originalPolicy, persistedPolicy, "new-agency defaults cannot rewrite existing published prices")
		})
	}
}
