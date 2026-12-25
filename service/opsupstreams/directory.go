package opsupstreams

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/upstreammap"
	"github.com/QuantumNous/new-api/service/opsclient"
	"github.com/QuantumNous/new-api/service/opspush"
	"gorm.io/gorm"
)

const directoryPath = "/api/v1/ingest/v1/model-inventory"

// One snapshot per change, using the same bounded worker as upstream registration.
// Select and serialize a whitelist: never send channel keys, headers or customer data.
func (s *Syncer) pushDirectory(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	captured := time.Now().UTC()
	doc := map[string]any{}
	counts := map[string]int{}
	err := s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, source := range []struct {
			name   string
			entity any
			fields []string
		}{
			{"channels", &model.Channel{}, []string{"id", "name", "type", "status", "base_url", "models", "group", "priority", "tag"}},
			{"models", &model.Model{}, []string{"id", "model_name", "vendor_id", "status", "endpoints"}},
			{"vendors", &model.Vendor{}, []string{"id", "name", "status"}},
		} {
			rows := []map[string]any{}
			if err := tx.Model(source.entity).Select(source.fields).Order("id").Limit(20001).Find(&rows).Error; err != nil {
				return err
			}
			if len(rows) > 20000 {
				return errors.New("inventory row limit exceeded")
			}
			for _, row := range rows {
				for k, v := range row {
					if b, ok := v.([]byte); ok {
						row[k] = string(b)
					}
				}
				if source.name == "channels" {
					// GORM may scan a nullable channel URL into *string, even for a map.
					var raw string
					switch v := row["base_url"].(type) {
					case *string:
						if v != nil {
							raw = *v
						}
					case string:
						raw = v
					case nil:
					default:
						return errors.New("unexpected channel URL type")
					}
					if raw == "" {
						kind, err := strconv.Atoi(fmt.Sprint(row["type"]))
						if err == nil {
							raw = constant.GetChannelBaseURL(kind)
						}
					}
					normalized, err := upstreammap.Normalize(raw)
					if raw != "" && err != nil && fmt.Sprint(row["type"]) == "43" {
						return errors.New("invalid custom DeepSeek URL")
					}
					row["base_url"] = normalized
				}
			}
			if source.name == "channels" {
				lists := make([]string, len(rows))
				for i, row := range rows {
					if row["models"] == nil {
						continue
					}
					var ok bool
					lists[i], ok = row["models"].(string)
					if !ok {
						return errors.New("unexpected channel models type")
					}
				}
				if err := model.FilterInventoryModels(tx, lists); err != nil {
					return err
				}
				for i, row := range rows {
					row["models"] = lists[i]
				}
			}
			counts[source.name] = len(rows)
			doc[source.name] = rows
		}
		return nil
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return err
	}
	body, err := common.Marshal(doc)
	if err != nil {
		return err
	}
	if len(body) > 1<<20 {
		return errors.New("inventory too large")
	}
	digest := sha256.Sum256(body)
	hash := hex.EncodeToString(digest[:])
	if hash == s.directoryHash {
		return nil
	}
	// The manifest is signed but excluded from the change digest.
	doc["complete"] = counts
	doc["capturedAt"] = captured.Format(time.RFC3339Nano)
	body, err = common.Marshal(doc)
	if err != nil || len(body) > 1<<20 {
		return errors.New("invalid inventory envelope")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.Config.URL+directoryPath, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header = opspush.Sign(s.Config.KeyID, opsclient.StationSecret(s.Config.URL, s.Config.KeyID, s.Config.Secret), http.MethodPost, directoryPath, body, time.Now())
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.Client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16385))
	var result struct {
		Data struct {
			RunID string `json:"runId"`
		} `json:"data"`
	}
	if err != nil || resp.StatusCode != 200 || common.Unmarshal(raw, &result) != nil || result.Data.RunID == "" {
		return errors.New("inventory not acknowledged")
	}
	s.directoryHash = hash
	return nil
}
