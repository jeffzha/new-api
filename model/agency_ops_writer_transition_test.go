package model

import (
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestAgencyOpsWriterTransitionReceiptSurvivesLaterTransitions(t *testing.T) {
	t.Setenv("OPS_GATEWAY_ID", "isolated-other-gateway")
	db, err := gorm.Open(sqlite.Open("file:agency-writer-receipt?mode=memory&cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&AgencyOpsWriterState{}, &AgencyOpsWriterTransition{}))
	require.NoError(t, db.Create(&AgencyOpsWriterState{ID: 1, Mode: AgencyWriterSourcePrimary, FenceVersion: 1}).Error)

	first, err := TransitionAgencyOpsWriter(t.Context(), db, "command-1", AgencyWriterShadow, 1, "start shadow", map[string]any{"ticket": "OPS-1"}, AgencyOpsDeliveryHealth{})
	require.NoError(t, err)
	require.Equal(t, int64(2), first.FenceVersion)
	t.Setenv("OPS_GATEWAY_ID", "gateway-production")
	_, err = TransitionAgencyOpsWriter(t.Context(), db, "command-2", AgencyWriterDraining, 2, "start drain", map[string]any{"ticket": "OPS-2"}, AgencyOpsDeliveryHealth{})
	require.ErrorContains(t, err, "domestic_commission_handoff_not_ready")
	var current AgencyOpsWriterState
	require.NoError(t, db.First(&current, 1).Error)
	require.Equal(t, AgencyWriterShadow, current.Mode)
	require.Equal(t, int64(2), current.FenceVersion)

	// Model a successful drain by an old binary, then retry its immutable
	// command on the new binary without allowing another mode change.
	t.Setenv("OPS_GATEWAY_ID", "isolated-other-gateway")
	_, err = TransitionAgencyOpsWriter(t.Context(), db, "command-2", AgencyWriterDraining, 2, "start drain", map[string]any{"ticket": "OPS-2"}, AgencyOpsDeliveryHealth{})
	require.NoError(t, err)
	t.Setenv("OPS_GATEWAY_ID", "gateway-production")
	oldReceipt, err := TransitionAgencyOpsWriter(t.Context(), db, "command-2", AgencyWriterDraining, 2, "start drain", map[string]any{"ticket": "OPS-2"}, AgencyOpsDeliveryHealth{})
	require.NoError(t, err)
	require.Equal(t, AgencyWriterDraining, oldReceipt.Mode)
	_, err = TransitionAgencyOpsWriter(t.Context(), db, "command-3", AgencyWriterOpsSingle, 3, "finish drain", map[string]any{"ticket": "OPS-3"}, AgencyOpsDeliveryHealth{})
	require.ErrorContains(t, err, "domestic_commission_handoff_not_ready")

	replayed, err := TransitionAgencyOpsWriter(t.Context(), db, "command-1", AgencyWriterShadow, 1, "start shadow", map[string]any{"ticket": "OPS-1"}, AgencyOpsDeliveryHealth{})
	require.NoError(t, err)
	require.Equal(t, AgencyWriterShadow, replayed.Mode)
	require.Equal(t, int64(2), replayed.FenceVersion)
	require.NoError(t, db.First(&current, 1).Error)
	require.Equal(t, AgencyWriterDraining, current.Mode)
	require.Equal(t, int64(3), current.FenceVersion)

	_, err = TransitionAgencyOpsWriter(t.Context(), db, "command-1", AgencyWriterShadow, 1, "changed payload", map[string]any{"ticket": "OPS-1"}, AgencyOpsDeliveryHealth{})
	require.ErrorContains(t, err, "identity conflict")
	var receipts int64
	require.NoError(t, db.Model(&AgencyOpsWriterTransition{}).Count(&receipts).Error)
	require.Equal(t, int64(2), receipts)
	rolledBack, err := TransitionAgencyOpsWriter(t.Context(), db, "command-4", AgencyWriterRolledBack, 3, "restore source writer", map[string]any{"ticket": "OPS-4"}, AgencyOpsDeliveryHealth{})
	require.NoError(t, err)
	require.Equal(t, AgencyWriterRolledBack, rolledBack.Mode)
}
