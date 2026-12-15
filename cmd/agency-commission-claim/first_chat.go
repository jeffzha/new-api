package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/internal/agencyfirstchat"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
)

func reviewFirstChat(r model.FirstChatReview, approved string) error {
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
	if err != nil || approved != "" && hash != approved {
		return errors.New("first chat review changed")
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
	if err = r.CheckFirstChat(ctx, db, ""); err != nil {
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
	return agencyfirstchat.Wait(until, r.BodyHash, strings.Split(producers, ","), func() error {
		_, err := fmt.Fprintf(os.Stdout, "{\"waiting\":true,\"review_hash\":%q}\n", hash)
		return err
	}, func(charge string) error {
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		if err := r.CheckFirstChat(ctx, db, charge); err != nil {
			return err
		}
		_, err := fmt.Fprintf(os.Stdout, "{\"planned\":true,\"charge_id\":%q,\"review_hash\":%q}\n", charge, hash)
		return err
	})
}
