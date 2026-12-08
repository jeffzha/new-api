package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
)

func main() {
	prepare := flag.Bool("prepare", false, "prepare only the additive provenance table")
	user := flag.Int("user", 0, "verified customer ID")
	topup := flag.Int("topup", 0, "verified top-up ID")
	lot := flag.Int64("lot", 0, "verified opening lot ID")
	actor := flag.Int("actor", 0, "root reviewer ID")
	reason := flag.String("reason", "", "operator evidence reference and reason")
	apply := flag.String("apply-hash", "", "exact approved dry-run hash; empty is read-only")
	flag.Parse()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	db, err := model.OpenCNIntegrityOperatorDB(ctx)
	if err != nil {
		fail()
	}
	pool, err := db.DB()
	if err != nil {
		fail()
	}
	defer pool.Close()
	if *prepare {
		if *apply != "" || *user != 0 || *topup != 0 || *lot != 0 {
			fail()
		}
		err = model.PrepareRechargeProvenanceSchema(db)
		if err != nil {
			fail()
		}
		fmt.Println("prepared=true")
		return
	}
	plan, err := model.LinkOpeningRecharge(db.WithContext(ctx), *user, *topup, *lot, *actor, *reason, *apply)
	if err != nil {
		fail()
	}
	raw, err := common.Marshal(plan)
	if err != nil {
		fail()
	}
	fmt.Println(string(raw))
}

func fail() {
	fmt.Fprintln(os.Stderr, "provenance operation refused; review source evidence and database readiness")
	os.Exit(1)
}
