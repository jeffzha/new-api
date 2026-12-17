package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/internal/agencyfirstchat"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
	"github.com/QuantumNous/new-api/service/opsbridge"
	"gorm.io/gorm"
)

func reviewFirstChat(r model.FirstChatReview, approved string, prior []model.DomesticCommissionClaim, tenant, distributor string) error {
	if err := r.Validate(); err != nil {
		return err
	}
	producers := os.Getenv("AGENCY_DOMESTIC_FIRST_CHAT_PRODUCERS")
	if !regexp.MustCompile(`^[1-9][0-9]{0,9}:[1-9][0-9]{0,19}(,[1-9][0-9]{0,9}:[1-9][0-9]{0,19}){0,2}$`).MatchString(producers) {
		return errors.New("reviewed gateway processes required")
	}
	hash, err := agencycontract.CanonicalHash(struct {
		Review    model.FirstChatReview
		Producers string
	}{r, producers})
	if err != nil {
		return err
	}
	ctx, stop := context.WithTimeout(context.Background(), 4*time.Second)
	defer stop()
	db, err := model.OpenCNIntegrityOperatorDB(ctx)
	if err != nil {
		return err
	}
	pool, err := db.DB()
	if err != nil {
		return err
	}
	defer pool.Close()
	seq := int64(2)
	check := r.CheckFirstChat
	if len(prior) > 0 {
		bridge, err := openCommissionBridge()
		if err != nil {
			return err
		}
		defer bridge.Close()
		var rows []model.AgencyBillingOutbox
		if len(prior) == 1 {
			rows, err = model.DomesticCommissionBatch(ctx, db, prior[0], r.Plan.AgencyID, r.TokenID)
		} else {
			rows, err = model.DomesticCommissionSeries(ctx, db, prior, r.Plan.AgencyID, r.TokenID)
		}
		if err != nil {
			return err
		}
		scope := opsbridge.DomesticReceiptScope{Tenant: tenant, Gateway: "gateway-production", Distributor: distributor, User: strconv.FormatInt(r.Plan.UserID, 10), Agency: strconv.FormatInt(r.Plan.AgencyID, 10)}
		prefix, err := confirmedChatPrefix(ctx, bridge, scope, rows)
		if err != nil {
			return err
		}
		through := int64(len(rows))
		seq = through + 1
		hash, err = agencycontract.CanonicalHash(struct {
			Purpose, Review, Bridge, Prefix string
			Through                         int64
			Prior                           []model.DomesticCommissionClaim
		}{"next-chat/v1", hash, bridge.Scope(), prefix, through, prior})
		if err != nil {
			return err
		}
		check = func(ctx context.Context, db *gorm.DB, charge string) error {
			return r.CheckNextChat(ctx, db, charge, prior, through, prefix)
		}
	}
	if approved != "" && approved != hash {
		return errors.New("chat review changed")
	}
	if err = check(ctx, db, ""); err != nil {
		return err
	}
	stop()
	if approved == "" {
		_, err = fmt.Fprintf(os.Stdout, "{\"preview\":true,\"review_hash\":%q}\n", hash)
		return err
	}
	// Do not keep a transaction open during the bounded rendezvous. Every
	// emission is flushed by the direct write to stdout; never log the body.
	until := time.Now().Add(45 * time.Second)
	if end := time.UnixMilli(r.Plan.ExpiresAtMS); end.Before(until) {
		until = end
	}
	return agencyfirstchat.WaitAt(seq, until, r.BodyHash, strings.Split(producers, ","), func() error {
		_, err := fmt.Fprintf(os.Stdout, "{\"waiting\":true,\"review_hash\":%q}\n", hash)
		return err
	}, func(charge string) error {
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		if err := check(ctx, db, charge); err != nil {
			return err
		}
		_, err := fmt.Fprintf(os.Stdout, "{\"planned\":true,\"charge_id\":%q,\"review_hash\":%q}\n", charge, hash)
		return err
	})
}

// Query the authenticated original receipt, never send a missing suffix here.
func confirmedChatPrefix(ctx context.Context, bridge *opsbridge.Bridge, scope opsbridge.DomesticReceiptScope, rows []model.AgencyBillingOutbox) (string, error) {
	if len(rows) < 3 || len(rows) > 61 {
		return "", errors.New("no room for a reviewed reservation, settlement and reversal")
	}
	var raw []string
	var hashes strings.Builder
	for _, row := range rows {
		if opsbridge.BillingSourceProof(row.Payload) != row.PayloadHash {
			return "", errors.New("original event changed")
		}
		raw = append(raw, row.Payload)
		hashes.WriteString(row.PayloadHash)
	}
	confirmed, err := bridge.DeliverDomesticBatch(ctx, scope, raw, false)
	if err != nil || confirmed != len(rows) {
		return "", errors.New("previous domestic receipt not confirmed")
	}
	return model.AgencyComponentKey(hashes.String()), nil
}
