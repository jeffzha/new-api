// Package agencyopspush delivers independent distributor facts after commit.
package agencyopspush

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/shirou/gopsutil/cpu"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const path = "/api/v1/gateway/distributor-events"

type Sender struct {
	DB                *gorm.DB
	URL, Gateway, Key string
	Client            *http.Client
	Now               func() time.Time
	Owner             string
	FlushStats        bool
	FlushStates       bool
	priceGzip         bool
	peerGzip          atomic.Bool
}

func New(db *gorm.DB, base, gateway, key string) (*Sender, error) {
	u, err := url.Parse(base)
	if err != nil || u == nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") ||
		(u.Scheme != "https" && !(u.Scheme == "http" && (u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost" || u.Hostname() == "::1"))) ||
		gateway == "" || key == "" || strings.ContainsAny(gateway+key, "\r\n") {
		return nil, errors.New("invalid distributor delivery configuration")
	}
	flushStats := db.Migrator().HasTable(&model.AgencyOpsStatCheckpoint{})
	flushStates := db.Migrator().HasTable(&model.AgencyOpsStateCheckpoint{})
	if os.Getenv("OPS_DISTRIBUTOR_STATS_COALESCE") == "true" {
		if err := model.ValidateAgencyOpsStatIndex(db); err != nil {
			return nil, err
		}
	}
	if os.Getenv("OPS_DISTRIBUTOR_STATE_COALESCE") == "true" {
		if err := model.ValidateAgencyOpsStateIndex(db); err != nil {
			return nil, err
		}
	}
	return &Sender{DB: db, URL: strings.TrimRight(base, "/"), Gateway: gateway, Key: key, Now: time.Now, Owner: common.NewRequestId(), FlushStats: flushStats, FlushStates: flushStates,
		priceGzip: os.Getenv("OPS_DISTRIBUTOR_PRICE_GZIP_GATEWAY") == gateway,
		Client: &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
			Proxy: http.ProxyFromEnvironment, DialContext: (&net.Dialer{Timeout: time.Second, KeepAlive: 30 * time.Second}).DialContext,
			MaxConnsPerHost: 1, MaxIdleConnsPerHost: 1, IdleConnTimeout: 30 * time.Second, TLSHandshakeTimeout: time.Second,
		}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

func StartConfigured(ctx context.Context, db *gorm.DB) error {
	return startConfigured(ctx, db, new(sync.WaitGroup), false, nil)
}

// StartForHub joins the existing sender and its private wake socket to the
// Hub's drain barrier. Other callers retain their existing cancellation policy.
// admit runs after schema discovery but before starting any Hub role. It is
// required even when this particular Hub has no sender configured.
func StartForHub(ctx context.Context, db *gorm.DB, workers *sync.WaitGroup, admit func() error) error {
	return startConfigured(ctx, db, workers, true, admit)
}

func startConfigured(ctx context.Context, db *gorm.DB, workers *sync.WaitGroup, drain bool, admit func() error) error {
	if os.Getenv("OPS_DISTRIBUTOR_EVENTS_ENABLED") != "true" {
		if admit != nil {
			return admit()
		}
		return nil
	}
	s, err := New(db, os.Getenv("OPS_BRIDGE_URL"), os.Getenv("OPS_GATEWAY_ID"), os.Getenv("OPS_GATEWAY_KEY"))
	if err != nil {
		return err
	}
	if !db.Migrator().HasTable(&model.AgencyOpsEvent{}) || !db.Migrator().HasTable(&model.AgencyOpsObjectRevision{}) || !db.Migrator().HasTable(&model.AgencyOpsSenderLease{}) {
		return errors.New("distributor event schema requires migration")
	}
	if admit != nil {
		if err := admit(); err != nil {
			return err
		}
	}
	if err := listenForCommits(ctx, os.Getenv("OPS_DISTRIBUTOR_WAKE_SOCKET"), workers); err != nil {
		return err
	}
	workers.Go(func() { s.run(ctx, drain) })
	return nil
}

func (s *Sender) Run(ctx context.Context) {
	s.run(ctx, false)
}

func (s *Sender) run(ctx context.Context, drain bool) {
	resume, sampled := time.Time{}, time.Time{}
	load := 100.0
	// Every process that creates facts runs a sender. Only one may send at
	// once; a waking non-owner can hand the lease over within one second.
	// This works across containers without a shared in-memory channel.
	burstUntil := time.Time{}
	for ctx.Err() == nil {
		if time.Since(sampled) >= 5*time.Second {
			percent, err := cpu.Percent(500*time.Millisecond, false)
			sampled = time.Now()
			load = 100
			if err == nil && len(percent) > 0 {
				load = percent[0]
			}
			if load >= 70 || !resume.IsZero() && load >= 50 {
				resume = sampled.Add(30 * time.Second)
			}
			if !resume.IsZero() && sampled.After(resume) && load < 50 {
				resume = time.Time{}
			}
		}
		paused := load >= 70 || !resume.IsZero()
		wait := 30 * time.Second
		if ctx.Err() != nil {
			return
		}
		if !paused {
			stepCtx, cancel := context.WithTimeout(ctx, 7*time.Second)
			next, err := s.step(stepCtx, drain)
			wait = next
			cancel()
			if err != nil {
				common.SysError("distributor event delivery unavailable")
				wait = 30 * time.Second
			}
			if time.Now().Before(burstUntil) {
				wait = min(wait, time.Second)
			}
		} else {
			wait = 5 * time.Second
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-model.AgencyOpsEventWake:
			timer.Stop()
			burstUntil = time.Now().Add(5 * time.Second)
			// Pre-commit hints get bounded rechecks; explicit post-commit hints
			// below do not depend on how long that transaction took to commit.
			select {
			case <-ctx.Done():
				return
			case <-time.After(200 * time.Millisecond):
			}
		case <-model.AgencyOpsCommitted:
			timer.Stop()
			burstUntil = time.Now().Add(5 * time.Second)
			select {
			case <-ctx.Done():
				return
			case <-time.After(200 * time.Millisecond):
			}
		case <-timer.C:
		}
	}
}

func (s *Sender) claimLease(tx *gorm.DB, now int64) (bool, error) {
	lease := model.AgencyOpsSenderLease{ID: 1}
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&lease).Error; err != nil {
		return false, err
	}
	claim := tx.Model(&model.AgencyOpsSenderLease{}).Where("id = ? AND (until_ms <= ? OR owner = ?)", 1, now, s.Owner).
		Updates(map[string]any{"owner": s.Owner, "until_ms": now + 10000})
	if claim.Error != nil || claim.RowsAffected == 1 {
		return claim.RowsAffected == 1, claim.Error
	}
	// MySQL reports zero changed rows when the same owner renews at the
	// same millisecond. Verify ownership instead of treating it as a loss.
	err := tx.Where("id = ? AND owner = ? AND until_ms > ?", 1, s.Owner, now).First(&lease).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	return err == nil, err
}

// Step uses short claim/ack transactions; all HTTP is between them. Each event
// retains its ID on retry, including after a successful receive with a lost ACK.
func (s *Sender) Step(ctx context.Context) (time.Duration, error) {
	return s.step(ctx, false)
}

// Keep mixed batches and every redelivery byte-for-byte compatible with old receivers.
func priceBatch(events []model.AgencyOpsEvent) bool {
	for _, row := range events {
		var event struct {
			Kind string `json:"kind"`
		}
		if row.Attempts != 1 || common.Unmarshal([]byte(row.Payload), &event) != nil ||
			(event.Kind != "priceItems" && event.Kind != "prices" && event.Kind != "platformPrices") {
			return false
		}
	}
	return true
}

func (s *Sender) step(ctx context.Context, drain bool) (time.Duration, error) {
	now := s.Now().UnixMilli()
	if s.FlushStats || s.FlushStates {
		var owner bool
		err := s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			var err error
			owner, err = s.claimLease(tx, now)
			return err
		})
		if err != nil {
			return 30 * time.Second, err
		}
		if !owner {
			return time.Second, nil
		}
		// The lease is durable, but its row lock is released before taking
		// statistic locks. Each snapshot commits separately, so corrections
		// involving multiple buckets cannot deadlock with a whole flush page.
		if s.FlushStats {
			statsCtx, cancel := context.WithTimeout(ctx, time.Second)
			_, err = model.FlushAgencyOpsStats(s.DB.WithContext(statsCtx), now, false)
			cancel()
			if err != nil {
				common.SysError("distributor daily-stat flush unavailable; checkpoints retained")
			}
		}
		if s.FlushStates {
			stateCtx, cancel := context.WithTimeout(ctx, time.Second)
			_, err = model.FlushAgencyOpsStates(s.DB.WithContext(stateCtx), now, false)
			cancel()
			if err != nil {
				common.SysError("distributor report snapshot flush unavailable; checkpoints retained")
			}
		}
	}
	if ctx.Err() != nil {
		return time.Second, ctx.Err()
	}
	// Do not abandon an admitted claim between the HTTP response and its
	// durable ACK. Keep the original deadline, shorter than the sender lease.
	if drain {
		deadline, ok := ctx.Deadline()
		if !ok {
			return time.Second, errors.New("hub sender needs a bounded step")
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(context.WithoutCancel(ctx), deadline)
		defer cancel()
	}
	// Keep the closed set of queue states visible to PostgreSQL even for a
	// generic prepared plan. It cannot prove a partial index matches status = $1.
	// Priority, timestamps and all event data remain bound parameters.
	readyLanes := [...]string{"status = 'queued'", "status = 'retry'"}
	var leased []model.AgencyOpsEvent
	err := s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		owner, err := s.claimLease(tx, now)
		if err != nil {
			return err
		}
		if !owner {
			return nil
		}
		var expired model.AgencyOpsEvent
		err = tx.Where("status = 'leased' AND lease_until <= ?", now).Order("lease_until").First(&expired).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if err == nil {
			if err := tx.Model(&model.AgencyOpsEvent{}).Where("id = ? AND status = ? AND lease_until <= ?", expired.ID, "leased", now).
				Updates(map[string]any{"status": "retry", "next_at_ms": now, "lease_token": "", "lease_until": 0}).Error; err != nil {
				return err
			}
		}
		var candidates []model.AgencyOpsEvent
		// Equality on status/priority lets every database use the ordered due
		// index. An IN plus mixed-direction sort can scan a whole backlog.
		for _, priority := range []int{1, 0} {
			var lane []model.AgencyOpsEvent
			for _, predicate := range readyLanes {
				var rows []model.AgencyOpsEvent
				if err := tx.Where(predicate).Where("priority = ? AND next_at_ms <= ?", priority, now).Order("next_at_ms,id").Limit(10).Find(&rows).Error; err != nil {
					return err
				}
				lane = append(lane, rows...)
			}
			slices.SortFunc(lane, func(a, b model.AgencyOpsEvent) int {
				if a.NextAtMS != b.NextAtMS {
					if a.NextAtMS < b.NextAtMS {
						return -1
					}
					return 1
				}
				if a.ID < b.ID {
					return -1
				}
				if a.ID > b.ID {
					return 1
				}
				return 0
			})
			candidates = append(candidates, lane[:min(len(lane), 10-len(candidates))]...)
			if len(candidates) == 10 {
				break
			}
		}
		size := 0
		for _, row := range candidates {
			if (row.ErrorCode == "delivery_isolate" || row.StoredAgencyBody()) && len(leased) > 0 {
				break
			}
			if size+len(row.Payload) > 500*1024 && len(leased) > 0 {
				break
			}
			token := common.NewRequestId()
			result := tx.Model(&model.AgencyOpsEvent{}).Where("id = ? AND status IN ? AND next_at_ms <= ?", row.ID, []string{"queued", "retry"}, now).
				Updates(map[string]any{"status": "leased", "lease_token": token, "lease_until": now + 15000, "attempts": gorm.Expr("attempts + ?", 1)})
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected == 1 {
				row.LeaseToken = token
				row.Attempts++
				leased = append(leased, row)
				size += len(row.Payload)
			}
			if row.ErrorCode == "delivery_isolate" || row.StoredAgencyBody() {
				break
			}
		}
		return nil
	})
	if err != nil {
		return 30 * time.Second, err
	}
	if len(leased) == 0 {
		_ = s.DB.WithContext(ctx).Model(&model.AgencyOpsSenderLease{}).Where("id = ? AND owner = ?", 1, s.Owner).Update("until_ms", 0).Error
		wait := 30 * time.Second
		for _, predicate := range readyLanes {
			var next model.AgencyOpsEvent
			err := s.DB.WithContext(ctx).Select("id,next_at_ms").Where(predicate).Order("next_at_ms").First(&next).Error
			if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
				return 30 * time.Second, err
			}
			if err == nil {
				wait = min(wait, max(time.Second, time.Duration(next.NextAtMS-now)*time.Millisecond))
			}
		}
		for _, checkpoint := range []struct {
			enabled bool
			table   string
		}{
			{s.FlushStats, (model.AgencyOpsStatCheckpoint{}).TableName()},
			{s.FlushStates, (model.AgencyOpsStateCheckpoint{}).TableName()},
		} {
			if !checkpoint.enabled {
				continue
			}
			var due struct{ DueAtMS int64 }
			err := s.DB.WithContext(ctx).Table(checkpoint.table).Select("due_at_ms").Order("due_at_ms").Take(&due).Error
			if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
				return 30 * time.Second, err
			}
			if err == nil {
				wait = min(wait, max(time.Second, time.Duration(due.DueAtMS-now)*time.Millisecond))
			}
		}
		return wait, nil
	}
	// A manually requeued stored event must leave the database transaction
	// before any archive I/O. Never transmit a locator or a compressed envelope.
	var restoreErr error
	if len(leased) == 1 && leased[0].StoredAgencyBody() {
		var raw []byte
		raw, restoreErr = leased[0].OriginalAgencyPayload()
		leased[0].Payload = model.AgencyOpsPayload(raw)
	}
	var body bytes.Buffer
	body.WriteString(`{"schemaVersion":"1","events":[`)
	for i, row := range leased {
		if i > 0 {
			body.WriteByte(',')
		}
		body.WriteString(string(row.Payload))
	}
	body.WriteString(`]}`)
	var compressed bytes.Buffer
	wire := &body
	if s.priceGzip && s.peerGzip.Load() && body.Len() >= 1024 && body.Len() <= 512<<10 && priceBatch(leased) {
		z, err := gzip.NewWriterLevel(&compressed, gzip.BestSpeed)
		if err == nil {
			_, writeErr := z.Write(body.Bytes())
			if z.Close() == nil && writeErr == nil && compressed.Len() < body.Len() {
				wire = &compressed
			}
		}
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, s.URL+path, wire)
	if err != nil {
		return 30 * time.Second, err
	}
	request.Header.Set("Content-Type", "application/json")
	if wire == &compressed {
		request.Header.Set("Content-Encoding", "gzip")
	}
	request.Header.Set("X-Gateway-Id", s.Gateway)
	request.Header.Set("X-Gateway-Key", s.Key)
	var response *http.Response
	sendErr := restoreErr
	if sendErr == nil {
		response, sendErr = s.Client.Do(request)
	}
	s.peerGzip.Store(false)
	ack := map[string]bool{}
	invalid := false
	if sendErr == nil {
		raw, readErr := io.ReadAll(io.LimitReader(response.Body, 65537))
		response.Body.Close()
		var receipt struct {
			Data struct {
				Accepted   []string `json:"accepted"`
				Duplicates []string `json:"duplicates"`
				Durable    bool     `json:"durable"`
			} `json:"data"`
		}
		if response.StatusCode == 200 && readErr == nil && len(raw) <= 65536 && common.Unmarshal(raw, &receipt) == nil && receipt.Data.Durable {
			s.peerGzip.Store(response.Header.Get("X-Distributor-Accept-Encoding") == "gzip")
			for _, id := range append(receipt.Data.Accepted, receipt.Data.Duplicates...) {
				ack[id] = true
			}
		}
		// An older slot may reject the encoding during a rollout. Retry on
		// the existing schedule in plain JSON before isolating any event.
		invalid = wire == &body && (response.StatusCode == 409 || response.StatusCode == 400 || response.StatusCode == 413)
	}
	err = s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, row := range leased {
			state, code, delivered := "retry", "delivery_unavailable", int64(0)
			if ack[row.EventID] {
				state, code, delivered = "delivered", "", s.Now().UnixMilli()
			} else if invalid && len(leased) == 1 || !invalid && row.Attempts >= 8 {
				state, code = "dead", "delivery_needs_review"
			}
			delays := []int64{1000, 5000, 15000, 60000, 300000}
			next := s.Now().UnixMilli() + delays[min(row.Attempts-1, 4)] + row.ID%997
			if invalid && len(leased) > 1 {
				// Isolate a rejected batch on retry; a poison message cannot move
				// all its valid neighbours directly to dead-letter.
				code = "delivery_isolate"
			}
			if err := tx.Model(&model.AgencyOpsEvent{}).Where("id = ? AND status = ? AND lease_token = ?", row.ID, "leased", row.LeaseToken).
				Updates(map[string]any{"status": state, "error_code": code, "next_at_ms": next, "delivered_ms": delivered, "lease_token": "", "lease_until": 0}).Error; err != nil {
				return err
			}
		}
		if err := tx.Model(&model.AgencyOpsSenderLease{}).Where("id = ? AND owner = ?", 1, s.Owner).Update("until_ms", 0).Error; err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return time.Second, err
	}
	if len(ack) == 0 {
		return time.Second, nil
	}
	return 200 * time.Millisecond, nil
}
