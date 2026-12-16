// Command agency-queue-indexes manages only PostgreSQL distributor outbox indexes.
// It is not run by migrations, request handlers or the sender.
package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/jackc/pgx/v5"
)

const table = "public.agency_hub_ops_events"
const transition = "idx_agency_ops_queue_transition"

type lane struct {
	Key, Live, Spare, FullKeys, ActiveKeys, Condition, CatalogPredicate string
}

// Keep the build expression separate from pg_get_indexdef: executing the
// deparsed predicate can introduce additional casts on a varchar column.
const ready = "status IN ('queued','retry')"
const readyForm = "((status)::text = ANY ((ARRAY['queued'::character varying, 'retry'::character varying])::text[]))"

var lanes = [...]lane{
	{"due", "idx_agency_ops_event_due", "idx_agency_ops_active_due", "status, next_at_ms", "status, next_at_ms, id", ready, readyForm},
	{"priority", "idx_agency_ops_priority_due", "idx_agency_ops_active_priority", "status, priority, next_at_ms, id", "status, priority, next_at_ms, id", ready, readyForm},
	{"lease", "idx_agency_ops_event_lease", "idx_agency_ops_active_lease", "lease_until", "lease_until, id", "status = 'leased'", "((status)::text = 'leased'::text)"},
}

var fixed = map[string]string{
	"agency_hub_ops_events_pkey": "UNIQUE (id)",
	"uidx_agency_ops_event":      "UNIQUE (event_id)",
	"idx_agency_ops_reviewed":    "(reviewed_at_ms, created_at_ms)",
}

func (l lane) definition(active, catalog bool) string {
	if !active {
		return "(" + l.FullKeys + ")"
	}
	predicate := l.Condition
	if catalog {
		predicate = l.CatalogPredicate
	}
	return "(" + l.ActiveKeys + ") WHERE " + predicate
}

type indexInfo struct {
	ID         uint32 `json:"oid"`
	File       uint32 `json:"file"`
	Bytes      int64  `json:"bytes"`
	ActiveOnly bool   `json:"activeOnly"`
}

// Report only registered objects on this table. A failed concurrent build can
// be maintained by INSERT/UPDATE even though the planner cannot use it.
type invalidIndex struct {
	Name  string `json:"name"`
	ID    uint32 `json:"oid"`
	File  uint32 `json:"file"`
	Valid bool   `json:"valid"`
	Ready bool   `json:"readyForWrites"`
	Live  bool   `json:"live"`
}

type layout struct {
	TableID    uint32               `json:"tableOid"`
	File       uint32               `json:"tableFile"`
	DatabaseID uint32               `json:"databaseOid"`
	ActiveOnly bool                 `json:"activeOnly"`
	Indexes    map[string]indexInfo `json:"indexes"`
	Invalid    []invalidIndex       `json:"invalidIndexes,omitempty"`
}

func digest(v any) string {
	b, err := common.Marshal(v)
	if err != nil {
		panic(err)
	} // only statically defined JSON values
	return fmt.Sprintf("%x", sha256.Sum256(b))
}

type reader interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

// A single snapshot covers both layouts and objects with a reserved name on
// another table. No missing live index is ever silently rebuilt here.
func inspect(ctx context.Context, db reader, database string) (layout, error) {
	var state layout
	names := []string{transition}
	for n := range fixed {
		names = append(names, n)
	}
	for _, l := range lanes {
		names = append(names, l.Live, l.Spare)
	}
	rows, err := db.Query(ctx, `SELECT d.oid,t.oid,pg_relation_filenode(t.oid),c.relname,c.oid,
 pg_relation_filenode(c.oid),pg_relation_size(c.oid),i.indisprimary,
 i.indisvalid,i.indisready,i.indislive,
 i.indrelid=t.oid AND NOT i.indisreplident
 AND NOT i.indisexclusion AND NOT i.indisclustered AND c.relkind='i' AND c.relowner=t.relowner,
 pg_get_indexdef(i.indexrelid)
 FROM pg_database d JOIN pg_class t ON t.oid='public.agency_hub_ops_events'::regclass
 JOIN pg_class c ON c.relnamespace=t.relnamespace LEFT JOIN pg_index i ON i.indexrelid=c.oid
 WHERE d.datname=current_database() AND d.datname=$1 AND t.relkind='r' AND t.relpersistence='p'
 AND (c.relname=ANY($2::text[]) OR i.indrelid=t.oid)`, database, names)
	if err != nil {
		return state, err
	}
	defer rows.Close()
	state.Indexes = make(map[string]indexInfo)
	for rows.Next() {
		var name, def string
		var primary, owned, valid, readyForWrites, live bool
		var item indexInfo
		if err = rows.Scan(&state.DatabaseID, &state.TableID, &state.File, &name, &item.ID, &item.File, &item.Bytes, &primary, &valid, &readyForWrites, &live, &owned, &def); err != nil {
			return state, err
		}
		if !owned || primary != (name == "agency_hub_ops_events_pkey") {
			return state, errors.New("invalid or unready index")
		}
		want, known := fixed[name]
		for _, l := range lanes {
			if name != l.Live && name != l.Spare {
				continue
			}
			item.ActiveOnly = strings.Contains(def, " WHERE ")
			want = l.definition(item.ActiveOnly, true)
			known = true
		}
		prefix := "CREATE INDEX "
		if strings.HasPrefix(want, "UNIQUE ") {
			prefix = "CREATE UNIQUE INDEX "
			want = strings.TrimPrefix(want, "UNIQUE ")
		}
		if !known || def != prefix+name+" ON "+table+" USING btree "+want {
			return state, errors.New("index definition conflict")
		}
		if !valid || !readyForWrites || !live {
			state.Invalid = append(state.Invalid, invalidIndex{Name: name, ID: item.ID, File: item.File, Valid: valid, Ready: readyForWrites, Live: live})
			continue
		}
		state.Indexes[name] = item
	}
	if err = rows.Err(); err != nil {
		return state, err
	}
	if len(state.Invalid) != 0 {
		return state, errors.New("invalid or unready index")
	}
	for n := range fixed {
		if _, ok := state.Indexes[n]; !ok {
			return state, errors.New("missing protected index")
		}
	}
	state.ActiveOnly = state.Indexes[lanes[0].Live].ActiveOnly
	for _, l := range lanes {
		live, ok := state.Indexes[l.Live]
		if !ok || live.ActiveOnly != state.ActiveOnly {
			return state, errors.New("incomplete live set")
		}
		if spare, exists := state.Indexes[l.Spare]; exists && spare.ActiveOnly == state.ActiveOnly {
			return state, errors.New("inconsistent spare set")
		}
	}
	return state, nil
}

// Physical identity, not size: incoming deliveries legitimately grow the indexes.
func (s layout) identity() string {
	ids := make(map[string][2]uint32)
	for name, item := range s.Indexes {
		ids[name] = [2]uint32{item.ID, item.File}
	}
	return digest([]any{s.DatabaseID, s.TableID, s.File, s.ActiveOnly, ids})
}

type operation struct {
	Action string `json:"action"`
	Lane   string `json:"lane"`
}

func (op operation) plan(state layout) ([]string, error) {
	if op.Action == "check" && op.Lane == "" {
		return nil, nil
	}
	if (op.Action == "promote" || op.Action == "rollback") && op.Lane == "" {
		if len(state.Indexes) != len(fixed)+2*len(lanes) || state.ActiveOnly != (op.Action == "rollback") {
			return nil, errors.New("wrong cutover state")
		}
		var names []string
		for _, l := range lanes {
			names = append(names, l.Live, l.Spare)
		}
		return names, nil
	}
	for _, l := range lanes {
		if op.Lane != l.Key {
			continue
		}
		_, exists := state.Indexes[l.Spare]
		switch op.Action {
		case "prepare", "prepare-rollback":
			if state.ActiveOnly != (op.Action == "prepare-rollback") {
				return nil, errors.New("wrong preparation direction")
			}
			if !exists {
				return []string{l.Spare}, nil
			}
			return nil, nil
		case "retire":
			if !state.ActiveOnly {
				return nil, errors.New("refuse to remove an active candidate")
			}
			if exists {
				return []string{l.Spare}, nil
			}
			return nil, nil
		}
	}
	return nil, errors.New("invalid action or lane")
}

func (op operation) swap(ctx context.Context, conn *pgx.Conn, database string, before layout) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	tx, err := conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.Background())
	if _, err = tx.Exec(ctx, "SET LOCAL statement_timeout='600ms'"); err != nil {
		return err
	}
	for _, l := range lanes {
		for _, rename := range [][2]string{{l.Live, transition}, {l.Spare, l.Live}, {transition, l.Spare}} {
			if _, err = tx.Exec(ctx, "ALTER INDEX public."+rename[0]+" RENAME TO "+rename[1]); err != nil {
				return err
			}
		}
	}
	changed, err := inspect(ctx, tx, database)
	if err != nil {
		return err
	}
	if !matches(before, changed, op) {
		return errors.New("unexpected index after swap")
	}
	return tx.Commit(ctx)
}

func matches(before, after layout, op operation) bool {
	if before.TableID != after.TableID || before.File != after.File || before.DatabaseID != after.DatabaseID {
		return false
	}
	same := func(a, b string) bool {
		x, y := before.Indexes[a], after.Indexes[b]
		return x.ID == y.ID && x.File == y.File && x.ActiveOnly == y.ActiveOnly
	}
	for key := range fixed {
		if !same(key, key) {
			return false
		}
	}
	for _, l := range lanes {
		if op.Action == "promote" || op.Action == "rollback" {
			if !same(l.Live, l.Spare) || !same(l.Spare, l.Live) {
				return false
			}
			continue
		}
		if !same(l.Live, l.Live) {
			return false
		}
		if op.Lane != l.Key || op.Action == "check" {
			if !same(l.Spare, l.Spare) {
				return false
			}
			continue
		}
		_, exists := after.Indexes[l.Spare]
		if exists != (op.Action != "retire") {
			return false
		}
		if _, had := before.Indexes[l.Spare]; had && exists && !same(l.Spare, l.Spare) {
			return false
		}
	}
	return true
}

func (op operation) apply(ctx context.Context, conn *pgx.Conn, database string, before layout) error {
	changes, err := op.plan(before)
	if err != nil || len(changes) == 0 {
		return err
	}
	if op.Action == "promote" || op.Action == "rollback" {
		return op.swap(ctx, conn, database, before)
	}
	for _, l := range lanes {
		if op.Lane != l.Key {
			continue
		}
		if op.Action == "retire" {
			_, err = conn.Exec(ctx, "DROP INDEX CONCURRENTLY public."+l.Spare)
		} else {
			_, err = conn.Exec(ctx, "CREATE INDEX CONCURRENTLY "+l.Spare+" ON "+table+" "+l.definition(!before.ActiveOnly, false))
		}
		return err
	}
	return errors.New("invalid lane")
}
