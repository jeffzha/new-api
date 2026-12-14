package agencyhub

import (
	"context"
	"fmt"
	"testing"

	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/require"
)

func TestDomesticIdleSuccessorAcrossDialects(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			db := reconciliationConcurrentDB(t, dialect).Begin()
			require.NoError(t, db.Error)
			t.Cleanup(func() { require.NoError(t, db.Rollback().Error) })
			app := New(db, db, Config{InstanceID: "next", FactProjectionEnabled: true})
			t.Setenv("OPS_GATEWAY_ID", "gateway-overseas")
			require.ErrorContains(t, app.CheckIdleSuccessor(t.Context()), "domestic")
			t.Setenv("OPS_GATEWAY_ID", "gateway-production")
			t.Setenv("AGENCY_HUB_PREVIOUS_COMMISSION_OWNER", "")
			t.Setenv("AGENCY_HUB_RECONCILE_MOUNTS", "")
			require.ErrorIs(t, app.CheckIdleSuccessor(t.Context()), errReconciliationLoad)
			cancelled, cancel := context.WithCancel(t.Context())
			cancel()
			require.ErrorIs(t, app.checkIdleQueues(cancelled), context.Canceled)
			require.NoError(t, db.Create(&model.AgencyEventDelivery{EventID: "standby-queued", Status: "pending"}).Error)
			require.NoError(t, app.checkIdleQueues(t.Context()))
			for _, row := range []any{
				&model.AgencyCreditTerms{UserID: 15, Status: "active", EmailEnabled: true},
				&model.AgencyCreditInvoice{UserID: 15, Status: "issued", EmailStatus: "pending"},
				&model.AgencyEventDelivery{EventID: "standby-held", Status: "claimed"},
				&model.AgencyEventDelivery{EventID: "standby-other", Status: model.DomesticCommissionDeliveryClaimed},
				&model.AgencyCommissionJob{EventID: "standby-expired", Status: "claimed", LeaseUntil: 1},
				&model.AgencyProvisioningJob{Status: "processing"},
				&model.AgencyExportJob{Status: "processing"},
				&model.AgencyOpsEvent{EventID: "standby-leased", Status: "leased"},
				&model.AgencyCommand{CommandID: "standby-uncertain", RootProofJTI: "local-standby", Status: "unknown"},
			} {
				require.NoError(t, db.SavePoint("predecessor").Error)
				require.NoError(t, db.Create(row).Error)
				for range 2 {
					require.ErrorContains(t, app.checkIdleQueues(t.Context()), fmt.Sprintf("requires review of %T", row))
				}
				require.NoError(t, db.RollbackTo("predecessor").Error)
			}
			require.NoError(t, app.checkIdleQueues(t.Context()))
		})
	}
}
