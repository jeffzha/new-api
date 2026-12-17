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
	delivery := flag.Bool("delivery", false, "compare explicitly reviewed charges with the domestic OPS receipt; no enrollment")
	var previous, extra []string
	flag.Func("prior-reviewed", "next chat only: charge,event,source-hash,evidence-hash,review-version,effective-at-ms for every previous settlement", func(value string) error {
		if len(previous) >= 30 || len(value) > 512 {
			return fmt.Errorf("too many or oversized previous approvals")
		}
		previous = append(previous, value)
		return nil
	})
	flag.Func("also-reviewed", "delivery only: charge,event,source-hash,evidence-hash,review-version,effective-at-ms (repeat per additional approved settlement)", func(value string) error {
		if len(extra) >= 30 || len(value) > 512 {
			return fmt.Errorf("too many or oversized domestic settlement reviews")
		}
		extra = append(extra, value)
		return nil
	})
	token := flag.Int64("token-id", 0, "reviewed source token ID for first chat or delivery")
	review := flag.String("batch-hash", "", "exact preview hash required for delivery with -apply")
	flag.Parse()
	if len(previous) > 0 && !*firstChat {
		fmt.Fprintln(os.Stderr, "previous approvals require the single chat review mode")
		os.Exit(2)
	}
	if len(extra) > 0 && !*delivery {
		fmt.Fprintln(os.Stderr, "additional reviews are only valid for delivery")
		os.Exit(2)
	}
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
	var err error
	claim.EvidenceHash, err = boundReview(tenant, distributor, evidence)
	if err != nil {
		fmt.Fprintln(os.Stderr, "approved review SHA-256 is required")
		os.Exit(2)
	}
	if *firstChat {
		first.TokenID = *token
		first.Plan = model.DomesticCommissionPlan{UserID: claim.UserID, AgencyID: agencyID, EvidenceHash: claim.EvidenceHash, CutoverVersion: claim.CutoverVersion, EffectiveAtMS: claim.EffectiveAtMS, ExpiresAtMS: expiresAtMS}
		prior, err := deliveryReviews(claim, tenant, distributor, previous)
		if err != nil {
			fmt.Fprintln(os.Stderr, "invalid prior chat approvals")
			os.Exit(2)
		}
		if err := reviewFirstChat(first, *preview, prior[1:], tenant, distributor); err != nil {
			fmt.Fprintln(os.Stderr, "first chat not confirmed; inspect original reservation, plan and ownership before any further action")
			os.Exit(1)
		}
		return
	}
	if *delivery {
		claims, err := deliveryReviews(claim, tenant, distributor, extra)
		if err != nil {
			fmt.Fprintln(os.Stderr, "invalid additional settlement review")
			os.Exit(2)
		}
		if err := deliver(claims, tenant, distributor, agencyID, *token, *review); err != nil {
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

// Bind each independent approval to the same OPS tenant and recipient. Never
// take a caller-provided bound hash or infer ownership from the latest mapping.
func boundReview(tenant, distributor, evidence string) (string, error) {
	digest, err := hex.DecodeString(evidence)
	if err != nil || len(digest) != 32 || strings.ToLower(evidence) != evidence {
		return "", fmt.Errorf("invalid review digest")
	}
	bound := sha256.Sum256(fmt.Appendf(nil, "agency-domestic-commission-review/v2\n%d:%s\n%d:%s\n%s", len(tenant), tenant, len(distributor), distributor, evidence))
	return hex.EncodeToString(bound[:]), nil
}

func deliveryReviews(first model.DomesticCommissionClaim, tenant, distributor string, extra []string) ([]model.DomesticCommissionClaim, error) {
	claims := []model.DomesticCommissionClaim{first}
	for _, line := range extra {
		f := strings.Split(line, ",")
		if len(f) != 6 || f[0] == "" || f[1] == "" || len(f[0]) > 128 || len(f[1]) > 128 || strings.TrimSpace(f[0]) != f[0] || strings.TrimSpace(f[1]) != f[1] {
			return nil, fmt.Errorf("invalid review fields")
		}
		v, e1 := strconv.ParseInt(f[4], 10, 64)
		at, e2 := strconv.ParseInt(f[5], 10, 64)
		h, e3 := boundReview(tenant, distributor, f[3])
		source, e4 := hex.DecodeString(f[2])
		if e1 != nil || e2 != nil || e3 != nil || e4 != nil || len(source) != 32 || strings.ToLower(f[2]) != f[2] || v <= 0 || at <= 0 {
			return nil, fmt.Errorf("invalid settlement approval")
		}
		claims = append(claims, model.DomesticCommissionClaim{ChargeID: f[0], EventID: f[1], SourceHash: f[2], UserID: first.UserID, EvidenceHash: h, CutoverVersion: v, EffectiveAtMS: at})
	}
	return claims, nil
}

func openCommissionBridge() (*opsbridge.Bridge, error) {
	dir := os.Getenv("AGENCY_COMMISSION_DELIVERY_DIR")
	info, err := os.Lstat(dir)
	if err != nil || !filepath.IsAbs(dir) || !info.IsDir() || info.Mode().Perm() != 0700 || os.Getenv("OPS_BRIDGE_ENABLED") == "true" {
		return nil, fmt.Errorf("dedicated private commission state required")
	}
	return opsbridge.Open(opsbridge.Config{URL: os.Getenv("OPS_BRIDGE_URL"), Key: os.Getenv("OPS_GATEWAY_KEY"), GatewayID: "gateway-production", StateDir: filepath.Join(dir, "selected-commission-v1")})
}

func deliver(claims []model.DomesticCommissionClaim, tenant, distributor string, agency, token int64, review string) error {
	claim := claims[0]
	ctx, stop := context.WithTimeout(context.Background(), 15*time.Second)
	defer stop()
	bridge, err := openCommissionBridge()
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
	var rows []model.AgencyBillingOutbox
	if len(claims) == 1 {
		rows, err = model.DomesticCommissionBatch(readCtx, db, claim, agency, token)
	} else {
		rows, err = model.DomesticCommissionSeries(readCtx, db, claims, agency, token)
	}
	if err != nil {
		return err
	}
	cancel()
	scope := opsbridge.DomesticReceiptScope{Tenant: tenant, Gateway: "gateway-production", Distributor: distributor, Agency: strconv.FormatInt(agency, 10), User: strconv.FormatInt(claim.UserID, 10)}
	raw := make([]string, len(rows))
	for i, row := range rows {
		raw[i] = row.Payload
	}
	batch, err := deliveryDigest(bridge.Scope(), agency, token, claims, rows)
	if err != nil {
		return err
	}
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

func deliveryDigest(scope string, agency, token int64, claims []model.DomesticCommissionClaim, rows []model.AgencyBillingOutbox) (string, error) {
	digest := sha256.New()
	if len(claims) == 1 {
		claim := claims[0]
		fmt.Fprintf(digest, "commission-batch/v1:%s:%s:%d:%d:%d:%s:", scope, claim.EvidenceHash, agency, claim.UserID, token, claim.SourceHash)
	} else {
		approval, err := common.Marshal(claims)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(digest, "commission-series/v1:%s:%d:%d:%x:", scope, agency, token, sha256.Sum256(approval))
	}
	for _, row := range rows {
		digest.Write([]byte(row.PayloadHash))
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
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
