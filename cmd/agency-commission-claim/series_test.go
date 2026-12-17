package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service/opsbridge"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDeliveryApprovalCannotBeReusedForAnotherSeries(t *testing.T) {
	first := model.DomesticCommissionClaim{UserID: 8, ChargeID: "a", EventID: "a-final", EvidenceHash: strings.Repeat("1", 64), SourceHash: strings.Repeat("2", 64), CutoverVersion: 1, EffectiveAtMS: 10}
	line := "b,b-final," + strings.Repeat("3", 64) + "," + strings.Repeat("4", 64) + ",2,100"
	rows := []model.AgencyBillingOutbox{{PayloadHash: first.SourceHash}, {PayloadHash: strings.Repeat("3", 64)}}
	digest := func(claims []model.DomesticCommissionClaim) string {
		h, err := deliveryDigest("bridge", 7, 9, claims, rows)
		require.NoError(t, err)
		return h
	}
	legacy := digest([]model.DomesticCommissionClaim{first})
	require.Equal(t, model.AgencyComponentKey("commission-batch/v1:bridge:"+first.EvidenceHash+":7:8:9:"+first.SourceHash+":"+rows[0].PayloadHash+rows[1].PayloadHash), legacy)
	series := func(tenant, distributor, value string) string {
		claims, err := deliveryReviews(first, tenant, distributor, []string{value})
		require.NoError(t, err)
		return digest(claims)
	}
	preview := series("cn", "owner", line)
	require.NotEqual(t, legacy, preview)
	require.NotEqual(t, preview, series("cn", "other", line))
	require.NotEqual(t, preview, series("other", "owner", line))
	require.NotEqual(t, preview, series("cn", "owner", line+"0"))
	rows = append(rows, model.AgencyBillingOutbox{PayloadHash: model.AgencyComponentKey("late reversal")})
	require.NotEqual(t, preview, series("cn", "owner", line))
	for _, invalid := range []string{"", line + ",ignored", strings.Replace(line, ",2,", ",0,", 1), strings.Replace(line, "444", "xxx", 1)} {
		_, err := deliveryReviews(first, "cn", "owner", []string{invalid})
		require.Error(t, err)
	}
}

func TestNextChatOnlyReadsCompleteOriginalReceipt(t *testing.T) {
	scope := opsbridge.DomesticReceiptScope{Tenant: "cn", Gateway: "gateway-production", User: "8", Agency: "7", Distributor: "owner"}
	var rows []model.AgencyBillingOutbox
	var hashes string
	for _, id := range []string{"funding", "reserve", "settle"} {
		payload := `{"event_id":"` + id + `"}`
		rows = append(rows, model.AgencyBillingOutbox{Payload: payload, PayloadHash: model.AgencyComponentKey(payload)})
		hashes += model.AgencyComponentKey(payload)
	}
	for _, mode := range []string{"ok", "missing", "changed", "other-tenant", "timeout"} {
		t.Run(mode, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !assert.Equal(t, "/api/v1/gateway/agency-center/domestic-commission/receipt", r.URL.Path) {
					w.WriteHeader(400)
					return
				}
				var request opsbridge.DomesticReceiptScope
				if !assert.NoError(t, common.DecodeJson(r.Body, &request)) {
					return
				}
				assert.Equal(t, rows[0].PayloadHash, request.FirstHash)
				receipt := opsbridge.DomesticReceipt{DomesticReceiptScope: request, Confirmed: 3, PrefixHash: model.AgencyComponentKey(hashes)}
				switch mode {
				case "missing":
					receipt.Confirmed = 2
					receipt.PrefixHash = model.AgencyComponentKey(hashes[:128])
				case "changed":
					receipt.PrefixHash = model.AgencyComponentKey("wrong")
				case "other-tenant":
					receipt.Tenant = "other"
				case "timeout":
					w.WriteHeader(http.StatusGatewayTimeout)
					return
				}
				data, err := common.Marshal(map[string]any{"data": receipt})
				assert.NoError(t, err)
				_, _ = w.Write(data)
			}))
			defer server.Close()
			bridge, err := opsbridge.Open(opsbridge.Config{URL: server.URL, GatewayID: scope.Gateway, Key: "fixture", StateDir: t.TempDir()})
			require.NoError(t, err)
			defer bridge.Close()
			proof, err := confirmedChatPrefix(t.Context(), bridge, scope, rows)
			if mode == "ok" {
				require.NoError(t, err)
				require.Equal(t, model.AgencyComponentKey(hashes), proof)
			} else {
				require.Error(t, err)
				require.Empty(t, proof)
			}
		})
	}
}
