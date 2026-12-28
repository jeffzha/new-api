package model

import (
	"crypto/sha256"
	"fmt"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/require"
)

func TestAgencyPriceItemsOutboxIsAtomicAcrossDialects(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			db := agencyDialectDB(t, dialect)
			if db == nil {
				t.Skip("external test database not configured")
			}
			pool, err := db.DB()
			require.NoError(t, err)
			defer pool.Close()
			require.NoError(t, db.AutoMigrate(&AgencyPricePolicyVersion{}, &AgencyOpsEvent{}))
			tx := db.Begin()
			require.NoError(t, tx.Error)
			defer tx.Rollback()
			t.Setenv("OPS_DISTRIBUTOR_EVENTS_ENABLED", "false")
			version := AgencyPricePolicyVersion{AgencyID: 617001, Revision: 3, PolicyJSON: "{}", CreatedAtMS: 1234}
			require.NoError(t, tx.Create(&version).Error)
			var lastID int64
			require.NoError(t, tx.Model(&AgencyOpsEvent{}).Select("COALESCE(MAX(id),0)").Scan(&lastID).Error)
			items := make([]AgencyPricePolicyItem, 103)
			for i := range items {
				items[i] = AgencyPricePolicyItem{ID: int64(i + 1), PolicyVersionID: version.ID, Scope: "model", OriginModelName: fmt.Sprintf("model-%d", i), ResolvedSalesBPS: 9300}
			}
			t.Setenv("OPS_DISTRIBUTOR_EVENTS_ENABLED", "true")
			require.NoError(t, tx.SavePoint("before_publish").Error)
			require.NoError(t, CaptureAgencyOpsPriceItemsTx(tx, items))
			var events []AgencyOpsEvent
			require.NoError(t, tx.Where("id > ?", lastID).Order("id").Find(&events).Error)
			require.Len(t, events, len(items))
			for i, event := range events {
				var envelope struct {
					EventID, Kind      string
					ObjectID, Revision int64
					Record             struct {
						AgencyID int64  `json:"agency_id"`
						Created  int64  `json:"created_at_ms"`
						Model    string `json:"origin_model_name"`
						Sales    int    `json:"resolved_sales_bps"`
					}
				}
				require.NoError(t, common.UnmarshalJsonStr(string(event.Payload), &envelope))
				require.Equal(t, fmt.Sprintf("%x", sha256.Sum256([]byte(event.Payload))), event.PayloadHash)
				require.Equal(t, "queued", event.Status)
				require.Equal(t, event.EventID, envelope.EventID)
				require.Equal(t, "priceItems", envelope.Kind)
				require.Equal(t, items[i].ID, envelope.ObjectID)
				require.EqualValues(t, 1, envelope.Revision)
				require.Equal(t, version.AgencyID, envelope.Record.AgencyID)
				require.Equal(t, version.CreatedAtMS, envelope.Record.Created)
				require.Equal(t, items[i].OriginModelName, envelope.Record.Model)
				require.EqualValues(t, items[i].ResolvedSalesBPS, envelope.Record.Sales)
			}
			require.NoError(t, tx.RollbackTo("before_publish").Error)
			items[len(items)-1].PolicyVersionID++
			require.Error(t, CaptureAgencyOpsPriceItemsTx(tx, items))
			var count int64
			require.NoError(t, tx.Model(&AgencyOpsEvent{}).Where("id > ?", lastID).Count(&count).Error)
			require.Zero(t, count)
		})
	}
}
