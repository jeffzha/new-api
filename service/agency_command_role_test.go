package service

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/agencyhub"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestAgencyCommandRoleValidation(t *testing.T) {
	master, name := common.IsMasterNode, common.NodeName
	t.Cleanup(func() { common.IsMasterNode, common.NodeName = master, name })
	common.IsMasterNode, common.NodeName = false, "cn-gateway-123456789-reserve"
	t.Setenv("NODE_NAME", common.NodeName)
	t.Setenv("OPS_GATEWAY_ID", "gateway-production")
	t.Setenv(agencyCommandModeEnv, "")
	require.NoError(t, os.Unsetenv(agencyCommandModeEnv))
	require.Error(t, ValidateAgencyCommandWorker())
	for _, mode := range []string{"", "owner", "disabled", "standby "} {
		t.Setenv(agencyCommandModeEnv, mode)
		require.Error(t, ValidateAgencyCommandWorker())
	}
	t.Setenv(agencyCommandModeEnv, "standby")
	require.NoError(t, ValidateAgencyCommandWorker())
	t.Setenv("OPS_GATEWAY_ID", "other")
	require.Error(t, ValidateAgencyCommandWorker())
	require.NoError(t, os.Unsetenv(agencyCommandModeEnv))
	require.NoError(t, ValidateAgencyCommandWorker())
}

func TestAgencyCommandHandoff(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("shared background ownership requires Linux locks")
	}
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			db, root, user := agencyCommandAtomicFixture(t, dialect)
			cmd := createAtomicAgencyCommand(t, db, root, agencyhub.CommandActionFundingReverse, "atomic-topup", 0,
				agencyFundingReverseCommand{OriginalOperationID: "atomic-topup", RefundID: "atomic-refund", UserID: int64(user.Id), RefundQuota: 25})
			stale := time.Now().Add(-2 * agencyCommandLease).Unix()
			require.NoError(t, db.Model(&cmd).UpdateColumns(map[string]any{"status": agencyCommandProcessing, "updated_at": stale}).Error)
			owner := filepath.Join(t.TempDir(), "owner")
			master, name := common.IsMasterNode, common.NodeName
			t.Cleanup(func() { common.IsMasterNode, common.NodeName = master, name })
			common.IsMasterNode, common.NodeName = false, "blue"
			t.Setenv("NODE_NAME", common.NodeName)
			t.Setenv("OPS_GATEWAY_ID", "gateway-production")
			t.Setenv("GATEWAY_BACKGROUND_OWNER_FILE", owner)
			t.Setenv(agencyCommandModeEnv, "standby")
			require.NoError(t, os.WriteFile(owner, []byte("blue"), 0600))
			select {
			case <-StartAgencyCommandWorker(t.Context()):
			case <-time.After(time.Second):
				t.Fatal("standby started polling")
			}
			idle := func() {
				t.Helper()
				pass, err := RunAgencyCommandWorkerOnce(t.Context(), 20)
				require.NoError(t, err)
				require.Zero(t, pass)
			}
			idle()
			t.Setenv(agencyCommandModeEnv, "owner")
			require.Error(t, ValidateAgencyCommandWorker())
			require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(owner), "agency-commands.lock"), nil, 0600))
			require.NoError(t, ValidateAgencyCommandWorker())
			release, ok := common.AcquireBackgroundTask(agencyCommandTask)
			require.True(t, ok)
			require.NoError(t, os.WriteFile(owner, []byte("green"), 0600))
			idle()
			common.NodeName = "green"
			t.Setenv("NODE_NAME", common.NodeName)
			idle()
			release()
			var row model.AgencyCommand
			require.NoError(t, db.First(&row, cmd.ID).Error)
			require.Equal(t, agencyCommandProcessing, row.Status)
			require.Equal(t, stale, row.UpdatedAt)
			// Simulate shutdown just after the conditional claim has succeeded.
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			const hook = "handoff:cancel_after_claim"
			require.NoError(t, db.Callback().Update().After("gorm:update").Register(hook, func(tx *gorm.DB) {
				fields, _ := tx.Statement.Dest.(map[string]any)
				if tx.RowsAffected == 1 && fields["status"] == agencyCommandProcessing {
					cancel()
				}
			}))
			t.Cleanup(func() { _ = db.Callback().Update().Remove(hook) })
			pass, err := RunAgencyCommandWorkerOnce(ctx, 20)
			require.NoError(t, err)
			require.ErrorIs(t, ctx.Err(), context.Canceled)
			require.Equal(t, AgencyCommandWorkerSummary{Claimed: 1, Succeeded: 1}, pass)
			idle()
			require.NoError(t, db.First(&row, cmd.ID).Error)
			require.Equal(t, agencyCommandSucceeded, row.Status)
			require.NoError(t, db.First(&user, user.Id).Error)
			require.Equal(t, 75, user.Quota)
			var count int64
			require.NoError(t, db.Model(&model.AgencyFundingReversal{}).Count(&count).Error)
			require.EqualValues(t, 1, count)
		})
	}
}
