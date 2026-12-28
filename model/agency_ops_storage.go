package model

import (
	"fmt"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/syncarchive"
	"gorm.io/gorm"
)

// Storage metadata never exposes event contents to the operator report. Bodies
// are returned separately only for the trusted OPS bridge to verify receipts.
type AgencyOpsStorageItem struct {
	ID           int64  `json:"id"`
	EventID      string `json:"eventId"`
	State        string `json:"state"`
	Reason       string `json:"reason"`
	BodyBytes    int64  `json:"bodyBytes"`
	CreatedAtMS  int64  `json:"createdAtMs"`
	DeliveredMS  int64  `json:"-"`
	ReviewedAtMS int64  `json:"-"`
	Compressed   bool   `json:"-"`
	Archived     bool   `json:"-"`
	Unsettled    bool   `json:"-"`
}

type AgencyOpsStoragePage struct {
	Next  int64                  `json:"next"`
	More  bool                   `json:"more"`
	Items []AgencyOpsStorageItem `json:"items"`
}

// ReadAgencyOpsStorage reads one PK page. Metadata-only scanning also covers
// large/blocked bodies without transferring them. No locks, writes or archive
// files are created. The caller supplies a read-only transaction.
func ReadAgencyOpsStorage(db *gorm.DB, beforeMS, afterID int64) (*AgencyOpsStoragePage, []AgencyOpsEvent, error) {
	if beforeMS <= 0 || beforeMS > time.Now().Add(-30*24*time.Hour).UnixMilli() || afterID < 0 {
		return nil, nil, fmt.Errorf("invalid Ops storage preview window")
	}
	sizeSQL := "octet_length(payload)"
	if common.UsingMainDatabase(common.DatabaseTypeSQLite) {
		sizeSQL = "length(cast(payload as blob))"
	}
	prefix := `{"_syncArchiveV1":"`
	var rows []AgencyOpsStorageItem
	err := db.Model(&AgencyOpsEvent{}).Select("id,event_id,status AS state,created_at_ms,delivered_ms,reviewed_at_ms,"+sizeSQL+" AS body_bytes,substr(payload,1,?)=? AS archived,substr(payload,1,?)=? AS compressed, (lease_until <> 0 OR coalesce(lease_token,'') <> '' OR coalesce(error_code,'') <> '') AS unsettled", len(prefix), prefix, len(outboxPrefix), outboxPrefix).Where("id > ?", afterID).Order("id").Limit(101).Scan(&rows).Error
	if err != nil {
		return nil, nil, err
	}
	page := &AgencyOpsStoragePage{Next: afterID, More: len(rows) > 100, Items: rows}
	if page.Items == nil {
		page.Items = []AgencyOpsStorageItem{}
	}
	if page.More {
		page.Items = rows[:100]
	}
	candidates := make([]AgencyOpsEvent, 0)
	remaining := int64(500 * 1024)
	for i := range page.Items {
		row := &page.Items[i]
		page.Next = row.ID
		switch {
		case row.Compressed:
			row.Reason = "already_compressed"
		case row.Archived:
			row.Reason = "already_archived"
		case row.State != "delivered" || row.Unsettled:
			row.Reason = "delivery_incomplete"
		case row.CreatedAtMS >= beforeMS || row.DeliveredMS <= 0 || row.DeliveredMS >= beforeMS:
			row.Reason = "retention_window"
		case row.ReviewedAtMS <= 0:
			row.Reason = "review_missing"
		case row.BodyBytes <= int64(len(prefix)+129+2):
			row.Reason = "no_space_gain"
		case row.BodyBytes > remaining:
			row.Reason = "verification_budget"
		default:
			var event AgencyOpsEvent
			if err := db.First(&event, row.ID).Error; err != nil {
				return nil, nil, err
			}
			remaining -= row.BodyBytes
			if int64(len(event.Payload)) != row.BodyBytes || syncarchive.Digest([]byte(event.Payload)) != event.PayloadHash {
				row.Reason = "content_mismatch"
				continue
			}
			row.Reason = "needs_ops_verification"
			candidates = append(candidates, event)
		}
	}
	return page, candidates, nil
}
