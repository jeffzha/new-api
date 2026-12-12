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
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
)

func main() {
	var claim model.DomesticCommissionClaim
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
	flag.Parse()
	if claim.EventID != "" && (*apply || agencyID != 0 || expiresAtMS != 0) || claim.EventID == "" && claim.SourceHash != "" {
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
	ctx, stop := context.WithTimeout(context.Background(), 4*time.Second)
	defer stop()
	if err := run(ctx, claim, agencyID, expiresAtMS, *apply); err != nil {
		fmt.Fprintln(os.Stderr, "commission review or plan not confirmed; check the exact source charge, frozen recipient, window and database readiness")
		os.Exit(1)
	}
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
