package model

import (
	"errors"
	"fmt"
	"strings"

	"gorm.io/gorm"
)

type domesticClaimTrigger struct{ name, table, event, condition string }

func domesticClaimTriggers() []domesticClaimTrigger {
	claims := (DomesticCommissionClaim{}).TableName()
	plans := (DomesticCommissionPlan{}).TableName()
	deliveries := (AgencyEventDelivery{}).TableName()
	assigned := "EXISTS (SELECT 1 FROM " + claims + " c JOIN " + (AgencyBillingOperation{}).TableName() +
		" o ON o.charge_id=c.charge_id AND o.segment_no=0 JOIN " + (AgencyBillingOutbox{}).TableName() +
		" b ON b.operation_id=o.operation_id WHERE b.event_id=NEW.event_id AND b.user_id=c.user_id AND o.operation IN ('finalize','reverse','correct'))"
	return []domesticClaimTrigger{
		{"agency_dcc_keep_update", claims, "UPDATE", ""},
		{"agency_dcc_keep_delete", claims, "DELETE", ""},
		{"agency_dcp_keep_update", plans, "UPDATE", ""},
		{"agency_dcp_keep_delete", plans, "DELETE", ""},
		{"agency_dcp_assign_source", (AgencyBillingOutbox{}).TableName(), "INSERT", ""},
		{"agency_dcc_block_ledger", (AgencyCommissionLedger{}).TableName(), "INSERT", "EXISTS (SELECT 1 FROM " + claims + " WHERE event_id=NEW.event_id)"},
		{"agency_dcc_route_delivery", deliveries, "INSERT", assigned},
		{"agency_dcc_delivery_fence", deliveries, "UPDATE", "NEW.status IN ('pending','retry','claimed') AND " + assigned},
	}
}

func (s domesticClaimTrigger) definition(dialect string) (header, body string) {
	header = "CREATE TRIGGER " + s.name + " BEFORE " + s.event + " ON " + s.table + " FOR EACH ROW"
	if s.name == "agency_dcp_assign_source" {
		now := "CAST((julianday('now')-2440587.5)*86400000 AS INTEGER)"
		splits := "COALESCE(json_array_length(NEW.payload,'$.commission_splits'),0)=0"
		agency := "json_extract(NEW.payload,'$.agency_id')"
		switch dialect {
		case "postgres":
			now = "CAST(FLOOR(EXTRACT(EPOCH FROM clock_timestamp())*1000) AS BIGINT)"
			splits = "COALESCE(jsonb_array_length(NEW.payload::jsonb->'commission_splits'),0)=0"
			agency = "CAST(NEW.payload::jsonb->>'agency_id' AS BIGINT)"
		case "mysql":
			now = "FLOOR(UNIX_TIMESTAMP(CURRENT_TIMESTAMP(3))*1000)"
			splits = "COALESCE(JSON_LENGTH(JSON_EXTRACT(NEW.payload,'$.commission_splits')),0)=0"
			agency = "CAST(JSON_UNQUOTE(JSON_EXTRACT(NEW.payload,'$.agency_id')) AS SIGNED)"
		}
		body := "INSERT INTO " + (DomesticCommissionClaim{}).TableName() +
			" (event_id,charge_id,user_id,source_hash,evidence_hash,cutover_version,effective_at_ms)" +
			" SELECT NEW.event_id,p.charge_id,p.user_id,NEW.payload_hash,p.evidence_hash,p.cutover_version,p.effective_at_ms" +
			" FROM " + (AgencyBillingOperation{}).TableName() + " o JOIN " + (DomesticCommissionPlan{}).TableName() +
			" p ON p.charge_id=o.charge_id JOIN " + (AgencyBillingJournal{}).TableName() + " j ON j.charge_id=p.charge_id AND j.segment_no=0" +
			" WHERE o.operation_id=NEW.operation_id AND o.segment_no=0 AND o.operation='finalize' AND o.revision=j.revision" +
			" AND o.committed_result=NEW.payload AND o.money_seq=NEW.money_seq AND o.event_count=1" +
			" AND NEW.event_kind='agency.billing_finalized' AND NEW.schema_version='agency-billing-v2' AND NEW.event_count=1 AND NEW.event_index=0" +
			" AND j.user_id=p.user_id AND NEW.user_id=p.user_id AND j.currency_code='CNY' AND j.status='finalized' AND j.business_status='success'" +
			" AND j.commission_amount_micros>0 AND NEW.created_at_ms>=p.effective_at_ms AND NEW.created_at_ms<p.expires_at_ms" +
			" AND " + now + ">=p.effective_at_ms AND " + now + "<p.expires_at_ms AND p.agency_id=" + agency + " AND " + splits + ";"
		if dialect == "postgres" {
			return header, "BEGIN " + body + " RETURN NEW; END;"
		}
		return header, "BEGIN " + body + " END"
	}
	if s.name == "agency_dcc_route_delivery" {
		condition := "NEW.status IN ('pending','retry','claimed') AND " + s.condition
		mapped := "CASE NEW.status WHEN 'pending' THEN 'commission_pending' WHEN 'retry' THEN 'commission_retry' ELSE 'commission_claimed' END"
		if dialect == "sqlite" {
			header = "CREATE TRIGGER " + s.name + " AFTER INSERT ON " + s.table + " FOR EACH ROW WHEN " + condition
			return header, "BEGIN UPDATE " + s.table + " SET status=" + mapped + " WHERE id=NEW.id; END"
		}
		if dialect == "postgres" {
			return header, "BEGIN IF " + condition + " THEN NEW.status := " + mapped + "; END IF; RETURN NEW; END;"
		}
		return header, "BEGIN IF " + condition + " THEN SET NEW.status=" + mapped + "; END IF; END"
	}
	const message = "'domestic commission ownership is immutable'"
	if dialect == "sqlite" {
		if s.condition != "" {
			header += " WHEN " + s.condition
		}
		return header, "BEGIN SELECT RAISE(ABORT, " + message + "); END"
	}
	body = "SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT=" + message + ";"
	if dialect == "postgres" {
		body = "RAISE EXCEPTION " + message + ";"
	}
	if s.condition != "" {
		body = "IF " + s.condition + " THEN " + body + " END IF;"
	}
	if dialect == "postgres" {
		return header, "BEGIN " + body + " RETURN NEW; END;"
	}
	return header, "BEGIN " + body + " END"
}

// PrepareDomesticCommissionClaims is additive. The ledger trigger stops even
// an older Hub from projecting an assigned earning. Delivery routing also
// covers refunds/rebuilt deliveries written by an old producer. Only compatible
// consumers may lease the commission_* states; no source receipt is fabricated.
func PrepareDomesticCommissionClaims(db *gorm.DB) error {
	if !db.Migrator().HasTable(&DomesticCommissionClaim{}) {
		if err := db.AutoMigrate(&DomesticCommissionClaim{}); err != nil {
			return err
		}
	}
	if !db.Migrator().HasTable(&DomesticCommissionPlan{}) {
		if err := db.AutoMigrate(&DomesticCommissionPlan{}); err != nil {
			return err
		}
	}
	if db.Migrator().HasIndex(&DomesticCommissionClaim{}, "uidx_agency_dcc_charge") {
		if err := validateDomesticCommissionChargeIndex(db); err != nil {
			return err
		}
	} else if err := db.Migrator().CreateIndex(&DomesticCommissionClaim{}, "uidx_agency_dcc_charge"); err != nil {
		return err
	}
	if err := validateDomesticCommissionKeys(db); err != nil {
		return err
	}
	for _, spec := range domesticClaimTriggers() {
		exists, err := hasDomesticClaimTrigger(db, spec)
		if err != nil {
			return err
		}
		if exists {
			continue
		}
		header, body := spec.definition(db.Dialector.Name())
		statements := []string{header + " " + body}
		if db.Dialector.Name() == "postgres" {
			statements = []string{
				"CREATE OR REPLACE FUNCTION " + spec.name + "_fn() RETURNS trigger LANGUAGE plpgsql AS $$ " + body + " $$",
				header + " EXECUTE PROCEDURE " + spec.name + "_fn()",
			}
		}
		for _, statement := range statements {
			if err := db.Exec(statement).Error; err != nil {
				return fmt.Errorf("domestic commission trigger %s: %w", spec.name, err)
			}
		}
	}
	return ValidateDomesticCommissionClaims(db)
}

func ValidateDomesticCommissionClaims(db *gorm.DB) error {
	if err := validateDomesticCommissionKeys(db); err != nil {
		return err
	}
	for _, spec := range domesticClaimTriggers() {
		ok, err := hasDomesticClaimTrigger(db, spec)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("domestic commission trigger %s is missing", spec.name)
		}
	}
	return nil
}

func validateDomesticCommissionKeys(db *gorm.DB) error {
	if err := validateDomesticCommissionPrimaryKey(db, (DomesticCommissionClaim{}).TableName(), "event_id"); err != nil {
		return err
	}
	if err := validateDomesticCommissionPrimaryKey(db, (DomesticCommissionPlan{}).TableName(), "charge_id"); err != nil {
		return err
	}
	return validateDomesticCommissionChargeIndex(db)
}

func validateDomesticCommissionChargeIndex(db *gorm.DB) error {
	var rows []struct {
		ColumnName string
		Valid      bool
	}
	table, name := (DomesticCommissionClaim{}).TableName(), "uidx_agency_dcc_charge"
	var sql string
	switch db.Dialector.Name() {
	case "sqlite":
		sql = `SELECT p.name AS column_name, i."unique"=1 AND i.partial=0 AS valid
			FROM pragma_index_list(?) i JOIN pragma_index_info(i.name) p WHERE i.name=? ORDER BY p.seqno`
	case "mysql":
		sql = `SELECT column_name AS column_name, non_unique=0 AND sub_part IS NULL AND index_type='BTREE' AS valid
			FROM information_schema.statistics WHERE table_schema=DATABASE() AND table_name=? AND index_name=? ORDER BY seq_in_index`
	case "postgres":
		sql = `SELECT pg_get_indexdef(i.indexrelid,1,true) AS column_name,
			i.indisvalid AND i.indisready AND i.indisunique AND i.indnatts=1 AND i.indpred IS NULL
			AND i.indexprs IS NULL AND a.amname='btree' AS valid FROM pg_index i JOIN pg_class c ON c.oid=i.indexrelid
			JOIN pg_am a ON a.oid=c.relam WHERE i.indrelid=to_regclass(?) AND c.relname=?`
	default:
		return errors.New("unsupported domestic commission database")
	}
	if err := db.Raw(sql, table, name).Scan(&rows).Error; err != nil {
		return err
	}
	if len(rows) != 1 || rows[0].ColumnName != "charge_id" || !rows[0].Valid {
		return errors.New("domestic commission charge index is missing or conflicting")
	}
	return nil
}

func validateDomesticCommissionPrimaryKey(db *gorm.DB, table, column string) error {
	var columns []string
	switch db.Dialector.Name() {
	case "sqlite":
		if err := db.Raw(`SELECT name FROM pragma_table_info(?) WHERE pk>0 ORDER BY pk`, table).Scan(&columns).Error; err != nil {
			return err
		}
	case "mysql":
		if err := db.Raw(`SELECT column_name FROM information_schema.statistics WHERE table_schema=DATABASE() AND table_name=?
			AND index_name='PRIMARY' AND non_unique=0 AND sub_part IS NULL AND index_type='BTREE' ORDER BY seq_in_index`, table).Scan(&columns).Error; err != nil {
			return err
		}
	case "postgres":
		if err := db.Raw(`SELECT pg_get_indexdef(i.indexrelid,1,true) FROM pg_index i JOIN pg_class c ON c.oid=i.indexrelid
			JOIN pg_am a ON a.oid=c.relam WHERE i.indrelid=to_regclass(?) AND i.indisprimary AND i.indisunique AND i.indisvalid AND i.indisready
			AND i.indnatts=1 AND i.indpred IS NULL AND i.indexprs IS NULL AND a.amname='btree'`, table).Scan(&columns).Error; err != nil {
			return err
		}
	default:
		return errors.New("unsupported domestic commission database")
	}
	if len(columns) != 1 || columns[0] != column {
		return fmt.Errorf("domestic commission %s primary key is missing or conflicting", table)
	}
	return nil
}

func hasDomesticClaimTrigger(db *gorm.DB, spec domesticClaimTrigger) (bool, error) {
	var rows []struct {
		Correct bool
		Body    string
	}
	dialect := db.Dialector.Name()
	header, expected := spec.definition(dialect)
	var sql string
	var args []any
	switch dialect {
	case "sqlite":
		sql = `SELECT tbl_name=? AS correct,sql AS body
			FROM sqlite_master WHERE type='trigger' AND name=?`
		args = []any{spec.table, spec.name}
		expected = header + " " + expected
	case "mysql":
		sql = `SELECT (event_object_table=? AND action_timing='BEFORE' AND event_manipulation=?) AS correct,action_statement AS body
			FROM information_schema.triggers WHERE trigger_schema=DATABASE() AND trigger_name=?`
		args = []any{spec.table, spec.event, spec.name}
	case "postgres":
		kind := map[string]int{"INSERT": 7, "DELETE": 11, "UPDATE": 19}[spec.event]
		sql = `SELECT (t.tgtype=? AND t.tgenabled IN ('O','A') AND NOT t.tgisinternal AND t.tgqual IS NULL
			AND t.tgattr::text='' AND t.tgnargs=0 AND l.lanname='plpgsql' AND p.proname=?
			AND p.pronamespace=c.relnamespace AND NOT p.prosecdef AND p.proconfig IS NULL) AS correct,p.prosrc AS body
			FROM pg_trigger t JOIN pg_proc p ON p.oid=t.tgfoid JOIN pg_language l ON l.oid=p.prolang
			JOIN pg_class c ON c.oid=t.tgrelid WHERE t.tgrelid=to_regclass(?) AND t.tgname=?`
		args = []any{kind, spec.name + "_fn", spec.table, spec.name}
	default:
		return false, errors.New("unsupported domestic commission database")
	}
	if err := db.Raw(sql, args...).Scan(&rows).Error; err != nil {
		return false, err
	}
	if len(rows) == 0 {
		return false, nil
	}
	if len(rows) != 1 || !rows[0].Correct || strings.Join(strings.Fields(rows[0].Body), " ") != expected {
		return false, fmt.Errorf("domestic commission trigger %s conflicts", spec.name)
	}
	return true, nil
}
