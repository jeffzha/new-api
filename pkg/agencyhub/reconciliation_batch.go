package agencyhub

import (
	"fmt"

	"github.com/QuantumNous/new-api/model"
	"gorm.io/gorm"
)

// No data outlives the read-only transaction. Only prefetch on the two large
// sources. Do not substitute Go map lookups for MySQL's collated text matches.
// The individual evidence endpoint always loads from its own transaction.
type reconciliationBatch struct {
	events     map[string]model.AgencyBillingOutbox
	receipts   map[string]model.AgencySourceEvent
	deliveries map[string]model.AgencyEventDelivery
	operations map[string][]model.AgencyBillingOperation
	emitted    map[string][]model.AgencyBillingOutbox
}

func loadReconciliationEvidence(tx *gorm.DB, kind string, rows []reconciliationRow) (*reconciliationBatch, error) {
	if len(rows) == 0 || (kind != "billing_operation" && kind != "billing_outbox") || tx.Dialector.Name() == "mysql" {
		return nil, nil
	}
	b := &reconciliationBatch{}
	ids := make([]string, 0, len(rows))
	if kind == "billing_outbox" {
		for _, row := range rows {
			ids = append(ids, row.EventID)
		}
		var events []model.AgencyBillingOutbox
		if err := tx.Where("event_id IN ?", ids).Find(&events).Error; err != nil {
			return nil, err
		}
		b.events = make(map[string]model.AgencyBillingOutbox, len(events))
		for _, event := range events {
			b.events[event.EventID] = event
		}
		var receipts []model.AgencySourceEvent
		if err := tx.Omit("payload").Where("event_id IN ?", ids).Find(&receipts).Error; err != nil {
			return nil, err
		}
		b.receipts = make(map[string]model.AgencySourceEvent, len(receipts))
		for _, receipt := range receipts {
			b.receipts[receipt.EventID] = receipt
		}
		var deliveries []model.AgencyEventDelivery
		if err := tx.Select("id,event_id,status").Where("event_id IN ?", ids).Find(&deliveries).Error; err != nil {
			return nil, err
		}
		b.deliveries = make(map[string]model.AgencyEventDelivery, len(deliveries))
		for _, delivery := range deliveries {
			b.deliveries[delivery.EventID] = delivery
		}
		return b, nil
	}
	for _, row := range rows {
		id := row.OperationID
		if id == "" {
			id = row.ChargeID
		}
		// Empty legacy identities have different OR semantics. Fall back to
		// the point check rather than broadening an IN predicate to all rows.
		if id == "" {
			return nil, nil
		}
		ids = append(ids, id)
	}
	var operations []model.AgencyBillingOperation
	limit := 2*len(rows) + 1
	err := tx.Where("operation_id IN ? OR ((operation_id = ? OR operation_id IS NULL) AND charge_id IN ?)", ids, "", ids).Limit(limit).Find(&operations).Error
	if err != nil {
		return nil, err
	}
	if len(operations) == limit {
		return nil, nil
	}
	b.operations = make(map[string][]model.AgencyBillingOperation, len(operations))
	for _, op := range operations {
		id := op.OperationID
		if id == "" {
			id = op.ChargeID
		}
		b.operations[id] = append(b.operations[id], op)
		ids = append(ids, fmt.Sprintf("%s:%d:%d:%s", op.ChargeID, op.SegmentNo, op.Revision, op.Operation))
	}
	var emitted []model.AgencyBillingOutbox
	if err := tx.Where("operation_id IN ?", ids).Order("event_index ASC, id ASC").Limit(limit).Find(&emitted).Error; err != nil {
		return nil, err
	}
	if len(emitted) == limit {
		return nil, nil
	}
	b.emitted = make(map[string][]model.AgencyBillingOutbox, len(emitted))
	for _, event := range emitted {
		b.emitted[event.OperationID] = append(b.emitted[event.OperationID], event)
	}
	return b, nil
}
