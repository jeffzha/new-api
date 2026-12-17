package main

import (
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/model"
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
