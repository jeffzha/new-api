// agency-commission-claim stages one exact reserved domestic charge. Run from
// the protected regional operator context after the producer/consumer handoff.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service/opsbridge"
)

func main() {
	var claim model.DomesticCommissionClaim
	var first model.FirstChatReview
	firstChat := flag.Bool("first-chat", false, "preview or wait for exactly one reviewed local chat reservation")
	preview := flag.String("review-hash", "", "exact first chat preview hash required with -apply")
	flag.Int64Var(&first.BindingID, "binding", 0, "reviewed first chat binding")
	flag.StringVar(&first.Model, "model", "", "reviewed first chat model")
	flag.IntVar(&first.SalesBPS, "sales-bps", 0, "reviewed sales coefficient")
	flag.IntVar(&first.SettlementBPS, "settlement-bps", 0, "reviewed settlement coefficient")
	flag.StringVar(&first.FundingHash, "funding-hash", "", "reviewed first paid event SHA-256")
	flag.StringVar(&first.BodyHash, "body-hash", "", "reviewed non-sensitive JSON fixture SHA-256")
	var agencyID, expiresAtMS int64
	var tenant, distributor, evidence string
	flag.StringVar(&tenant, "tenant", "", "exact domestic OPS tenant")
	flag.StringVar(&distributor, "distributor", "", "exact reviewed OPS distributor ID")
	flag.StringVar(&claim.EventID, "event", "", "reviewed original billing event ID")
	flag.StringVar(&claim.ChargeID, "charge", "", "reviewed original charge ID")
	flag.Int64Var(&claim.UserID, "user", 0, "reviewed source user ID")
	flag.StringVar(&claim.SourceHash, "source-hash", "", "original source payload SHA-256")
	flag.Int64Var(&agencyID, "agency", 0, "exact frozen source agency ID for a reserved charge")
	flag.StringVar(&evidence, "evidence-hash", "", "approved review SHA-256")
	flag.Int64Var(&claim.CutoverVersion, "review-version", 0, "approved review version")
	flag.Int64Var(&claim.EffectiveAtMS, "effective-at-ms", 0, "earliest eligible event UTC epoch milliseconds")
	flag.Int64Var(&expiresAtMS, "expires-at-ms", 0, "exclusive end of the enrollment window in UTC epoch milliseconds")
	apply := flag.Bool("apply", false, "commit the reviewed pre-settlement plan; default validates only")
	delivery := flag.Bool("delivery", false, "compare one owned charge with the domestic OPS receipt; no enrollment")
	token := flag.Int64("token-id", 0, "reviewed source token ID for first chat or delivery")
	review := flag.String("batch-hash", "", "exact preview hash required for delivery with -apply")
	flag.Parse()
	if !*firstChat && (first != (model.FirstChatReview{}) || *preview != "") {
		fmt.Fprintln(os.Stderr, "first chat review arguments cannot be combined with other modes")
		os.Exit(2)
	}
	if *firstChat {
		if *delivery || *review != "" || claim.ChargeID != "" || claim.EventID != "" || claim.SourceHash != "" || *apply != (*preview != "") {
			fmt.Fprintln(os.Stderr, "first chat requires a separate preview, without client-specified charge or event")
			os.Exit(2)
		}
	} else if *delivery {
		if claim.EventID == "" || agencyID <= 0 || *token <= 0 || expiresAtMS != 0 || *apply != (*review != "") {
			fmt.Fprintln(os.Stderr, "delivery requires an owned event, agency, token ID and a fresh preview before applying")
			os.Exit(2)
		}
	} else if *review != "" || *token != 0 || claim.EventID != "" && (*apply || agencyID != 0 || expiresAtMS != 0) || claim.EventID == "" && claim.SourceHash != "" {
		fmt.Fprintln(os.Stderr, "finalized events can only be reviewed; plan a reserved charge before settlement")
		os.Exit(2)
	}
	if flag.NArg() != 0 || tenant == "" || len(tenant) > 128 || strings.TrimSpace(tenant) != tenant || tenant != os.Getenv("AGENCY_COMMISSION_OPS_TENANT") ||
		distributor == "" || len(distributor) > 128 || strings.TrimSpace(distributor) != distributor ||
		!strings.HasPrefix(os.Getenv("SQL_DSN"), "postgres://") && !strings.HasPrefix(os.Getenv("SQL_DSN"), "postgresql://") {
		fmt.Fprintln(os.Stderr, "exact domestic OPS tenant, reviewed distributor and existing PostgreSQL source are required")
		os.Exit(2)
	}
	digest, err := hex.DecodeString(evidence)
	if err != nil || len(digest) != 32 || strings.ToLower(evidence) != evidence {
		fmt.Fprintln(os.Stderr, "approved review SHA-256 is required")
		os.Exit(2)
	}
	// Freeze the reviewed recipient across systems even if the directory
	// mapping changes between assignment and OPS registration.
	bound := sha256.Sum256(fmt.Appendf(nil, "agency-domestic-commission-review/v2\n%d:%s\n%d:%s\n%s", len(tenant), tenant, len(distributor), distributor, evidence))
	claim.EvidenceHash = hex.EncodeToString(bound[:])
	if *firstChat {
		first.TokenID = *token
		first.Plan = model.DomesticCommissionPlan{UserID: claim.UserID, AgencyID: agencyID, EvidenceHash: claim.EvidenceHash, CutoverVersion: claim.CutoverVersion, EffectiveAtMS: claim.EffectiveAtMS, ExpiresAtMS: expiresAtMS}
		if err := reviewFirstChat(first, *preview); err != nil {
			fmt.Fprintln(os.Stderr, "first chat not confirmed; inspect original reservation, plan and ownership before any further action")
			os.Exit(1)
		}
		return
	}
	if *delivery {
		if err := deliver(claim, tenant, distributor, agencyID, *token, *review); err != nil {
			fmt.Fprintln(os.Stderr, "delivery not confirmed; check the original OPS receipt, scope and attempt record before any further action")
			os.Exit(1)
		}
		return
	}
	ctx, stop := context.WithTimeout(context.Background(), 4*time.Second)
	defer stop()
	if err := run(ctx, claim, agencyID, expiresAtMS, *apply); err != nil {
		fmt.Fprintln(os.Stderr, "commission review or plan not confirmed; check the exact source charge, frozen recipient, window and database readiness")
		os.Exit(1)
	}
}

func deliver(claim model.DomesticCommissionClaim, tenant, distributor string, agency, token int64, review string) error {
	dir := os.Getenv("AGENCY_COMMISSION_DELIVERY_DIR")
	info, err := os.Lstat(dir)
	if err != nil || !filepath.IsAbs(dir) || !info.IsDir() || info.Mode().Perm() != 0700 || os.Getenv("OPS_BRIDGE_ENABLED") == "true" {
		return fmt.Errorf("dedicated private commission state required")
	}
	ctx, stop := context.WithTimeout(context.Background(), 15*time.Second)
	defer stop()
	bridge, err := opsbridge.Open(opsbridge.Config{URL: os.Getenv("OPS_BRIDGE_URL"), Key: os.Getenv("OPS_GATEWAY_KEY"), GatewayID: "gateway-production", StateDir: filepath.Join(dir, "selected-commission-v1")})
	if err != nil {
		return err
	}
	defer bridge.Close()
	readCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	db, err := model.OpenCNIntegrityOperatorDB(readCtx)
	if err != nil {
		return err
	}
	pool, err := db.DB()
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := model.ValidateDomesticCommissionClaims(db.WithContext(readCtx)); err != nil {
		return err
	}
	rows, err := model.DomesticCommissionBatch(readCtx, db, claim, agency, token)
	if err != nil {
		return err
	}
	cancel()
	scope := opsbridge.DomesticReceiptScope{Tenant: tenant, Gateway: "gateway-production", Distributor: distributor, Agency: strconv.FormatInt(agency, 10), User: strconv.FormatInt(claim.UserID, 10)}
	raw := make([]string, len(rows))
	digest := sha256.New()
	fmt.Fprintf(digest, "commission-batch/v1:%s:%s:%d:%d:%d:%s:", bridge.Scope(), claim.EvidenceHash, agency, claim.UserID, token, claim.SourceHash)
	for i, row := range rows {
		raw[i] = row.Payload
		digest.Write([]byte(row.PayloadHash))
	}
	batch := hex.EncodeToString(digest.Sum(nil))
	if review != "" && review != batch {
		return fmt.Errorf("reviewed source changed")
	}
	confirmed, err := bridge.DeliverDomesticBatch(ctx, scope, raw, review != "")
	if err != nil {
		return err
	}
	result, err := common.Marshal(map[string]any{"events": len(rows), "batch_hash": batch, "confirmed": confirmed, "remaining": len(rows) - confirmed, "preview": review == ""})
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(os.Stdout, string(result))
	return err
}

func run(ctx context.Context, claim model.DomesticCommissionClaim, agencyID, expiresAtMS int64, apply bool) error {
	db, err := model.OpenCNIntegrityOperatorDB(ctx)
	if err != nil {
		return err
	}
	pool, err := db.DB()
	if err != nil {
		return err
	}
	defer pool.Close()
	if claim.EventID != "" {
		err = model.ReviewDomesticCommissionClaim(ctx, db, claim)
	} else {
		err = model.EnrollDomesticCommissionPlan(ctx, db, model.DomesticCommissionPlan{
			ChargeID: claim.ChargeID, UserID: claim.UserID, AgencyID: agencyID, EvidenceHash: claim.EvidenceHash,
			CutoverVersion: claim.CutoverVersion, EffectiveAtMS: claim.EffectiveAtMS, ExpiresAtMS: expiresAtMS,
		}, apply)
	}
	if err != nil {
		return err
	}
	out, err := common.Marshal(struct {
		ChargeID string `json:"charge_id"`
		EventID  string `json:"event_id,omitempty"`
		Planned  bool   `json:"planned"`
	}{claim.ChargeID, claim.EventID, apply})
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(os.Stdout, string(out))
	return err
}
