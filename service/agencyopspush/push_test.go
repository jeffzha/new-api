package agencyopspush

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/syncarchive"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
)

// Compare local transaction latency with/without event capture. This runs only
// against explicit disposable test databases; no sender or remote request runs.
func BenchmarkDistributorCapture(b *testing.B) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		b.Run(dialect, func(b *testing.B) {
			var driver gorm.Dialector
			switch dialect {
			case "sqlite":
				driver = sqlite.Open(filepath.Join(b.TempDir(), "capture.sqlite3"))
			case "mysql":
				dsn := os.Getenv("AGENCY_HUB_TEST_MYSQL_DSN")
				if dsn == "" || os.Getenv("AGENCY_HUB_RUN_EXTERNAL_DB_TESTS") != "1" {
					b.Skip("isolated MySQL is not configured")
				}
				driver = mysql.Open(dsn)
			case "postgres":
				dsn := os.Getenv("AGENCY_HUB_TEST_POSTGRES_DSN")
				if dsn == "" || os.Getenv("AGENCY_HUB_RUN_EXTERNAL_DB_TESTS") != "1" {
					b.Skip("isolated PostgreSQL is not configured")
				}
				driver = postgres.New(postgres.Config{DSN: dsn, PreferSimpleProtocol: true})
			}
			db, err := gorm.Open(driver, &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
			require.NoError(b, err)
			pool, err := db.DB()
			require.NoError(b, err)
			b.Cleanup(func() { _ = pool.Close() })
			pool.SetMaxOpenConns(1)
			if dialect == "sqlite" {
				require.NoError(b, db.Exec("PRAGMA journal_mode=WAL").Error)
			}
			for _, enabled := range []string{"false", "true"} {
				b.Run("events_"+enabled, func(b *testing.B) {
					b.StopTimer()
					b.Setenv("OPS_DISTRIBUTOR_EVENTS_ENABLED", "false")
					tables := []any{&model.AgencyUsageFact{}, &model.AgencyFundingLedger{}, &model.AgencyBillingJournal{}, &model.AgencyOpsEvent{}, &model.AgencyOpsObjectRevision{}}
					require.NoError(b, db.Migrator().DropTable(tables...))
					require.NoError(b, db.AutoMigrate(tables...))
					// Warm the actual capture schemas, connection and transaction path.
					write := func(index int) {
						key := fmt.Sprintf("capture-%d", index)
						agency := int64(7)
						require.NoError(b, db.Transaction(func(tx *gorm.DB) error {
							if err := tx.Create(&model.AgencyUsageFact{EventID: key, UserID: 301, AgencyID: &agency, ComponentID: "default", ModelKey: "model", OriginModelName: "gpt-4o", ChargedQuota: 100}).Error; err != nil {
								return err
							}
							if err := tx.Create(&model.AgencyFundingLedger{OperationID: key, UserID: 301, MoneySeq: int64(index), SourceKind: "consume", PaidDelta: -100, PaidAfter: 1000, CurrencyCode: "CNY"}).Error; err != nil {
								return err
							}
							return tx.Create(&model.AgencyBillingJournal{ChargeID: key, UserID: 301, Status: "settled", BusinessStatus: "succeeded", PricingSnapshot: "{}", BillingBasis: "{}", ChargedTotalQuota: 100, CurrencyCode: "CNY", Revision: 1, Version: 1}).Error
						}))
					}
					b.Setenv("OPS_DISTRIBUTOR_EVENTS_ENABLED", enabled)
					for index := range 10 {
						write(-index - 1)
					}
					samples := make([]time.Duration, b.N)
					b.ResetTimer()
					b.StartTimer()
					for index := range b.N {
						started := time.Now()
						write(index)
						samples[index] = time.Since(started)
					}
					b.StopTimer()
					slices.Sort(samples)
					b.ReportMetric(float64(samples[(len(samples)*95+99)/100-1].Nanoseconds())/1e6, "p95-ms")
					var events int64
					require.NoError(b, db.Model(&model.AgencyOpsEvent{}).Count(&events).Error)
					expected := int64(0)
					if enabled == "true" {
						expected = int64((b.N + 10) * 3)
					}
					require.Equal(b, expected, events)
				})
			}
		})
	}
}

func TestBridgeCommitWakesPrivateSender(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("production transport is a Linux container Unix datagram")
	}
	directory, err := os.MkdirTemp("", "ops-wake-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	path := filepath.Join(directory, "private", "wake.sock")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var workers sync.WaitGroup
	require.NoError(t, listenForCommits(ctx, path, &workers))
	require.Error(t, listenForCommits(ctx, path, &workers), "a live listener must not be replaced")
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0600), info.Mode().Perm())
	for len(model.AgencyOpsCommitted) > 0 {
		<-model.AgencyOpsCommitted
	}
	t.Setenv("OPS_DISTRIBUTOR_EVENTS_ENABLED", "true")
	t.Setenv("OPS_DISTRIBUTOR_WAKE_SOCKET", path)
	NotifyConfiguredCommit()
	select {
	case <-model.AgencyOpsCommitted:
	case <-time.After(time.Second):
		t.Fatal("committed bridge change did not wake sender")
	}
	t.Setenv("OPS_DISTRIBUTOR_EVENTS_ENABLED", "false")
	NotifyConfiguredCommit()
	assert.Empty(t, model.AgencyOpsCommitted)
	assert.False(t, notifyCommit(filepath.Join(directory, "missing.sock")), "lost hints are recoverable, not command failures")
	file := filepath.Join(directory, "private", "ordinary-file")
	require.NoError(t, os.WriteFile(file, []byte("keep"), 0600))
	assert.Error(t, listenForCommits(ctx, file, &workers))
	content, err := os.ReadFile(file)
	require.NoError(t, err)
	assert.Equal(t, "keep", string(content))
	public := filepath.Join(directory, "public")
	require.NoError(t, os.Mkdir(public, 0755))
	require.NoError(t, os.Chmod(public, 0755))
	assert.Error(t, listenForCommits(ctx, filepath.Join(public, "wake.sock"), &workers))
	cancel()
	workers.Wait()
	_, err = os.Lstat(path)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestDistributorEventsAcrossDatabases(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			var driver gorm.Dialector
			switch dialect {
			case "sqlite":
				driver = sqlite.Open(filepath.Join(t.TempDir(), "events.sqlite3") + "?_pragma=busy_timeout(30000)&_pragma=journal_mode(WAL)&_txlock=immediate")
			case "mysql":
				dsn := os.Getenv("AGENCY_HUB_TEST_MYSQL_DSN")
				if dsn == "" || os.Getenv("AGENCY_HUB_RUN_EXTERNAL_DB_TESTS") != "1" {
					t.Skip("isolated MySQL is not configured")
				}
				driver = mysql.Open(dsn)
			case "postgres":
				dsn := os.Getenv("AGENCY_HUB_TEST_POSTGRES_DSN")
				if dsn == "" || os.Getenv("AGENCY_HUB_RUN_EXTERNAL_DB_TESTS") != "1" {
					t.Skip("isolated PostgreSQL is not configured")
				}
				driver = postgres.New(postgres.Config{DSN: dsn, PreferSimpleProtocol: true})
			}
			db, err := gorm.Open(driver, &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
			require.NoError(t, err)
			pool, err := db.DB()
			require.NoError(t, err)
			t.Cleanup(func() { _ = pool.Close() })
			previousDatabase := common.MainDatabaseType()
			common.SetMainDatabaseType(common.DatabaseType(dialect))
			t.Cleanup(func() { common.SetMainDatabaseType(previousDatabase) })
			pool.SetMaxOpenConns(2)
			t.Setenv("OPS_DISTRIBUTOR_EVENTS_ENABLED", "false")
			require.NoError(t, db.Migrator().DropTable(model.AgencyModels()...))
			require.NoError(t, db.Migrator().DropTable(&model.User{}))
			// Fresh startup and repeated startup must retain all queue indexes.
			for range 2 {
				require.NoError(t, model.MigrateAgency(db))
			}
			require.True(t, db.Migrator().HasIndex(&model.AgencyOpsEvent{}, "idx_agency_ops_event_due"))
			t.Run("reviewed bodies require exact scoped proof and survive replay", func(t *testing.T) {
				t.Setenv("OPS_DISTRIBUTOR_OUTBOX_TENANT", "tenant-a")
				t.Setenv("OPS_GATEWAY_ID", "local-fixture")
				t.Setenv("OPS_DISTRIBUTOR_OUTBOX_D1", "false")
				at := time.Now().UnixMilli()
				cutoff := time.Now().Add(-31 * 24 * time.Hour).UnixMilli()
				var original []model.AgencyOpsEvent
				var proofs []model.AgencyOpsReview
				for i, k := range []string{"journals", "allocations", "funding", "usage", "commission", "funding", "journals", "funding", "journals", "allocations"} {
					id := fmt.Sprintf("proof-%d", i)
					raw := fmt.Sprintf(`{"kind":%q,"eventId":%q,"objectId":12,"revision":%d,"record":{"id":12,"amount":100.00,"snapshot":%q}}`, k, id, i+1, strings.Repeat("历史-9", 180))
					row := model.AgencyOpsEvent{EventID: id, Payload: model.AgencyOpsPayload(raw), PayloadHash: syncarchive.Digest([]byte(raw)), Status: "delivered", CreatedAtMS: cutoff - 200, DeliveredMS: cutoff - 100}
					if i == 7 {
						row.Status = "dead"
						row.DeliveredMS = 0
					}
					if i == 8 {
						row.LeaseToken = "busy"
						row.LeaseUntil = at + 5000
					}
					require.NoError(t, db.Create(&row).Error)
					original = append(original, row)
					proofs = append(proofs, model.AgencyOpsReview{ID: row.ID, EventID: id, Hash: row.PayloadHash, OutboxD1: "tenant-a/local-fixture"})
				}
				ids := []int64{}
				for _, r := range original {
					ids = append(ids, r.ID)
				}
				t.Cleanup(func() { require.NoError(t, db.Where("id IN ?", ids).Delete(&model.AgencyOpsEvent{}).Error) })
				assert.Empty(t, model.AgencyOpsReviewScope())
				require.NoError(t, model.AcknowledgeAgencyOpsReview(db, proofs[9:], at))
				t.Setenv("OPS_DISTRIBUTOR_OUTBOX_D1", "true")
				require.Equal(t, proofs[0].OutboxD1, model.AgencyOpsReviewScope())
				proofs[5].OutboxD1 = "tenant-b/local-fixture"
				proofs[6].OutboxD1 = ""
				proofs[6].EventID = ""
				bad := proofs[1]
				bad.Hash = strings.Repeat("b", 64)
				bad.OutboxD1 = ""
				require.Error(t, model.AcknowledgeAgencyOpsReview(db, []model.AgencyOpsReview{proofs[0], bad}, at))
				var check model.AgencyOpsEvent
				require.NoError(t, db.First(&check, ids[0]).Error)
				require.Equal(t, original[0], check)
				bad = proofs[0]
				bad.EventID = "different"
				require.Error(t, model.AcknowledgeAgencyOpsReview(db, []model.AgencyOpsReview{bad}, at))
				require.Error(t, model.AcknowledgeAgencyOpsReview(db, []model.AgencyOpsReview{proofs[0], proofs[0]}, at))
				for range 2 {
					require.NoError(t, model.AcknowledgeAgencyOpsReview(db, proofs, at))
				}
				var stored []model.AgencyOpsEvent
				require.NoError(t, db.Order("id").Find(&stored).Error)
				require.Len(t, stored, len(original))
				for i, row := range stored {
					original[i].ReviewedAtMS = at
					if i < 3 {
						require.Less(t, len(row.Payload), len(original[i].Payload))
						require.True(t, row.StoredAgencyBody())
						raw, err := row.OriginalAgencyPayload()
						require.NoError(t, err)
						row.Payload = model.AgencyOpsPayload(raw)
					}
					require.Equal(t, original[i], row)
				}
				preview, _, err := model.ReadAgencyOpsStorage(db, cutoff, 0)
				require.NoError(t, err)
				require.Equal(t, "already_compressed", preview.Items[0].Reason)
				candidates, _, err := model.ReadAgencyOpsRetention(db, cutoff, 0)
				require.NoError(t, err)
				for _, item := range candidates {
					require.Greater(t, item.ID, ids[2])
				}
				_, _, err = model.RestoreAgencyOpsInline(db, 0, true)
				require.Error(t, err)
				t.Setenv("OPS_DISTRIBUTOR_OUTBOX_D1", "false")
				t.Setenv("OPS_GATEWAY_ID", "other")
				_, _, err = model.RestoreAgencyOpsInline(db, 0, true)
				require.Error(t, err)
				t.Setenv("OPS_GATEWAY_ID", "local-fixture")
				tampered := stored[0]
				tampered.Payload = tampered.Payload[:len(tampered.Payload)-7] + `AAAAA"}`
				_, err = tampered.OriginalAgencyPayload()
				require.Error(t, err)
				n, _, err := model.RestoreAgencyOpsInline(db, 0, false)
				require.NoError(t, err)
				require.Equal(t, 3, n)
				require.NoError(t, db.Model(&stored[0]).Update("status", "retry").Error)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					b, e := io.ReadAll(r.Body)
					assert.NoError(t, e)
					assert.Equal(t, `{"schemaVersion":"1","events":[`+string(original[0].Payload)+`]}`, string(b))
					_, _ = w.Write([]byte(`{"data":{"durable":true,"accepted":["proof-0"]}}`))
				}))
				defer server.Close()
				sender, err := New(db, server.URL, "local-fixture", "local-fixture")
				require.NoError(t, err)
				_, err = sender.Step(t.Context())
				require.NoError(t, err)
				n, _, err = model.RestoreAgencyOpsInline(db, 0, true)
				require.NoError(t, err)
				require.Equal(t, 3, n)
				n, _, err = model.RestoreAgencyOpsInline(db, 0, true)
				require.NoError(t, err)
				require.Zero(t, n)
				var restored []model.AgencyOpsEvent
				require.NoError(t, db.Order("id").Find(&restored).Error)
				require.Len(t, restored, len(original))
				require.Equal(t, original[1:], restored[1:])
				require.Equal(t, original[0].Payload, restored[0].Payload)
				require.Equal(t, "delivered", restored[0].Status)
				require.Equal(t, 1, restored[0].Attempts)
			})
			t.Run("mixed queue and lease expiry", func(t *testing.T) {
				now := time.UnixMilli(1700000000000)
				ms := now.UnixMilli()
				rows := []model.AgencyOpsEvent{
					{EventID: "retry", Status: "retry", NextAtMS: ms - 1},
					{EventID: "queued", Status: "queued", NextAtMS: ms - 1},
					{EventID: "expired", Status: "leased", LeaseUntil: ms, LeaseToken: "old"},
					{EventID: "urgent", Status: "queued", NextAtMS: ms, Priority: 1},
					{EventID: "live", Status: "leased", LeaseUntil: ms + 15000, LeaseToken: "live"},
					{EventID: "later", Status: "queued", NextAtMS: ms + 5000},
					{EventID: "backoff", Status: "retry", NextAtMS: ms + 2200, Priority: 1},
					{EventID: "done", Status: "delivered"},
					{EventID: "error", Status: "dead"},
				}
				for i := range rows {
					rows[i].Payload = model.AgencyOpsPayload(fmt.Sprintf(`{"eventId":%q}`, rows[i].EventID))
				}
				require.NoError(t, db.Create(&rows).Error)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var batch struct{ Events []struct{ EventID string } }
					assert.NoError(t, common.DecodeJson(r.Body, &batch))
					var ids []string
					for _, event := range batch.Events {
						ids = append(ids, event.EventID)
					}
					assert.Equal(t, []string{"urgent", "retry", "queued", "expired"}, ids)
					_, _ = w.Write([]byte(`{"data":{"durable":true,"accepted":["urgent","retry","queued","expired"]}}`))
				}))
				defer server.Close()
				sender, err := New(db, server.URL, "local-fixture", "local-fixture")
				require.NoError(t, err)
				sender.Now = func() time.Time { return now }
				_, err = sender.Step(t.Context())
				require.NoError(t, err)
				wait, err := sender.Step(t.Context())
				require.NoError(t, err)
				assert.Equal(t, 2200*time.Millisecond, wait)
				var stored []model.AgencyOpsEvent
				require.NoError(t, db.Order("id").Find(&stored).Error)
				require.Len(t, stored, len(rows))
				for _, row := range stored[:4] {
					assert.Equal(t, "delivered", row.Status)
					assert.Equal(t, 1, row.Attempts)
					assert.Empty(t, row.LeaseToken)
				}
				assert.Equal(t, rows[4:], stored[4:])
			})
			require.NoError(t, db.Migrator().DropTable(model.AgencyModels()...))
			// Start with the released business schema and an existing fact, then
			// upgrade twice without rewriting history or generating a full scan.
			// The released schema uses these unchanged business models; only the
			// event/checkpoint tables are excluded from the upgrade fixture.
			for _, table := range model.AgencyModels() {
				switch table.(type) {
				case *model.AgencyOpsEvent, *model.AgencyOpsObjectRevision, *model.AgencyOpsSenderLease, *model.AgencyOpsStatCheckpoint, *model.AgencyOpsStateCheckpoint:
					continue
				}
				require.NoError(t, db.AutoMigrate(table), "released model %s", reflect.TypeOf(table))
			}
			existing := model.AgencyUsageFact{EventID: "old-fact", UserID: 301, ComponentID: "default", ModelKey: "model", OriginModelName: "gpt-4o"}
			require.NoError(t, db.Create(&existing).Error)
			for range 2 {
				require.NoError(t, model.MigrateAgency(db))
			}
			require.True(t, db.Migrator().HasIndex(&model.AgencyOpsEvent{}, "idx_agency_ops_event_due"))
			require.NoError(t, db.AutoMigrate(&model.Agency{}))
			t.Setenv("OPS_DISTRIBUTOR_EVENTS_ENABLED", "true")
			tx := db.Begin()
			require.NoError(t, tx.Error)
			rolledBack := model.AgencyUsageFact{EventID: "rolled-back", UserID: 301, ComponentID: "default", ModelKey: "model", OriginModelName: "gpt-4o"}
			require.NoError(t, tx.Create(&rolledBack).Error)
			require.NoError(t, tx.Rollback().Error)
			var count int64
			require.NoError(t, db.Model(&model.AgencyOpsEvent{}).Count(&count).Error)
			require.Zero(t, count)
			agency := int64(7)
			fact := model.AgencyUsageFact{EventID: "new-fact", UserID: 301, AgencyID: &agency, ComponentID: "default", ModelKey: "model", OriginModelName: "gpt-4o", ChargedQuota: 100}
			require.NoError(t, db.Create(&fact).Error)
			require.NoError(t, db.Model(&model.AgencyUsageFact{}).Where("id = ?", -1).Update("charged_quota", 80).Error)
			require.NoError(t, db.Model(&fact).Update("charged_quota", 90).Error)
			withdrawal := model.AgencyWithdrawal{RequestNo: "withdrawal-case", AgencyID: agency, CurrencyCode: "CNY", AmountMicros: 1000000, Status: "submitted", Version: 1, AccountSnapshot: "secret-account-snapshot", PaymentReference: "secret-bank-reference"}
			require.NoError(t, db.Create(&withdrawal).Error)
			require.NoError(t, db.Model(&withdrawal).Updates(map[string]any{"status": "payment_unknown", "version": 2}).Error)
			var events []model.AgencyOpsEvent
			require.NoError(t, db.Order("id").Find(&events).Error)
			require.Len(t, events, 4)
			assert.NotContains(t, events[2].Payload, "secret-account-snapshot")
			assert.NotContains(t, events[2].Payload, "secret-bank-reference")
			var updated map[string]any
			require.NoError(t, common.Unmarshal([]byte(events[1].Payload), &updated))
			assert.Equal(t, float64(2), updated["revision"])
			assert.Equal(t, float64(90), updated["record"].(map[string]any)["charged_quota"])
			// The receiver persists, but its first ACK is lost. Replay must use
			// exactly the same event IDs and must not create a second fact.
			received := map[string]bool{}
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, path, r.URL.Path)
				assert.Equal(t, "fixture-private-key", r.Header.Get("X-Gateway-Key"))
				var batch struct {
					Events []struct {
						EventID string `json:"eventId"`
					} `json:"events"`
				}
				require.NoError(t, common.DecodeJson(r.Body, &batch))
				ids := []string{}
				for _, e := range batch.Events {
					received[e.EventID] = true
					ids = append(ids, e.EventID)
				}
				calls++
				if calls == 1 {
					w.WriteHeader(503)
					return
				}
				body, err := common.Marshal(map[string]any{"data": map[string]any{"accepted": ids, "durable": true}})
				require.NoError(t, err)
				_, _ = w.Write(body)
			}))
			defer server.Close()
			sender, err := New(db, server.URL, "fixture-gateway", "fixture-private-key")
			require.NoError(t, err)
			now := time.Now()
			sender.Now = func() time.Time { return now }
			_, err = sender.Step(t.Context())
			require.NoError(t, err)
			assert.Len(t, received, 4)
			now = now.Add(5 * time.Second)
			_, err = sender.Step(t.Context())
			require.NoError(t, err)
			assert.Len(t, received, 4)
			require.NoError(t, db.Model(&model.AgencyOpsEvent{}).Where("status = ?", "delivered").Count(&count).Error)
			assert.Equal(t, int64(4), count)
			_, err = sender.Step(t.Context())
			require.NoError(t, err)
			assert.Equal(t, 2, calls)
			var old model.AgencyUsageFact
			require.NoError(t, db.First(&old, existing.ID).Error)
			assert.Equal(t, "old-fact", old.EventID)
			// A management change takes priority over a backlog of ordinary facts.
			require.NoError(t, model.CaptureAgencyOpsChangeTx(db, "source_price", agency))
			var priority model.AgencyOpsEvent
			require.NoError(t, db.Where("priority = ?", 1).First(&priority).Error)
			assert.Contains(t, priority.Payload, `"kind":"source_price"`)
			// Exercise MySQL's >64 KiB payload storage rather than assuming TEXT
			// has the same capacity as PostgreSQL and SQLite.
			// The original business table intentionally still has its existing TEXT
			// limit. Exercise the independent event storage through its capture API.
			large := model.AgencyUsageFact{ID: 90001, EventID: "large", UserID: 301, ComponentID: "default", ModelKey: "model", OriginModelName: "gpt-4o", CumulativeUsage: strings.Repeat("x", 70000)}
			require.NoError(t, model.AgencyOpsTransaction(db, func(tx *gorm.DB) error {
				return model.CaptureAgencyOpsRecordTx(tx, &large)
			}))
			var largeEvent model.AgencyOpsEvent
			require.NoError(t, db.Where("payload LIKE ?", "%large%").First(&largeEvent).Error)
			assert.Greater(t, len(largeEvent.Payload), 70000)
			// A rejected batch must isolate its members even on the last retry,
			// not dead-letter valid neighbours without trying them individually.
			require.NoError(t, db.Model(&model.AgencyOpsEvent{}).Where("status = ?", "queued").Updates(map[string]any{"attempts": 7}).Error)
			server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var batch struct {
					Events []map[string]any `json:"events"`
				}
				require.NoError(t, common.DecodeJson(r.Body, &batch))
				if len(batch.Events) > 1 || batch.Events[0]["kind"] == "source_price" {
					w.WriteHeader(400)
					return
				}
				body, err := common.Marshal(map[string]any{"data": map[string]any{"accepted": []any{batch.Events[0]["eventId"]}, "durable": true}})
				require.NoError(t, err)
				_, _ = w.Write(body)
			})
			now = now.Add(10 * time.Second)
			_, err = sender.Step(t.Context())
			require.NoError(t, err)
			require.NoError(t, db.First(&priority, priority.ID).Error)
			assert.Equal(t, "retry", priority.Status)
			now = now.Add(10 * time.Minute)
			for range 2 {
				_, err = sender.Step(t.Context())
				require.NoError(t, err)
			}
			require.NoError(t, db.First(&priority, priority.ID).Error)
			require.NoError(t, db.First(&largeEvent, largeEvent.ID).Error)
			assert.Equal(t, "dead", priority.Status)
			assert.Equal(t, "delivered", largeEvent.Status)
			// Exercise real local recharge/reservation/refund writers with event
			// capture enabled, including the conditional empty-model updates.
			t.Setenv("OPS_DISTRIBUTOR_EVENTS_ENABLED", "false")
			require.NoError(t, db.AutoMigrate(&model.User{}))
			require.NoError(t, model.MigrateAgency(db))
			require.NoError(t, model.MigrateAgency(db))
			t.Setenv("OPS_DISTRIBUTOR_EVENTS_ENABLED", "true")
			user := model.User{Username: "ops-event-funding-" + dialect, Password: "fixture-password-not-used",
				AffCode: "ops-funding-" + dialect, Role: common.RoleCommonUser, Status: common.UserStatusEnabled,
				BillingMode: model.AgencyDurableBillingMode, FundingVersion: 1, Quota: 100}
			require.NoError(t, db.Create(&user).Error)
			require.NoError(t, db.Create(&model.AgencyFundingAccount{UserID: int64(user.Id), Version: 1}).Error)
			require.NoError(t, model.AgencyOpsTransaction(db, func(tx *gorm.DB) error {
				return model.RecordAgencyTopup(tx, int64(user.Id), "payment", "ops-funding-"+dialect, "payment_callback", 100, 0)
			}))
			require.NoError(t, db.Model(&model.AgencyOpsEvent{}).Count(&count).Error)
			beforeReplay := count
			require.NoError(t, model.AgencyOpsTransaction(db, func(tx *gorm.DB) error {
				return model.RecordAgencyTopup(tx, int64(user.Id), "payment", "ops-funding-"+dialect, "payment_callback", 100, 0)
			}))
			require.NoError(t, db.Model(&model.AgencyOpsEvent{}).Count(&count).Error)
			assert.Equal(t, beforeReplay, count, "idempotent recharge must not create another delivery")
			require.NoError(t, model.AgencyOpsTransaction(db, func(tx *gorm.DB) error {
				_, err := model.TryReserveUserQuotaAndAgencyTx(tx, user.Id, 50, "ops-charge-"+dialect, 50)
				return err
			}))
			require.NoError(t, model.AgencyOpsTransaction(db, func(tx *gorm.DB) error {
				_, _, err := model.ReverseAgencyTopupTx(tx, model.AgencyFundingReversalInput{
					RefundID: "ops-refund-" + dialect, SourceOperationID: "ops-funding-" + dialect, UserID: int64(user.Id), Quota: 100, CurrencyCode: "CNY"})
				return err
			}))
			var history []model.AgencyOpsEvent
			require.NoError(t, db.Where("id > ?", largeEvent.ID).Find(&history).Error)
			kinds := map[string]bool{}
			for _, event := range history {
				var payload map[string]any
				require.NoError(t, common.Unmarshal([]byte(event.Payload), &payload))
				kinds[payload["kind"].(string)] = true
			}
			for _, kind := range []string{"wallets", "funding", "fundingLots", "allocations", "topups", "reversals", "debts"} {
				assert.True(t, kinds[kind], "real workflow must publish %s", kind)
			}
			require.NoError(t, db.Model(&model.AgencyOpsEvent{}).Count(&count).Error)
			beforeRollback := count
			err = model.AgencyOpsTransaction(db, func(tx *gorm.DB) error {
				if err := tx.Model(&model.AgencyFundingAccount{}).Where("user_id = ?", user.Id).Update("version", gorm.Expr("version + 1")).Error; err != nil {
					return err
				}
				return errors.New("fixture rollback")
			})
			require.Error(t, err)
			require.NoError(t, db.Model(&model.AgencyOpsEvent{}).Count(&count).Error)
			assert.Equal(t, beforeRollback, count)
			// Losing the row lease while HTTP is in flight must make the old ACK
			// harmless. The next owner replays the same immutable event.
			require.NoError(t, db.Model(&model.AgencyOpsEvent{}).Where("status IN ?", []string{"queued", "retry"}).
				Updates(map[string]any{"status": "delivered"}).Error)
			require.NoError(t, db.Model(&fact).Update("charged_quota", 85).Error)
			var leaseEvent model.AgencyOpsEvent
			require.NoError(t, db.Where("status = ?", "queued").First(&leaseEvent).Error)
			server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.NoError(t, db.Model(&model.AgencyOpsEvent{}).Where("id = ?", leaseEvent.ID).
					Updates(map[string]any{"lease_token": "replacement-owner", "lease_until": now.Add(15 * time.Second).UnixMilli()}).Error)
				body, err := common.Marshal(map[string]any{"data": map[string]any{"accepted": []string{leaseEvent.EventID}, "durable": true}})
				require.NoError(t, err)
				_, _ = w.Write(body)
			})
			_, err = sender.Step(t.Context())
			require.NoError(t, err)
			require.NoError(t, db.First(&leaseEvent, leaseEvent.ID).Error)
			assert.Equal(t, "leased", leaseEvent.Status)
			assert.Equal(t, "replacement-owner", leaseEvent.LeaseToken)
			now = now.Add(20 * time.Second)
			server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := common.Marshal(map[string]any{"data": map[string]any{"duplicates": []string{leaseEvent.EventID}, "durable": true}})
				require.NoError(t, err)
				_, _ = w.Write(body)
			})
			_, err = sender.Step(t.Context())
			require.NoError(t, err)
			require.NoError(t, db.First(&leaseEvent, leaseEvent.ID).Error)
			assert.Equal(t, "delivered", leaseEvent.Status)
			assert.Equal(t, 2, leaseEvent.Attempts)
			// Once reviewed, immutable events leave the nightly candidate range.
			// A later-committing smaller ID still remains independently eligible.
			reviewAt := time.Now().UnixMilli()
			require.NoError(t, db.Model(&model.AgencyOpsEvent{}).Where("id > ?", 0).Update("created_at_ms", reviewAt-1000).Error)
			page, err := model.ReadAgencyOpsReview(db, reviewAt)
			require.NoError(t, err)
			require.NotEmpty(t, page)
			acks := make([]model.AgencyOpsReview, 0, len(page))
			for _, event := range page {
				acks = append(acks, model.AgencyOpsReview{ID: event.ID, Hash: event.PayloadHash})
			}
			require.NoError(t, model.AcknowledgeAgencyOpsReview(db, acks, reviewAt))
			require.NoError(t, model.AcknowledgeAgencyOpsReview(db, acks, reviewAt))
			bad := []model.AgencyOpsReview{{ID: acks[0].ID, Hash: strings.Repeat("0", 64)}}
			require.Error(t, model.AcknowledgeAgencyOpsReview(db, bad, reviewAt))
			late := model.AgencyOpsEvent{ID: 8000002, EventID: "review-high", Payload: "{}", PayloadHash: strings.Repeat("a", 64), Status: "delivered", CreatedAtMS: reviewAt - 500}
			require.NoError(t, db.Create(&late).Error)
			require.NoError(t, model.AcknowledgeAgencyOpsReview(db, []model.AgencyOpsReview{{ID: late.ID, Hash: late.PayloadHash}}, reviewAt))
			late.ID, late.EventID = 8000001, "review-late-lower-id"
			require.NoError(t, db.Create(&late).Error)
			page, err = model.ReadAgencyOpsReview(db, reviewAt)
			require.NoError(t, err)
			require.Len(t, page, 1)
			assert.Equal(t, int64(8000001), page[0].ID)
			// Bulk subtree changes emit one identity-only notification for each
			archiveRoot := t.TempDir()
			require.NoError(t, os.Chmod(archiveRoot, 0700))
			t.Setenv("OPS_DISTRIBUTOR_ARCHIVE_DIR", archiveRoot)
			cutoff := time.Now().Add(-31 * 24 * time.Hour).UnixMilli()
			original := []byte(`{"eventId":"retention-fixture","kind":"usage","objectId":1,"revision":1,"record":{"id":1,"origin_model_name":"provider/model-name-preserved-in-the-immutable-archive","input_tokens":12,"output_tokens":7}}`)
			retained := model.AgencyOpsEvent{EventID: "retention-fixture", Payload: model.AgencyOpsPayload(original), PayloadHash: syncarchive.Digest(original), Status: "delivered", CreatedAtMS: cutoff - 2000, DeliveredMS: cutoff - 1000, ReviewedAtMS: reviewAt}
			require.NoError(t, db.Create(&retained).Error)
			// Preview counts UTF-8 bytes, not characters, and never rewrites a
			// queue row or creates archive packs. Each page has an independent PK
			// cursor; a later low-ID commit is found by a new pass from zero.
			previewFixtures := make([]model.AgencyOpsEvent, 101)
			for i := range previewFixtures {
				body := []byte(`{"fixture":"` + strings.Repeat("预览", 40) + `"}`)
				previewFixtures[i] = model.AgencyOpsEvent{ID: 9000000 + int64(i), EventID: fmt.Sprintf("storage-%d", i), Payload: model.AgencyOpsPayload(body), PayloadHash: syncarchive.Digest(body), Status: "delivered", CreatedAtMS: cutoff - 2000, DeliveredMS: cutoff - 1000, ReviewedAtMS: reviewAt}
			}
			previewFixtures[1].Status = "queued"
			previewFixtures[2].CreatedAtMS = time.Now().UnixMilli()
			previewFixtures[3].ReviewedAtMS = 0
			previewFixtures[4].Payload = "{}"
			previewFixtures[5].PayloadHash = strings.Repeat("0", 64)
			previewFixtures[6].Payload = model.AgencyOpsPayload(`{"large":"` + strings.Repeat("a", 500*1024) + `"}`)
			previewFixtures[7].Payload = model.AgencyOpsPayload(`{"_syncArchiveV1":"` + strings.Repeat("a", 64) + `:` + strings.Repeat("b", 64) + `"}`)
			previewFixtures[8].LeaseToken = "pending"
			previewFixtures[9].ErrorCode = "unresolved"
			previewFixtures[10].LeaseUntil = reviewAt
			require.NoError(t, db.Create(&previewFixtures).Error)
			storage, verifiedBodies, err := model.ReadAgencyOpsStorage(db, cutoff, previewFixtures[0].ID-1)
			require.NoError(t, err)
			require.Len(t, storage.Items, 100)
			assert.True(t, storage.More)
			assert.Equal(t, previewFixtures[99].ID, storage.Next)
			assert.EqualValues(t, len(previewFixtures[0].Payload), storage.Items[0].BodyBytes)
			for i, reason := range []string{"needs_ops_verification", "delivery_incomplete", "retention_window", "review_missing", "no_space_gain", "content_mismatch", "verification_budget", "already_archived"} {
				assert.Equal(t, reason, storage.Items[i].Reason)
			}
			assert.Len(t, verifiedBodies, 90)
			for _, item := range storage.Items[8:11] {
				assert.Equal(t, "delivery_incomplete", item.Reason)
			}
			lastPage, _, err := model.ReadAgencyOpsStorage(db, cutoff, storage.Next)
			require.NoError(t, err)
			require.Len(t, lastPage.Items, 1)
			assert.False(t, lastPage.More)
			emptyPage, _, err := model.ReadAgencyOpsStorage(db, cutoff, lastPage.Next)
			require.NoError(t, err)
			assert.Empty(t, emptyPage.Items)
			assert.Equal(t, lastPage.Next, emptyPage.Next)
			_, _, err = model.ReadAgencyOpsStorage(db, time.Now().UnixMilli(), 0)
			require.Error(t, err)
			var unchanged []model.AgencyOpsEvent
			require.NoError(t, db.Where("id >= ? AND id <= ?", previewFixtures[0].ID, previewFixtures[100].ID).Order("id").Find(&unchanged).Error)
			assert.Equal(t, previewFixtures, unchanged)
			archiveFiles, err := os.ReadDir(archiveRoot)
			require.NoError(t, err)
			assert.Empty(t, archiveFiles)
			t.Setenv("OPS_DISTRIBUTOR_OUTBOX_TENANT", "t1")
			t.Setenv("OPS_GATEWAY_ID", "g1")
			var selected []model.AgencyOpsReview
			var bodies [][]byte
			for _, item := range previewFixtures[11:21] {
				selected = append(selected, model.AgencyOpsReview{ID: item.ID, EventID: item.EventID, Hash: item.PayloadHash})
				bodies = append(bodies, []byte(item.Payload))
			}
			measured := t.TempDir()
			require.NoError(t, os.Chmod(measured, 0700))
			refs, err := syncarchive.StoreBatch(measured, bodies)
			require.NoError(t, err)
			packID, _, _ := strings.Cut(strings.TrimPrefix(string(refs[0]), `{"_syncArchiveV1":"`), ":")
			require.Error(t, model.CompactAgencyOpsPage(db, cutoff, selected, "t1/g2", packID))
			require.Error(t, model.CompactAgencyOpsPage(db, cutoff, selected, "t1/g1", strings.Repeat("0", 64)))
			require.Error(t, model.CompactAgencyOpsPage(db, cutoff, selected[:1], "t1/g1", packID), "a single small body would increase storage")
			archiveFiles, err = os.ReadDir(archiveRoot)
			require.NoError(t, err)
			require.Empty(t, archiveFiles)
			// Fail the last compare-and-set after the other writes. Retrying
			// the same page must reuse its pack without leaving partial rows.
			writes := 0
			require.NoError(t, db.Callback().Update().Before("gorm:update").Register("test:outbox_page_change", func(tx *gorm.DB) {
				writes++
				if writes == len(selected) {
					tx.Statement.AddClause(clause.Where{Exprs: []clause.Expression{clause.Expr{SQL: "1 = 0"}}})
				}
			}))
			pageErr := model.CompactAgencyOpsPage(db, cutoff, selected, "t1/g1", packID)
			require.NoError(t, db.Callback().Update().Remove("test:outbox_page_change"))
			require.ErrorContains(t, pageErr, "concurrent change")
			var intact []model.AgencyOpsEvent
			require.NoError(t, db.Where("id BETWEEN ? AND ?", selected[0].ID, selected[len(selected)-1].ID).Order("id").Find(&intact).Error)
			require.Equal(t, previewFixtures[11:21], intact)
			require.NoError(t, model.CompactAgencyOpsPage(db, cutoff, selected, "t1/g1", packID))
			require.Error(t, model.CompactAgencyOpsPage(db, cutoff, selected, "t1/g1", packID), "a previously applied page requires a fresh preview")
			n, _, err := model.RestoreAgencyOpsEvents(db, selected[0].ID-1, true)
			require.NoError(t, err)
			require.Equal(t, len(selected), n)
			require.NoError(t, db.Where("id >= ? AND id <= ?", previewFixtures[0].ID, previewFixtures[100].ID).Delete(&model.AgencyOpsEvent{}).Error)
			proof := []model.AgencyOpsReview{{ID: retained.ID, Hash: retained.PayloadHash}}
			require.Error(t, model.CompactAgencyOpsEvents(db, time.Now().UnixMilli(), proof))
			require.Error(t, model.CompactAgencyOpsEvents(db, cutoff, []model.AgencyOpsReview{{ID: retained.ID, Hash: strings.Repeat("0", 64)}}))
			items, next, err := model.ReadAgencyOpsRetention(db, cutoff, retained.ID-1)
			require.NoError(t, err)
			require.Len(t, items, 1)
			assert.GreaterOrEqual(t, next, retained.ID)
			for range 2 {
				require.NoError(t, model.CompactAgencyOpsEvents(db, cutoff, proof))
			}
			var compacted model.AgencyOpsEvent
			require.NoError(t, db.First(&compacted, retained.ID).Error)
			assert.True(t, syncarchive.IsReference([]byte(compacted.Payload)))
			assert.Equal(t, retained.PayloadHash, compacted.PayloadHash)
			restored, err := syncarchive.Resolve(os.Getenv("OPS_DISTRIBUTOR_ARCHIVE_DIR"), []byte(compacted.Payload))
			require.NoError(t, err)
			assert.Equal(t, original, restored)
			require.NoError(t, db.Model(&retained).Update("reviewed_at_ms", 0).Error)
			page, err = model.ReadAgencyOpsReview(db, reviewAt)
			require.NoError(t, err)
			found := false
			for _, r := range page {
				if r.ID == retained.ID {
					assert.Equal(t, string(original), string(r.Payload))
					found = true
				}
			}
			assert.True(t, found)
			restoredCount, _, err := model.RestoreAgencyOpsEvents(db, retained.ID-1, false)
			require.NoError(t, err)
			assert.Equal(t, 1, restoredCount)
			restoredCount, _, err = model.RestoreAgencyOpsEvents(db, retained.ID-1, true)
			require.NoError(t, err)
			assert.Equal(t, 1, restoredCount)
			require.NoError(t, db.Model(&retained).Update("reviewed_at_ms", reviewAt).Error)
			require.NoError(t, model.CompactAgencyOpsEvents(db, cutoff, proof))
			require.NoError(t, db.First(&compacted, retained.ID).Error)
			require.NoError(t, db.Model(&retained).Update("reviewed_at_ms", 0).Error)
			pack := strings.Split(strings.TrimSuffix(strings.TrimPrefix(string(compacted.Payload), `{"_syncArchiveV1":"`), `"}`), ":")[0]
			require.NoError(t, os.WriteFile(filepath.Join(os.Getenv("OPS_DISTRIBUTOR_ARCHIVE_DIR"), pack+".tar.gz"), []byte("corrupt"), 0600))
			_, err = model.ReadAgencyOpsReview(db, reviewAt)
			require.Error(t, err)
			// Retention leaves all business facts and financial rows intact.
			require.NoError(t, db.Model(&model.AgencyUsageFact{}).Where("event_id = ?", "old-fact").Count(&count).Error)
			assert.EqualValues(t, 1, count)
			// Bulk subtree changes emit one identity-only notification for each
			// affected distributor, including descendants without individual audits.
			directory := []model.Agency{
				{Code: "event-parent", DisplayName: "Northwind", InviteCode: "NWROOT2345", Status: "active", Version: 1},
				{Code: "event-child", DisplayName: "Northwind East", InviteCode: "NWEAST2345", Status: "active", Version: 1},
			}
			require.NoError(t, db.Create(&directory).Error)
			require.NoError(t, db.Model(&model.Agency{}).Where("code IN ?", []string{"event-parent", "event-child"}).
				Updates(map[string]any{"status": "disabled", "version": gorm.Expr("version + 1")}).Error)
			var notifications []model.AgencyOpsEvent
			require.NoError(t, db.Where("payload LIKE ?", `%"kind":"source_directory"%`).Order("id").Find(&notifications).Error)
			require.Len(t, notifications, 4)
			for _, event := range notifications {
				assert.Contains(t, event.Payload, `"kind":"source_directory"`)
			}
			// Removing a customer override is not an update of its old value.
			// Retrying/deferred delivery must carry a higher-revision tombstone.
			override := model.AgencyCustomerSalesOverride{AgencyID: directory[0].ID, UserID: 301,
				ModelKey: "customer-model", OriginModelName: "gpt-4o", SalesBPS: 9500, Revision: 1}
			require.NoError(t, db.Create(&override).Error)
			require.NoError(t, model.AgencyOpsTransaction(db, func(tx *gorm.DB) error {
				return model.DeleteAgencyCustomerSalesOverridesTx(tx.Where("agency_id = ?", directory[0].ID))
			}))
			var tombstone model.AgencyOpsEvent
			require.NoError(t, db.Where("payload LIKE ? AND payload LIKE ?",
				`%"kind":"salesOverrides"%`, `%"is_deleted":true%`).First(&tombstone).Error)
			var deleted map[string]any
			require.NoError(t, common.Unmarshal([]byte(tombstone.Payload), &deleted))
			assert.Equal(t, float64(override.ID), deleted["objectId"])
			assert.Equal(t, float64(2), deleted["revision"])
			record, ok := deleted["record"].(map[string]any)
			require.True(t, ok)
			assert.Equal(t, true, record["is_deleted"])
			require.NoError(t, db.Model(&model.AgencyCustomerSalesOverride{}).Count(&count).Error)
			assert.Zero(t, count)
			// Empty-model authentication updates must notify the linked operator;
			// routine login bookkeeping must not create credential traffic.
			operator := model.AgencyOperatorAccount{AgencyID: directory[0].ID, Username: "event-owner",
				NormalizedUsername: "event-owner", PasswordHash: "not-a-usable-hash", Status: "active", AuthVersion: 1}
			require.NoError(t, db.Create(&operator).Error)
			require.NoError(t, db.Model(&model.AgencyOperatorAccount{}).Where("id = ?", operator.ID).
				Updates(map[string]any{"auth_version": 2, "status": "disabled"}).Error)
			require.NoError(t, db.Model(&model.AgencyOperatorAccount{}).Where("id = ?", operator.ID).
				Updates(map[string]any{"failed_count": 1, "last_login_at": time.Now().Unix()}).Error)
			var credentialChanges []model.AgencyOpsEvent
			require.NoError(t, db.Where("payload LIKE ?", `%"kind":"source_credential"%`).Find(&credentialChanges).Error)
			require.Len(t, credentialChanges, 1)
			assert.NotContains(t, credentialChanges[0].Payload, operator.PasswordHash)
			// Daily totals may coalesce, but individual usage/refunds remain facts.
			require.NoError(t, db.Where("id > ?", 0).Delete(&model.AgencyOpsEvent{}).Error)
			t.Setenv("OPS_DISTRIBUTOR_STATS_COALESCE", "false")
			stat := model.AgencyDailyStat{StatDate: "2026-12-08", AgencyID: agency, ModelKey: "model", CurrencyCode: "CNY", BillingSource: "wallet", Calls: 1, ChargedQuota: 100, Revision: 1}
			require.NoError(t, db.Create(&stat).Error)
			require.NoError(t, db.Model(&model.AgencyOpsEvent{}).Count(&count).Error)
			assert.EqualValues(t, 1, count, "default preserves immediate snapshots")
			require.NoError(t, db.Where("id > ?", 0).Delete(&model.AgencyOpsEvent{}).Error)
			t.Setenv("OPS_DISTRIBUTOR_STATS_COALESCE", "true")
			require.NoError(t, db.Model(&stat).Updates(map[string]any{"calls": 2, "charged_quota": 200, "commission_micros": 20, "revision": 2}).Error)
			var marker model.AgencyOpsStatCheckpoint
			require.NoError(t, db.First(&marker, "stat_id = ?", stat.ID).Error)
			deadline := marker.DueAtMS
			require.NoError(t, db.Model(&stat).Updates(map[string]any{"calls": 3, "charged_quota": 250, "commission_micros": 25, "reversal_micros": 5, "revision": 3}).Error)
			require.NoError(t, db.First(&marker, "stat_id = ?", stat.ID).Error)
			assert.Equal(t, deadline, marker.DueAtMS, "sustained activity never moves the first deadline")
			require.NoError(t, db.Model(&model.AgencyOpsEvent{}).Count(&count).Error)
			assert.Zero(t, count)
			rollback := errors.New("rollback fixture")
			err = db.Transaction(func(tx *gorm.DB) error {
				if err := tx.Model(&stat).Updates(map[string]any{"calls": 99, "revision": 99}).Error; err != nil {
					return err
				}
				return rollback
			})
			require.ErrorIs(t, err, rollback)
			emitted, err := model.FlushAgencyOpsStats(db, deadline-1, false)
			require.NoError(t, err)
			assert.Zero(t, emitted)
			err = db.Transaction(func(tx *gorm.DB) error {
				_, err := model.FlushAgencyOpsStats(tx, deadline, false)
				if err != nil {
					return err
				}
				return rollback
			})
			require.ErrorIs(t, err, rollback)
			require.NoError(t, db.First(&marker, "stat_id = ?", stat.ID).Error)
			t.Setenv("OPS_DISTRIBUTOR_EVENTS_ENABLED", "false")
			_, err = model.FlushAgencyOpsStats(db, deadline, false)
			require.Error(t, err, "a disabled capture cannot delete pending checkpoints")
			t.Setenv("OPS_DISTRIBUTOR_EVENTS_ENABLED", "true")
			// New sender object models restart; the marker alone recovers the work.
			snapshots := map[string]string{}
			requests := 0
			server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var batch struct {
					Events []map[string]any `json:"events"`
				}
				require.NoError(t, common.DecodeJson(r.Body, &batch))
				var ids []string
				for _, event := range batch.Events {
					id := event["eventId"].(string)
					encoded, err := common.Marshal(event)
					require.NoError(t, err)
					if old, exists := snapshots[id]; exists {
						assert.Equal(t, old, string(encoded), "lost ACK retries must not rewrite an event")
					}
					snapshots[id] = string(encoded)
					ids = append(ids, id)
				}
				requests++
				if requests == 1 {
					require.Len(t, batch.Events, 1)
					record := batch.Events[0]["record"].(map[string]any)
					assert.Equal(t, float64(3), record["calls"])
					assert.Equal(t, float64(250), record["charged_quota"])
					assert.Equal(t, float64(25), record["commission_micros"])
					assert.Equal(t, float64(5), record["reversal_micros"])
					require.NoError(t, db.Model(&stat).Updates(map[string]any{"calls": 4, "charged_quota": 300, "revision": 4}).Error)
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				encoded, err := common.Marshal(map[string]any{"data": map[string]any{"accepted": ids, "durable": true}})
				require.NoError(t, err)
				_, _ = w.Write(encoded)
			})
			restarted := *sender
			now = time.UnixMilli(deadline)
			require.NoError(t, db.Model(&model.AgencyOpsSenderLease{}).Where("id = ?", 1).Updates(map[string]any{"owner": "another-instance", "until_ms": deadline + 10000}).Error)
			_, err = restarted.Step(t.Context())
			require.NoError(t, err)
			assert.Empty(t, snapshots, "only the current lease owner may flush or send")
			require.NoError(t, db.First(&marker, "stat_id = ?", stat.ID).Error)
			require.NoError(t, db.Model(&model.AgencyOpsSenderLease{}).Where("id = ?", 1).Update("until_ms", 0).Error)
			_, err = restarted.Step(t.Context())
			require.NoError(t, err)
			now = now.Add(3 * time.Second)
			require.NoError(t, db.Model(&model.AgencyOpsStatCheckpoint{}).Where("stat_id = ?", stat.ID).Update("due_at_ms", now.UnixMilli()).Error)
			_, err = restarted.Step(t.Context())
			require.NoError(t, err)
			assert.Len(t, snapshots, 2, "coalescing keeps the latest state after a concurrent change")
			require.NoError(t, db.First(&stat, stat.ID).Error)
			assert.EqualValues(t, 4, stat.Calls)
			assert.EqualValues(t, 300, stat.ChargedQuota)
			assert.EqualValues(t, 5, stat.ReversalMicros)
			// Closing the feature still drains retained work with the new sender.
			require.NoError(t, db.Model(&stat).Updates(map[string]any{"calls": 5, "revision": 5}).Error)
			t.Setenv("OPS_DISTRIBUTOR_STATS_COALESCE", "false")
			emitted, err = model.FlushAgencyOpsStats(db, time.Now().UnixMilli(), true)
			require.NoError(t, err)
			assert.Equal(t, 1, emitted)
			emitted, err = model.FlushAgencyOpsStats(db, time.Now().UnixMilli(), true)
			require.NoError(t, err)
			assert.Zero(t, emitted)
			// Independent flushers must publish the same dirty aggregate once.
			t.Setenv("OPS_DISTRIBUTOR_STATS_COALESCE", "true")
			require.NoError(t, db.Model(&stat).Updates(map[string]any{"calls": 6, "revision": 6}).Error)
			start := make(chan struct{})
			results := make(chan int, 2)
			errors := make(chan error, 2)
			var workers sync.WaitGroup
			if dialect != "sqlite" {
				pool.SetMaxOpenConns(2)
			}
			for range 2 {
				workers.Go(func() {
					<-start
					n, err := model.FlushAgencyOpsStats(db.Session(&gorm.Session{NewDB: true}), now.UnixMilli(), true)
					results <- n
					errors <- err
				})
			}
			close(start)
			workers.Wait()
			pool.SetMaxOpenConns(1)
			require.NoError(t, <-errors)
			require.NoError(t, <-errors)
			assert.Equal(t, 1, (<-results)+(<-results))
			// A broken derived-stat marker cannot hold unrelated facts hostage.
			require.NoError(t, db.Create(&model.AgencyOpsStatCheckpoint{StatID: stat.ID + 999, DueAtMS: 1}).Error)
			beforeRequests := requests
			require.NoError(t, db.Model(&fact).Update("charged_quota", 80).Error)
			_, err = restarted.Step(t.Context())
			require.NoError(t, err)
			assert.Greater(t, requests, beforeRequests)
			require.NoError(t, db.Model(&model.AgencyOpsStatCheckpoint{}).Where("stat_id = ?", stat.ID+999).Count(&count).Error)
			assert.EqualValues(t, 1, count, "failed snapshot is retained for repair")
			require.NoError(t, db.Delete(&model.AgencyOpsStatCheckpoint{}, "stat_id = ?", stat.ID+999).Error)
			require.NoError(t, model.ValidateAgencyOpsStatIndex(db))
			require.NoError(t, db.Migrator().DropIndex(&model.AgencyOpsStatCheckpoint{}, "idx_agency_ops_stat_due"))
			require.NoError(t, db.Exec("CREATE INDEX idx_agency_ops_stat_due ON agency_hub_ops_stat_checkpoints(stat_id)").Error)
			require.Error(t, model.MigrateAgency(db), "conflicting indexes block preparation")
			require.NoError(t, db.Migrator().DropIndex(&model.AgencyOpsStatCheckpoint{}, "idx_agency_ops_stat_due"))
			if dialect != "mysql" {
				require.NoError(t, db.Exec("CREATE INDEX idx_agency_ops_stat_due ON agency_hub_ops_stat_checkpoints(due_at_ms,stat_id) WHERE due_at_ms > 0").Error)
				require.Error(t, model.MigrateAgency(db), "a partial index cannot cover every dirty marker")
				require.NoError(t, db.Migrator().DropIndex(&model.AgencyOpsStatCheckpoint{}, "idx_agency_ops_stat_due"))
			}
			require.NoError(t, model.MigrateAgency(db))
			require.NoError(t, model.MigrateAgency(db))
			// Wallet and lot creations remain immediate. Only subsequent mutable
			// report snapshots coalesce; the local financial rows are never delayed.
			require.NoError(t, db.Where("id > ?", 0).Delete(&model.AgencyOpsEvent{}).Error)
			t.Setenv("OPS_DISTRIBUTOR_STATE_COALESCE", "false")
			wallet := model.AgencyFundingAccount{UserID: 931, PaidAvailable: 1000, Version: 1}
			lot := model.AgencyFundingLot{UserID: wallet.UserID, SourceKind: "paid", SourceID: "state-source", PaidInitial: 1000, PaidAvailable: 1000, Version: 1}
			require.NoError(t, db.Create(&wallet).Error)
			require.NoError(t, db.Create(&lot).Error)
			require.NoError(t, db.Model(&wallet).Update("version", 2).Error)
			require.NoError(t, db.Model(&lot).Update("version", 2).Error)
			require.NoError(t, db.Model(&model.AgencyOpsEvent{}).Count(&count).Error)
			assert.EqualValues(t, 4, count, "default behavior is unchanged")
			require.NoError(t, db.Where("id > ?", 0).Delete(&model.AgencyOpsEvent{}).Error)
			t.Setenv("OPS_DISTRIBUTOR_STATE_COALESCE", "true")
			newWallet := model.AgencyFundingAccount{UserID: 932, PaidAvailable: 500, Version: 1}
			newLot := model.AgencyFundingLot{UserID: newWallet.UserID, SourceKind: "paid", SourceID: "new-state-source", PaidInitial: 500, PaidAvailable: 500, Version: 1}
			require.NoError(t, db.Create(&newWallet).Error)
			require.NoError(t, db.Create(&newLot).Error)
			require.NoError(t, db.Model(&model.AgencyOpsEvent{}).Count(&count).Error)
			assert.EqualValues(t, 2, count, "new funding sources remain immediately available to OPS")
			require.NoError(t, db.Model(&model.AgencyOpsStateCheckpoint{}).Count(&count).Error)
			assert.Zero(t, count)
			require.NoError(t, db.Where("id > ?", 0).Delete(&model.AgencyOpsEvent{}).Error)
			for _, available := range []int64{900, 800} {
				require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
					if err := tx.Model(&wallet).Updates(map[string]any{"paid_available": available, "version": gorm.Expr("version + 1")}).Error; err != nil {
						return err
					}
					if err := tx.Model(&lot).Updates(map[string]any{"paid_available": available, "paid_consumed": 1000 - available, "version": gorm.Expr("version + 1")}).Error; err != nil {
						return err
					}
					return tx.Create(&model.AgencyFundingLedger{OperationID: fmt.Sprintf("state-consume-%d", available), UserID: wallet.UserID, SourceKind: "consume", PaidDelta: -100, PaidAfter: available, CurrencyCode: "CNY"}).Error
				}))
			}
			var stateMarkers []model.AgencyOpsStateCheckpoint
			require.NoError(t, db.Order("kind,object_id").Find(&stateMarkers).Error)
			require.Len(t, stateMarkers, 2)
			stateDeadline := max(stateMarkers[0].DueAtMS, stateMarkers[1].DueAtMS)
			err = db.Transaction(func(tx *gorm.DB) error {
				if err := tx.Model(&wallet).Update("paid_available", 1).Error; err != nil {
					return err
				}
				return rollback
			})
			require.ErrorIs(t, err, rollback)
			emitted, err = model.FlushAgencyOpsStates(db, min(stateMarkers[0].DueAtMS, stateMarkers[1].DueAtMS)-1, false)
			require.NoError(t, err)
			assert.Zero(t, emitted)
			err = db.Transaction(func(tx *gorm.DB) error {
				if _, err := model.FlushAgencyOpsStates(tx, stateDeadline, false); err != nil {
					return err
				}
				return rollback
			})
			require.ErrorIs(t, err, rollback)
			var retainedMarkers []model.AgencyOpsStateCheckpoint
			require.NoError(t, db.Order("kind,object_id").Find(&retainedMarkers).Error)
			assert.Equal(t, stateMarkers, retainedMarkers, "rollback preserves the first deadline")
			t.Setenv("OPS_DISTRIBUTOR_EVENTS_ENABLED", "false")
			_, err = model.FlushAgencyOpsStates(db, stateDeadline, false)
			require.Error(t, err)
			t.Setenv("OPS_DISTRIBUTOR_EVENTS_ENABLED", "true")
			var financialEvents []model.AgencyOpsEvent
			require.NoError(t, db.Find(&financialEvents).Error)
			require.Len(t, financialEvents, 2, "every consume ledger is still immediate")
			for _, event := range financialEvents {
				assert.Contains(t, string(event.Payload), `"kind":"funding"`)
			}
			// Independent flushers share the business-row lock and emit each dirty
			// object once. This is also restart recovery from durable markers alone.
			if dialect != "sqlite" {
				pool.SetMaxOpenConns(2)
			}
			for range 2 {
				workers.Go(func() {
					n, err := model.FlushAgencyOpsStates(db.Session(&gorm.Session{NewDB: true}), stateDeadline, false)
					results <- n
					errors <- err
				})
			}
			workers.Wait()
			pool.SetMaxOpenConns(1)
			require.NoError(t, <-errors)
			require.NoError(t, <-errors)
			assert.Equal(t, 2, (<-results)+(<-results))
			var initialStates []model.AgencyOpsEvent
			require.NoError(t, db.Where("payload LIKE ? OR payload LIKE ?", `%"kind":"wallets"%`, `%"kind":"fundingLots"%`).Find(&initialStates).Error)
			require.Len(t, initialStates, 2)
			for _, event := range initialStates {
				var body map[string]any
				require.NoError(t, common.Unmarshal([]byte(event.Payload), &body))
				assert.EqualValues(t, 800, body["record"].(map[string]any)["paid_available"])
			}
			stateRequests := 0
			stateDelivered := map[string]string{}
			server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var batch struct {
					Events []map[string]any `json:"events"`
				}
				require.NoError(t, common.DecodeJson(r.Body, &batch))
				var ids []string
				for _, event := range batch.Events {
					id := event["eventId"].(string)
					raw, err := common.Marshal(event)
					require.NoError(t, err)
					if old, exists := stateDelivered[id]; exists {
						assert.Equal(t, old, string(raw), "a later state must not rewrite a lost-ACK event")
					}
					stateDelivered[id] = string(raw)
					ids = append(ids, id)
				}
				stateRequests++
				if stateRequests == 1 {
					require.NoError(t, db.Model(&wallet).Update("paid_available", 700).Error)
					require.NoError(t, db.Model(&lot).Updates(map[string]any{"paid_available": 700, "paid_consumed": 300}).Error)
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				raw, err := common.Marshal(map[string]any{"data": map[string]any{"accepted": ids, "durable": true}})
				require.NoError(t, err)
				_, _ = w.Write(raw)
			})
			stateSender, err := New(db, server.URL, "gateway-cn", "test-key")
			require.NoError(t, err)
			stateSender.Now = func() time.Time { return now }
			now = time.UnixMilli(stateDeadline)
			require.NoError(t, db.Model(&model.AgencyOpsSenderLease{}).Where("id = ?", 1).Update("until_ms", 0).Error)
			_, err = stateSender.Step(t.Context())
			require.NoError(t, err)
			assert.Equal(t, 1, stateRequests)
			// Capture uses wall time; pin the next marker deadline after this
			// sender's injected clock so test speed cannot make it due early.
			require.NoError(t, db.Model(&model.AgencyOpsStateCheckpoint{}).Where("object_id IN ?", []int64{wallet.UserID, lot.ID}).Update("due_at_ms", now.Add(30*time.Second).UnixMilli()).Error)
			now = now.Add(time.Second * 3)
			_, err = stateSender.Step(t.Context())
			require.NoError(t, err)
			assert.Equal(t, 2, stateRequests)
			assert.Len(t, stateDelivered, 4)
			// Turning coalescing off does not abandon pending snapshots. Drain
			// completely before rolling back to a sender predating this feature.
			t.Setenv("OPS_DISTRIBUTOR_STATE_COALESCE", "false")
			emitted, err = model.FlushAgencyOpsStates(db, now.UnixMilli(), true)
			require.NoError(t, err)
			assert.Equal(t, 2, emitted)
			emitted, err = model.FlushAgencyOpsStates(db, now.UnixMilli(), true)
			require.NoError(t, err)
			assert.Zero(t, emitted)
			require.NoError(t, db.First(&wallet, wallet.UserID).Error)
			require.NoError(t, db.First(&lot, lot.ID).Error)
			assert.EqualValues(t, 700, wallet.PaidAvailable)
			assert.EqualValues(t, 700, lot.PaidAvailable)
			assert.EqualValues(t, 300, lot.PaidConsumed)
			// An earlier deferred update cannot overwrite an immediate snapshot
			// emitted by an old writer while a mixed-version release drains.
			t.Setenv("OPS_DISTRIBUTOR_STATE_COALESCE", "true")
			require.NoError(t, db.Model(&wallet).Update("paid_available", 650).Error)
			t.Setenv("OPS_DISTRIBUTOR_STATE_COALESCE", "false")
			require.NoError(t, db.Model(&wallet).Update("paid_available", 600).Error)
			var immediateSnapshot model.AgencyOpsEvent
			require.NoError(t, db.Where("payload LIKE ?", `%"kind":"wallets"%`).Order("id DESC").Take(&immediateSnapshot).Error)
			var immediate map[string]any
			require.NoError(t, common.Unmarshal([]byte(immediateSnapshot.Payload), &immediate))
			emitted, err = model.FlushAgencyOpsStates(db, now.UnixMilli(), true)
			require.NoError(t, err)
			assert.Equal(t, 1, emitted)
			var drainedSnapshot model.AgencyOpsEvent
			require.NoError(t, db.Where("payload LIKE ?", `%"kind":"wallets"%`).Order("id DESC").Take(&drainedSnapshot).Error)
			var drained map[string]any
			require.NoError(t, common.Unmarshal([]byte(drainedSnapshot.Payload), &drained))
			assert.Greater(t, drained["revision"], immediate["revision"])
			assert.Equal(t, immediate["record"], drained["record"])
			assert.EqualValues(t, 600, drained["record"].(map[string]any)["paid_available"])
			// A failed report marker is retained, but never blocks a new refund fact.
			require.NoError(t, db.Create(&model.AgencyOpsStateCheckpoint{Kind: "wallets", ObjectID: 999999, DueAtMS: 1}).Error)
			t.Setenv("OPS_DISTRIBUTOR_STATE_COALESCE", "true")
			require.NoError(t, db.Model(&wallet).Update("version", 5).Error)
			emitted, err = model.FlushAgencyOpsStates(db, now.UnixMilli(), true)
			require.Error(t, err)
			assert.Equal(t, 1, emitted, "a poison marker cannot block later healthy snapshots")
			var failedMarker model.AgencyOpsStateCheckpoint
			require.NoError(t, db.First(&failedMarker, "kind = ? AND object_id = ?", "wallets", 999999).Error)
			assert.EqualValues(t, 1, failedMarker.Attempts)
			assert.Equal(t, "snapshot_flush_failed", failedMarker.ErrorCode)
			assert.Greater(t, failedMarker.DueAtMS, now.UnixMilli())
			require.NoError(t, db.Create(&model.AgencyFundingLedger{OperationID: "state-refund", UserID: wallet.UserID, SourceKind: "refund", PaidDelta: 50, PaidAfter: 750, CurrencyCode: "CNY"}).Error)
			beforeRequests = stateRequests
			_, err = stateSender.Step(t.Context())
			require.NoError(t, err)
			assert.Greater(t, stateRequests, beforeRequests)
			require.NoError(t, db.Model(&model.AgencyOpsStateCheckpoint{}).Where("kind = ? AND object_id = ?", "wallets", 999999).Count(&count).Error)
			assert.EqualValues(t, 1, count)
			require.NoError(t, db.Delete(&model.AgencyOpsStateCheckpoint{}, "kind = ? AND object_id = ?", "wallets", 999999).Error)
			require.NoError(t, model.ValidateAgencyOpsStateIndex(db))
			require.NoError(t, db.Migrator().DropIndex(&model.AgencyOpsStateCheckpoint{}, "idx_agency_ops_state_due"))
			require.NoError(t, db.Exec("CREATE INDEX idx_agency_ops_state_due ON agency_hub_ops_state_checkpoints(object_id)").Error)
			require.Error(t, model.MigrateAgency(db))
			t.Setenv("OPS_DISTRIBUTOR_STATE_COALESCE", "false")
			_, err = New(db, server.URL, "gateway-cn", "test-key")
			// The disabled flag permits safe drain, but enabling requires readiness.
			require.NoError(t, err)
			t.Setenv("OPS_DISTRIBUTOR_STATE_COALESCE", "true")
			_, err = New(db, server.URL, "gateway-cn", "test-key")
			require.Error(t, err)
			require.NoError(t, db.Migrator().DropIndex(&model.AgencyOpsStateCheckpoint{}, "idx_agency_ops_state_due"))
			require.NoError(t, model.MigrateAgency(db))
			require.NoError(t, model.MigrateAgency(db))
			var version string
			if dialect == "sqlite" {
				require.NoError(t, db.Raw("SELECT sqlite_version()").Scan(&version).Error)
			} else {
				require.NoError(t, db.Raw("SELECT version()").Scan(&version).Error)
			}
			t.Log(fmt.Sprintf("verified %s %s", dialect, version))
		})
	}
}

func TestPriceBatchNegotiationAndPlainRetry(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "prices.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	defer pool.Close()
	require.NoError(t, db.AutoMigrate(&model.AgencyOpsEvent{}, &model.AgencyOpsSenderLease{}))
	t.Setenv("OPS_DISTRIBUTOR_PRICE_GZIP_GATEWAY", "test-cn")
	requests := make(chan [2]string, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		encoding := r.Header.Get("Content-Encoding")
		var input io.Reader = r.Body
		if encoding == "gzip" {
			z, err := gzip.NewReader(input)
			if !assert.NoError(t, err) {
				return
			}
			defer z.Close()
			input = z
		}
		data, err := io.ReadAll(input)
		assert.NoError(t, err)
		requests <- [2]string{encoding, string(data)}
		if encoding != "" {
			assert.Less(t, r.ContentLength, int64(len(data)))
			w.WriteHeader(400) // an older slot during a rollout
			return
		}
		w.Header().Set("X-Distributor-Accept-Encoding", "gzip")
		_, _ = io.WriteString(w, `{"data":{"durable":true,"accepted":["a","b","c","d"]}}`)
	}))
	defer server.Close()
	s, err := New(db, server.URL, "test-cn", "fixture")
	require.NoError(t, err)
	now := time.Now()
	s.Now = func() time.Time { return now }
	queue := func(id, kind string) {
		payload := fmt.Sprintf(`{"kind":%q,"eventId":%q,"objectId":1,"revision":1,"record":{"id":1,"policy_json":%q}}`, kind, id, strings.Repeat("price", 300))
		require.NoError(t, db.Create(&model.AgencyOpsEvent{EventID: id, Payload: model.AgencyOpsPayload(payload), Status: "queued"}).Error)
	}
	step := func(encoding string) string {
		_, err := s.Step(t.Context())
		require.NoError(t, err)
		require.Len(t, requests, 1)
		r := <-requests
		require.Equal(t, encoding, r[0])
		return r[1]
	}
	queue("a", "prices")
	step("")
	queue("b", "prices")
	batch := step("gzip")
	now = now.Add(5 * time.Second)
	require.Equal(t, batch, step(""))
	queue("c", "prices")
	queue("d", "audit")
	step("")
	var n int64
	require.NoError(t, db.Model(&model.AgencyOpsEvent{}).Where("status = ?", "delivered").Count(&n).Error)
	assert.EqualValues(t, 4, n)
}

func TestHubDrainCompletesDurableAck(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "outbox.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	defer pool.Close()
	require.NoError(t, db.AutoMigrate(&model.AgencyOpsEvent{}, &model.AgencyOpsSenderLease{}))
	row := model.AgencyOpsEvent{EventID: "handing-off", Status: "queued", Payload: `{"eventId":"handing-off"}`}
	require.NoError(t, db.Create(&row).Error)
	ctx, cancel := context.WithTimeout(t.Context(), 7*time.Second)
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cancel() // The Hub was asked to drain after OPS accepted the event.
		_, _ = w.Write([]byte(`{"data":{"durable":true,"accepted":["handing-off"]}}`))
	}))
	defer server.Close()
	s, err := New(db, server.URL, "local-fixture", "local-fixture")
	require.NoError(t, err)
	_, err = s.step(ctx, true)
	require.NoError(t, err)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	var stored model.AgencyOpsEvent
	require.NoError(t, db.First(&stored, row.ID).Error)
	require.Equal(t, "delivered", stored.Status)
	require.Zero(t, stored.LeaseUntil)
	require.Equal(t, 1, stored.Attempts)
}

func TestDomesticDeliveryPool(t *testing.T) {
	const target = "https://ops.nexus-reach.com"
	for _, other := range [][2]string{{"another-gateway", target}, {"gateway-production", target + ".invalid"}} {
		_, pool := newDeliveryClient(other[0], other[1])
		require.Nil(t, pool)
	}
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "sender.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	defer sqlDB.Close()
	require.NoError(t, db.AutoMigrate(&model.AgencyOpsEvent{}, &model.AgencyOpsSenderLease{}))
	s, err := New(db, target+"/", "gateway-production", "local-fixture")
	require.NoError(t, err)
	require.NotNil(t, s.pool)
	start := time.Now()
	var clock atomic.Int64
	s.Now = func() time.Time { return start.Add(time.Duration(clock.Load()) * time.Second) }
	type delivery struct{ addr, id string }
	var mu sync.Mutex
	var received []delivery
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var wire struct {
			Events []struct {
				EventID string `json:"eventId"`
			} `json:"events"`
		}
		raw, err := io.ReadAll(r.Body)
		if !assert.NoError(t, err) || !assert.NoError(t, common.Unmarshal(raw, &wire)) || !assert.Len(t, wire.Events, 1) {
			return
		}
		id := wire.Events[0].EventID
		mu.Lock()
		received = append(received, delivery{r.RemoteAddr, id})
		mu.Unlock()
		if id == "b" {
			// Cross the limit in the middle of a durable receipt, not between requests.
			_, _ = io.WriteString(w, `{"data":`)
			w.(http.Flusher).Flush()
			clock.Store(31)
			_, _ = io.WriteString(w, `{"durable":true,"accepted":["b"]}}`)
			return
		}
		_, _ = fmt.Fprintf(w, `{"data":{"durable":true,"accepted":[%q]}}`, id)
	}))
	defer server.Close()
	s.URL = server.URL
	for i, second := range []int64{0, 29, 31, 32, 62} {
		clock.Store(second)
		id := string(rune('a' + i))
		event := model.AgencyOpsEvent{EventID: id, Status: "queued", Payload: model.AgencyOpsPayload(fmt.Sprintf(`{"eventId":%q}`, id))}
		require.NoError(t, db.Create(&event).Error)
		ctx, cancel := context.WithTimeout(t.Context(), 7*time.Second)
		_, err = s.step(ctx, true)
		cancel()
		require.NoError(t, err)
		var stored model.AgencyOpsEvent
		require.NoError(t, db.First(&stored, event.ID).Error)
		require.Equal(t, "delivered", stored.Status)
		require.Equal(t, 1, stored.Attempts)
		require.Zero(t, stored.LeaseUntil)
	}
	mu.Lock()
	defer mu.Unlock()
	require.Len(t, received, 5)
	for i, d := range received {
		require.Equal(t, string(rune('a'+i)), d.id)
	}
	require.Equal(t, received[0].addr, received[1].addr)
	require.NotEqual(t, received[1].addr, received[2].addr)
	require.Equal(t, received[2].addr, received[3].addr)
	require.NotEqual(t, received[3].addr, received[4].addr)
}
