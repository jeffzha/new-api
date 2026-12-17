package opsfees

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service/opsclient"
	"gorm.io/gorm/clause"
)

// RecoverReceipt reads one original request, independently of the incremental
// cursor. It never submits usage, changes that cursor, or adjusts a wallet.
func RecoverReceipt(ctx context.Context, client *opsclient.Client, connection, request, user, modelName string, at time.Time) (*model.OpsFee, error) {
	return readReceipt(ctx, client, connection, request, user, modelName, at, false)
}

func readReceipt(ctx context.Context, client *opsclient.Client, connection, request, user, modelName string, at time.Time, allowRefund bool) (*model.OpsFee, error) {
	raw, err := client.Get(ctx, "/api/v1/catalog/v1/charges/"+url.PathEscape(request), at)
	if err != nil {
		return nil, err
	}
	var response struct {
		Data struct {
			Request string `json:"requestId"`
			User    string `json:"userId"`
			Status  string `json:"status"`
			Fee     *Fee   `json:"logFee"`
		} `json:"data"`
	}
	if common.Unmarshal(raw, &response) != nil {
		return nil, errors.New("invalid OPS receipt")
	}
	d := response.Data
	if d.Status != "charged" && d.Status != "station_billed" || d.Fee == nil || !allowRefund && d.Fee.Amount == nil {
		return nil, nil
	}
	if d.Request != request || d.User != user || d.Fee.RequestID != request || d.Fee.UserID != user || d.Fee.Model != modelName {
		return nil, errors.New("OPS receipt identity mismatch")
	}
	encoded, err := common.Marshal(map[string]any{"data": map[string]any{"items": []Fee{*d.Fee}, "nextCursor": "recovered", "hasMore": false}})
	if err != nil {
		return nil, err
	}
	rows, _, _, err := decodePage(encoded, connection, at.Unix())
	if err != nil {
		return nil, err
	}
	if rows[0].Amount == nil && !rows[0].FullyRefunded() {
		return nil, nil
	}
	return &rows[0], nil
}

// PersistRecoveredReceipt stores the validated OPS result, including later
// refund fields, without moving the normal fee-reader lease or cursor.
func PersistRecoveredReceipt(ctx context.Context, row model.OpsFee) error {
	if err := model.DB.WithContext(ctx).Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "connection"}, {Name: "request_id"}}, DoUpdates: clause.AssignmentColumns([]string{"user_id", "model", "amount", "station_amount", "refund_amount", "difference", "currency", "charged_at", "fetched_at", "status"})}).Create(&row).Error; err != nil {
		return err
	}
	model.AcceptOpsFeeResults(row.Connection, []model.OpsFee{row}, true)
	return nil
}

var receiptConfig atomic.Pointer[Config]

type pushPublication struct {
	Send func([]byte, []byte, time.Time)
}

var sharePush atomic.Pointer[pushPublication]
var receiptObserver atomic.Pointer[func([]byte, []byte, time.Time)]

// Project startup supplies its actual-debit receipt consumer. Product leaves
// it unset; neither the common fee reader nor this hook changes wallet mode.
func ConfigureReceiptObserver(observer func([]byte, []byte, time.Time)) {
	if observer == nil {
		receiptObserver.Store(nil)
		return
	}
	receiptObserver.Store(&observer)
}

// AcceptPushReceipts consumes only the authenticated acknowledgement of the
// exact usage batch. It performs no network or SQL work and changes no wallet.
func AcceptPushReceipts(base, key, secret string, sent, response []byte, at time.Time) {
	c := receiptConfig.Load()
	if c == nil || base != c.BaseURL || !(key == c.KeyID && secret == c.Secret || c.ReceiptKeyID != "" && key == c.ReceiptKeyID) {
		return
	}
	var batch struct {
		Events []struct {
			RequestID string `json:"requestId"`
			UserID    string `json:"userId"`
			Model     string `json:"model"`
		} `json:"events"`
	}
	var ack struct {
		Data struct {
			Charges []struct {
				RequestID string `json:"requestId"`
				UserID    string `json:"userId"`
				Status    string `json:"status"`
				LogFee    *Fee   `json:"logFee"`
			} `json:"charges"`
		} `json:"data"`
	}
	if common.Unmarshal(sent, &batch) != nil || common.Unmarshal(response, &ack) != nil || len(batch.Events) > 500 || len(ack.Data.Charges) > 500 {
		return
	}
	// The sending process also needs the actual-debit receipt immediately.
	// Redis deliberately skips its own publication; it only wakes other slots.
	if observer := receiptObserver.Load(); observer != nil {
		(*observer)(sent, response, at)
	}
	if publication := sharePush.Load(); publication != nil {
		// The sent identities are enough for the existing charge validator.
		identities, _ := common.Marshal(batch)
		var envelope struct {
			Data struct {
				Charges []map[string]json.RawMessage `json:"charges"`
			} `json:"data"`
		}
		if common.Unmarshal(response, &envelope) == nil {
			for _, charge := range envelope.Data.Charges {
				for key := range charge {
					switch key {
					case "requestId", "userId", "model", "status", "reason", "amount", "refundAmount", "netAmount", "stationAmount", "chargedAt", "logFee":
					default:
						delete(charge, key)
					}
				}
				if raw, ok := charge["logFee"]; ok {
					var fee Fee
					if common.Unmarshal(raw, &fee) == nil {
						charge["logFee"], _ = common.Marshal(fee)
					} else {
						delete(charge, "logFee")
					}
				}
			}
			clean, err := common.Marshal(envelope)
			if err == nil {
				publication.Send(identities, clean, at)
			}
		}
	}
	identities := map[string]string{}
	for _, e := range batch.Events {
		identities[e.RequestID] = e.UserID + "\n" + e.Model
	}
	items := []Fee{}
	for _, charge := range ack.Data.Charges {
		f := charge.LogFee
		if charge.Status != "charged" && charge.Status != "station_billed" {
			continue
		}
		if f == nil || f.RequestID != charge.RequestID || f.UserID != charge.UserID || identities[f.RequestID] != f.UserID+"\n"+f.Model || f.Amount == nil {
			continue
		}
		if user, err := strconv.Atoi(f.UserID); err != nil || user <= 0 {
			continue
		}
		items = append(items, *f)
	}
	if len(items) == 0 {
		return
	}
	// Reuse the exact feed decoder for amount, timestamp and identity checks.
	raw, err := common.Marshal(map[string]any{"data": map[string]any{"items": items, "nextCursor": "receipt", "hasMore": false}})
	if err != nil {
		return
	}
	rows, _, _, err := decodePage(raw, c.Connection, at.Unix())
	if err == nil {
		model.AcceptOpsFeeResults(c.Connection, rows, false)
	}
}
