package agencyhub

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/csv"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func newAgencyTestApp(t *testing.T) *App {
	t.Helper()
	t.Setenv("AGENCY_ONBOARDING_ENABLED", "true")
	dsn := "file:agency-hub-test-" + strings.ReplaceAll(t.Name(), "/", "-") + "?mode=memory&cache=shared"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, model.MigrateAgency(db))
	require.NoError(t, db.AutoMigrate(&model.TopUp{}))
	previousDB := model.DB
	model.DB = db
	t.Cleanup(func() { model.DB = previousDB })
	return New(db, db, Config{BasePath: "/agency", PublicBaseURL: "https://gateway.example", SessionIdle: 30 * time.Minute, SessionAbsolute: time.Hour, MaxLoginAttempts: 5, SalesCapBPS: 30000, MinSpreadBPS: 500, WithdrawalsEnabled: true})
}

func seedConfirmedPlatformPricing(t *testing.T, app *App, prices ...agencycontract.PlatformModelPrice) {
	t.Helper()
	policy := agencycontract.PlatformPolicy{Revision: 1, ModelPrices: prices}
	require.NoError(t, agencycontract.ValidatePlatformPolicy(policy))
	encoded, err := common.Marshal(policy)
	require.NoError(t, err)
	version := model.AgencyPlatformPriceVersion{Revision: 1, PolicyJSON: string(encoded), PolicyHash: "test-confirmed-pricing", CreatedByID: 1, CreatedAtMS: 1}
	require.NoError(t, app.db.Create(&version).Error)
	require.NoError(t, app.db.Create(&model.AgencyPlatformPriceState{ID: 1, Revision: 1, CurrentVersionID: version.ID, UpdatedAtMS: 1}).Error)
}

func TestOpsPolicyCustomerSnapshotAndReplay(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			var dialector gorm.Dialector
			if dialect == "sqlite" {
				dialector = sqlite.Open(filepath.Join(t.TempDir(), "ops-policy.sqlite"))
			} else {
				dsn := strings.TrimSpace(os.Getenv("AGENCY_HUB_TEST_" + strings.ToUpper(dialect) + "_DSN"))
				if os.Getenv("AGENCY_HUB_RUN_EXTERNAL_DB_TESTS") != "1" || dsn == "" {
					t.Skip("isolated external test database is not configured")
				}
				if dialect == "mysql" {
					dialector = mysql.Open(dsn)
				} else {
					dialector = postgres.New(postgres.Config{DSN: dsn, PreferSimpleProtocol: true})
				}
			}
			db, err := gorm.Open(dialector, &gorm.Config{})
			require.NoError(t, err)
			pool, err := db.DB()
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, pool.Close()) })
			require.NoError(t, model.MigrateAgency(db))
			require.NoError(t, model.MigrateAgency(db))
			require.NoError(t, db.AutoMigrate(&model.User{}, &model.Task{}, &model.TopUp{}))
			db = db.Begin()
			require.NoError(t, db.Error)
			t.Cleanup(func() { require.NoError(t, db.Rollback().Error) })
			runOpsPolicyCustomerSnapshotAndReplay(t, New(db, db, Config{SalesCapBPS: 30000}))
		})
	}
}

func runOpsPolicyCustomerSnapshotAndReplay(t *testing.T, app *App) {
	t.Helper()
	policy := agencycontract.Policy{DefaultSettlementBPS: 7500, DefaultChildCostBPS: 9000, DefaultSalesBPS: 9000, MinSpreadBPS: 500, SalesCapBPS: 30000}
	agency, _, err := app.CreateAgency(1, "Ops policy", "ops-policy", policy)
	require.NoError(t, err)
	require.NoError(t, app.db.Create(&model.AgencyActiveUserBinding{UserID: 42, AgencyID: agency.ID, BindingID: 42, Revision: 1}).Error)
	overrides := []OpsCustomerSalesOverride{{UserID: 42, OriginModelName: "*", SalesBPS: 9500}}
	revision, created, err := ApplyOpsAgencyPolicy(app.db, agency.ID, policy, overrides, nil, "ops-p1")
	require.NoError(t, err)
	assert.True(t, created)
	assert.EqualValues(t, 2, revision)
	var row model.AgencyCustomerSalesOverride
	require.NoError(t, app.db.Where("agency_id = ? AND user_id = ?", agency.ID, 42).First(&row).Error)
	assert.Empty(t, row.ModelKey)
	assert.Empty(t, row.OriginModelName)
	assert.Equal(t, 9500, row.SalesBPS)
	overrides[0].SalesBPS = 10000
	revision, created, err = ApplyOpsAgencyPolicy(app.db, agency.ID, policy, overrides, nil, "ops-p2")
	require.NoError(t, err)
	assert.True(t, created, "customer-only changes must publish")
	assert.EqualValues(t, 3, revision)
	row = model.AgencyCustomerSalesOverride{}
	require.NoError(t, app.db.Where("agency_id = ? AND user_id = ?", agency.ID, 42).First(&row).Error)
	assert.Equal(t, 10000, row.SalesBPS)
	assert.EqualValues(t, 3, row.Revision)
	overrides[0].SalesBPS = 9500
	revision, created, err = ApplyOpsAgencyPolicy(app.db, agency.ID, policy, overrides, nil, "ops-p1")
	require.NoError(t, err)
	assert.False(t, created)
	assert.EqualValues(t, 2, revision, "replay returns original receipt without reverting new prices")
	row = model.AgencyCustomerSalesOverride{}
	require.NoError(t, app.db.Where("agency_id = ? AND user_id = ?", agency.ID, 42).First(&row).Error)
	assert.Equal(t, 10000, row.SalesBPS)
	overrides[0].UserID = 43
	_, _, err = ApplyOpsAgencyPolicy(app.db, agency.ID, policy, overrides, nil, "ops-outside")
	require.ErrorContains(t, err, "outside")
	_, _, err = ApplyOpsAgencyPolicy(app.db, agency.ID, policy, overrides, nil, "ops-p1")
	require.ErrorContains(t, err, "identity conflict")
	snapshot, err := ReadOpsPriceSnapshot(app.db, agency.ID)
	require.NoError(t, err)
	overrides[0].UserID = 42
	_, _, err = ApplyOpsAgencyPolicyAtSnapshot(app.db, agency.ID, policy, overrides, nil, "ops-stale", strings.Repeat("0", 64))
	require.ErrorIs(t, err, agencycontract.ErrPolicyRevision)
	// Customer-only edits do not bump agency.price_revision, but must still
	// invalidate the source fingerprint before an Ops edit can be applied.
	require.NoError(t, app.db.Model(&model.AgencyCustomerSalesOverride{}).Where("agency_id = ?", agency.ID).Update("sales_bps", 11000).Error)
	_, _, err = ApplyOpsAgencyPolicyAtSnapshot(app.db, agency.ID, policy, overrides, nil, "ops-stale-customer", snapshot.Fingerprint)
	require.ErrorIs(t, err, agencycontract.ErrPolicyRevision)
	snapshot, err = ReadOpsPriceSnapshot(app.db, agency.ID)
	require.NoError(t, err)
	revision, created, err = ApplyOpsAgencyPolicyAtSnapshot(app.db, agency.ID, policy, overrides, nil, "ops-cas-publish", snapshot.Fingerprint)
	require.NoError(t, err)
	assert.True(t, created)
	assert.EqualValues(t, 4, revision)
	revision, created, err = ApplyOpsAgencyPolicyAtSnapshot(app.db, agency.ID, policy, overrides, nil, "ops-cas-publish", snapshot.Fingerprint)
	require.NoError(t, err)
	assert.False(t, created)
	assert.EqualValues(t, 4, revision)
	// A legacy raw root cost must round-trip when current platform pricing
	// overlays a different effective cost. Real attempts to change it still fail.
	seedConfirmedPlatformPricing(t, app, agencycontract.PlatformModelPrice{
		OriginModelName: "bridge-confirmed", PlatformCostBPS: 6000, AgencyCostBPS: 8000, DefaultSalesBPS: 10000})
	snapshot, err = ReadOpsPriceSnapshot(app.db, agency.ID)
	require.NoError(t, err)
	revision, created, err = ApplyOpsAgencyPolicyAtSnapshot(app.db, agency.ID, snapshot.RawPolicy, overrides, nil, "ops-legacy-root-cost", snapshot.Fingerprint)
	require.NoError(t, err)
	assert.True(t, created)
	assert.EqualValues(t, 5, revision)
	snapshot, err = ReadOpsPriceSnapshot(app.db, agency.ID)
	require.NoError(t, err)
	cost := 7900
	snapshot.RawPolicy.ModelOverrides = append([]agencycontract.ModelOverride(nil), snapshot.RawPolicy.ModelOverrides...)
	for i := range snapshot.RawPolicy.ModelOverrides {
		if snapshot.RawPolicy.ModelOverrides[i].OriginModelName == "bridge-confirmed" {
			snapshot.RawPolicy.ModelOverrides[i].SettlementBPS = &cost
		}
	}
	_, _, err = ApplyOpsAgencyPolicyAtSnapshot(app.db, agency.ID, snapshot.RawPolicy, overrides, nil, "ops-illegal-root-cost", snapshot.Fingerprint)
	require.ErrorContains(t, err, "cost conflicts")
	runOpsDirectorySnapshotAndReplay(t, app)
	runOpsPayoutSnapshotAndReplay(t, app)
	runOpsCustomerProvision(t, app)
	runOpsDistributorProvision(t, app)
	runOpsCredentials(t, app)
	runOpsFinanceCommands(t, app)
}

func runOpsFinanceCommands(t *testing.T, app *App) {
	t.Helper()
	t.Setenv("AGENCY_PAYOUT_KEY", strings.Repeat("12", 32))
	t.Setenv("AGENCY_PAYOUT_KEY_FILE", "")
	root := model.User{Username: "ops-finance-root", Password: "fixture-not-a-login", Role: common.RoleRootUser, Status: common.UserStatusEnabled}
	require.NoError(t, app.db.Create(&root).Error)
	agency, _, err := app.CreateAgency(1, "Finance bridge", "finance-bridge", agencycontract.Policy{DefaultSettlementBPS: 7500, DefaultSalesBPS: 10000, SalesCapBPS: 30000})
	require.NoError(t, err)
	snapshots, err := ReadOpsPayoutSnapshots(app.db, []int64{agency.ID})
	require.NoError(t, err)
	account, err := ApplyOpsPayout(app.db, agency.ID, OpsPayoutAccount{AccountType: "bank", AccountName: "Finance Fixture", AccountNo: "622200001234", BankName: "Fixture Bank"}, "active", snapshots[0].Fingerprint, "finance-payout-fixture")
	require.NoError(t, err)
	balance := model.AgencyCommissionBalance{AgencyID: agency.ID, CurrencyCode: "CNY", EarnedMicros: 100000000, AvailableMicros: 100000000, Version: 1}
	require.NoError(t, app.db.Create(&balance).Error)
	command := OpsWithdrawalCommand{RootID: int64(root.Id), AgencyID: agency.ID, AccountID: account.AccountID, AccountVersion: account.Version, AmountMicros: 10000000, Currency: "CNY", CommandID: "ops-finance-withdrawal"}
	config := Config{WithdrawalsEnabled: true}
	first, err := ApplyOpsWithdrawal(app.db, command, config)
	require.NoError(t, err)
	assert.Equal(t, "submitted", first["status"])
	replay, err := ApplyOpsWithdrawal(app.db, command, config)
	require.NoError(t, err)
	assert.Equal(t, fmt.Sprint(first["id"]), fmt.Sprint(replay["id"]))
	require.NoError(t, app.db.Where("agency_id = ? AND currency_code = ?", agency.ID, "CNY").First(&balance).Error)
	assert.EqualValues(t, 10000000, balance.LockedMicros)
	assert.EqualValues(t, 90000000, balance.AvailableMicros)
	assert.EqualValues(t, 2, balance.Version)
	var count int64
	require.NoError(t, app.db.Model(&model.AgencyWithdrawal{}).Where("agency_id = ?", agency.ID).Count(&count).Error)
	assert.EqualValues(t, 1, count, "replaying must never freeze twice")
	for name, alter := range map[string]func(*OpsWithdrawalCommand){
		"stale account":     func(c *OpsWithdrawalCommand) { c.AccountVersion++ },
		"wrong account":     func(c *OpsWithdrawalCommand) { c.AccountID = 99999999 },
		"invalid authority": func(c *OpsWithdrawalCommand) { c.RootID = 0 },
		"insufficient":      func(c *OpsWithdrawalCommand) { c.AmountMicros = 100000000 },
		"fractional fen":    func(c *OpsWithdrawalCommand) { c.AmountMicros = 10000001 },
	} {
		t.Run(name, func(t *testing.T) {
			candidate := command
			candidate.CommandID += name
			alter(&candidate)
			_, err := ApplyOpsWithdrawal(app.db, candidate, config)
			require.Error(t, err)
		})
	}
	conflict := command
	conflict.AmountMicros += 10000
	_, err = ApplyOpsWithdrawal(app.db, conflict, config)
	require.ErrorContains(t, err, "identity conflict")
	_, err = ApplyOpsWithdrawal(app.db, command, Config{})
	require.Error(t, err)
	require.NoError(t, app.db.Model(&model.AgencyOpsWriterState{}).Where("id = ?", 1).Update("mode", model.AgencyWriterDraining).Error)
	_, err = ApplyOpsWithdrawal(app.db, command, config)
	require.ErrorContains(t, err, "writer inactive")
	require.NoError(t, app.db.Model(&model.AgencyOpsWriterState{}).Where("id = ?", 1).Update("mode", model.AgencyWriterSourcePrimary).Error)
	issue := model.AgencyReconciliationIssue{ObjectType: "commission_balance", ObjectID: fmt.Sprintf("%d:CNY", agency.ID), Status: "open", EvidenceHash: "prior", CreatedAtMS: time.Now().UnixMilli()}
	require.NoError(t, app.db.Create(&issue).Error)
	evidence, err := ReadOpsReconciliation(app.db, int64(root.Id), issue.ID, 0)
	require.NoError(t, err)
	assert.NotEmpty(t, evidence["verification"].(reconciliationVerification).EvidenceHash)
	listing, err := ReadOpsReconciliation(app.db, int64(root.Id), 0, 0)
	require.NoError(t, err)
	assert.NotEmpty(t, listing["items"])
	_, err = ReadOpsReconciliation(app.db, 0, 0, 0)
	require.Error(t, err)
	require.NoError(t, app.db.First(&issue, issue.ID).Error)
	assert.Equal(t, "open", issue.Status, "reading evidence cannot close an issue")
}

func runOpsCredentials(t *testing.T, app *App) {
	t.Helper()
	agency, _, err := app.CreateAgency(1, "Credential sync", "credential-sync-owner", agencycontract.Policy{DefaultSettlementBPS: 7500, DefaultSalesBPS: 10000, SalesCapBPS: 30000})
	require.NoError(t, err)
	var operator model.AgencyOperatorAccount
	require.NoError(t, app.db.Where("agency_id = ?", agency.ID).First(&operator).Error)
	root := model.User{Username: "credential-root", AffCode: "ops-credential-root", Password: "unused", Role: common.RoleRootUser, Status: common.UserStatusEnabled}
	require.NoError(t, app.db.Create(&root).Error)
	session := model.AgencySession{ActorType: ActorTypeOperator, ActorID: operator.ID, TokenHash: "credential-session", CSRFHash: "unused", AuthVersion: operator.AuthVersion}
	require.NoError(t, app.db.Create(&session).Error)
	t.Setenv("ACCOUNT_PASSWORD_HASH_ALGORITHM", "argon2id")
	hash, err := common.HashAccountPassword("new-portable-password-2026")
	require.NoError(t, err)
	input := OpsCredentialChange{OperatorID: operator.ID, RootID: int64(root.Id), ExpectedVersion: operator.AuthVersion,
		ExpectedHash: fmt.Sprintf("%x", sha256.Sum256([]byte(operator.PasswordHash))), PasswordHash: hash, CommandID: "ops-credential-change"}
	bad := input
	bad.RootID = int64(root.Id) + 100000
	_, err = ApplyOpsCredential(app.db, bad)
	require.Error(t, err)
	bad = input
	bad.ExpectedVersion++
	_, err = ApplyOpsCredential(app.db, bad)
	require.ErrorContains(t, err, "revision conflict")
	bad = input
	bad.PasswordHash = "plaintext"
	_, err = ApplyOpsCredential(app.db, bad)
	require.Error(t, err)
	result, err := ApplyOpsCredential(app.db, input)
	require.NoError(t, err)
	assert.Equal(t, operator.AuthVersion+1, result.AuthVersion)
	require.NoError(t, app.db.First(&operator, operator.ID).Error)
	assert.True(t, common.ValidatePasswordAndHash("new-portable-password-2026", operator.PasswordHash))
	assert.False(t, operator.MustChangePassword)
	require.NoError(t, app.db.First(&session, session.ID).Error)
	assert.NotNil(t, session.RevokedAt)
	// A later source change cannot be undone by an old retry.
	require.NoError(t, app.db.Model(&operator).Updates(map[string]any{"password_hash": "newer-remote-hash", "auth_version": result.AuthVersion + 1}).Error)
	replay, err := ApplyOpsCredential(app.db, input)
	require.NoError(t, err)
	assert.Equal(t, result, replay)
	require.NoError(t, app.db.First(&operator, operator.ID).Error)
	assert.Equal(t, "newer-remote-hash", operator.PasswordHash)
	bad = input
	bad.MustChange = true
	_, err = ApplyOpsCredential(app.db, bad)
	require.ErrorContains(t, err, "identity conflict")
	var receipt model.AgencyIdempotencyRecord
	require.NoError(t, app.db.Where("action = ? AND resource_id = ?", "credential.apply", strconv.FormatInt(operator.ID, 10)).First(&receipt).Error)
	assert.NotContains(t, receipt.ResponseJSON, hash)
	assert.NotContains(t, receipt.ResponseJSON, "new-portable-password-2026")
}

func runOpsDistributorProvision(t *testing.T, app *App) {
	t.Helper()
	root := model.User{Username: "distributor-root", AffCode: "ops-distributor-root", Password: "unused", Role: common.RoleRootUser, Status: common.UserStatusEnabled}
	require.NoError(t, app.db.Create(&root).Error)
	t.Setenv("ACCOUNT_PASSWORD_HASH_ALGORITHM", "argon2id")
	hash, err := common.HashAccountPassword("portable-password-2026")
	require.NoError(t, err)
	input := OpsDistributorProvision{Name: "OPS distributor", Username: "ops-distributor-owner", PasswordHash: hash,
		MustChangePassword: true, RootID: int64(root.Id), CommandID: "ops-distributor-first"}
	first, err := ApplyOpsDistributorProvision(app.db, input, app.config)
	require.NoError(t, err)
	assert.Equal(t, input.Name, first.Directory.Name)
	assert.Len(t, first.Directory.InviteCode, 10)
	var account model.AgencyOperatorAccount
	require.NoError(t, app.db.First(&account, first.OperatorID).Error)
	assert.True(t, common.ValidatePasswordAndHash("portable-password-2026", account.PasswordHash))
	assert.True(t, account.MustChangePassword)
	replay, err := ApplyOpsDistributorProvision(app.db, input, app.config)
	require.NoError(t, err)
	assert.Equal(t, first, replay)
	changed := input
	changed.Name = "Conflicting retry"
	_, err = ApplyOpsDistributorProvision(app.db, changed, app.config)
	require.ErrorContains(t, err, "identity conflict")
	changed = input
	changed.CommandID = "ops-distributor-other-command"
	_, err = ApplyOpsDistributorProvision(app.db, changed, app.config)
	require.Error(t, err, "a second command must not create the same account")
	var count int64
	require.NoError(t, app.db.Model(&model.Agency{}).Where("display_name = ?", input.Name).Count(&count).Error)
	assert.EqualValues(t, 1, count, "failed operator creation rolls back the agency and prices")
	for _, bad := range []OpsDistributorProvision{
		{Name: "Bad hash", Username: "bad-hash", PasswordHash: "plaintext", RootID: int64(root.Id), CommandID: "ops-distributor-bad-hash"},
		{Name: "No root", Username: "no-root", PasswordHash: hash, RootID: int64(root.Id) + 100000, CommandID: "ops-distributor-no-root"},
	} {
		_, err = ApplyOpsDistributorProvision(app.db, bad, app.config)
		require.Error(t, err)
	}
	price, err := ReadOpsPriceSnapshot(app.db, first.Directory.AgencyID)
	require.NoError(t, err)
	assert.EqualValues(t, 1, price.RawPolicy.Revision)
	var receipt model.AgencyIdempotencyRecord
	require.NoError(t, app.db.Where("action = ? AND resource_id = ?", "distributor.provision", strconv.FormatInt(first.Directory.AgencyID, 10)).First(&receipt).Error)
	assert.NotContains(t, receipt.ResponseJSON, hash)
	assert.NotContains(t, receipt.ResponseJSON, "portable-password-2026")
	child := input
	child.Name, child.Username, child.CommandID = "OPS child distributor", "ops-child-owner", "ops-distributor-child"
	child.ParentID = &first.Directory.AgencyID
	createdChild, err := ApplyOpsDistributorProvision(app.db, child, app.config)
	require.NoError(t, err)
	assert.Equal(t, child.ParentID, createdChild.Directory.ParentID)
	assert.Equal(t, 2, createdChild.Directory.Depth)
	require.NoError(t, app.db.Model(&model.Agency{}).Where("id = ?", first.Directory.AgencyID).Update("status", AgencyStatusDisabled).Error)
	child.Username, child.CommandID = "ops-disabled-parent-child", "ops-distributor-disabled-parent"
	_, err = ApplyOpsDistributorProvision(app.db, child, app.config)
	require.Error(t, err, "a disabled parent must never receive a new child")
}

func runOpsCustomerProvision(t *testing.T, app *App) {
	t.Helper()
	t.Setenv("AGENCY_ONBOARDING_ENABLED", "true")
	policy := agencycontract.Policy{DefaultSettlementBPS: 7500, DefaultChildCostBPS: 9000, DefaultSalesBPS: 9000, MinSpreadBPS: 500, SalesCapBPS: 30000}
	agency, _, err := app.CreateAgency(1, "Provision target", "provision-target", policy)
	require.NoError(t, err)
	root := model.User{Username: "provision-root", AffCode: "ops-root", Password: "unused", Role: common.RoleRootUser, Status: common.UserStatusEnabled}
	require.NoError(t, app.db.Create(&root).Error)
	user := model.User{Username: "provision-customer", AffCode: "ops-customer", Password: "unused", Role: common.RoleCommonUser, Status: common.UserStatusEnabled, Quota: 42, BillingMode: "legacy"}
	require.NoError(t, app.db.Create(&user).Error)
	_, err = ApplyOpsCustomerProvision(app.db, int64(user.Id), agency.ID, int64(user.Id), "ops-provision-denied")
	require.ErrorContains(t, err, "root is inactive")
	task := model.Task{TaskID: "ops-provision-drain", UserId: user.Id, Status: model.TaskStatusSubmitted}
	require.NoError(t, app.db.Create(&task).Error)
	first, err := ApplyOpsCustomerProvision(app.db, int64(user.Id), agency.ID, int64(root.Id), "ops-provision-first")
	require.NoError(t, err)
	assert.Equal(t, provisioningBlocked, first.Status)
	var count int64
	require.NoError(t, app.db.Model(&model.AgencyActiveUserBinding{}).Where("user_id = ?", user.Id).Count(&count).Error)
	assert.Zero(t, count, "no early binding while a task is in flight")
	require.NoError(t, app.db.Model(&task).Update("status", model.TaskStatusSuccess).Error)
	completed, err := ApplyOpsCustomerProvision(app.db, int64(user.Id), agency.ID, int64(root.Id), "ops-provision-first")
	require.NoError(t, err)
	assert.Equal(t, first.JobID, completed.JobID)
	assert.Equal(t, provisioningCompleted, completed.Status)
	replay, err := ApplyOpsCustomerProvision(app.db, int64(user.Id), agency.ID, int64(root.Id), "ops-provision-first")
	require.NoError(t, err)
	assert.Equal(t, completed, replay)
	_, err = ApplyOpsCustomerProvision(app.db, int64(user.Id)+1, agency.ID, int64(root.Id), "ops-provision-first")
	require.ErrorContains(t, err, "identity conflict")
	var balance model.AgencyFundingAccount
	require.NoError(t, app.db.Where("user_id = ?", user.Id).First(&balance).Error)
	assert.EqualValues(t, 42, balance.NonpaidAvailable)
	assert.Zero(t, balance.PaidAvailable, "existing quota must not become paid funding")
}

func runOpsPayoutSnapshotAndReplay(t *testing.T, app *App) {
	t.Helper()
	t.Setenv("AGENCY_PAYOUT_KEY", strings.Repeat("12", 32))
	t.Setenv("AGENCY_PAYOUT_KEY_FILE", "")
	policy := agencycontract.Policy{DefaultSettlementBPS: 7500, DefaultChildCostBPS: 9000, DefaultSalesBPS: 9000, MinSpreadBPS: 500, SalesCapBPS: 30000}
	agency, _, err := app.CreateAgency(1, "Payout sync", "payout-sync", policy)
	require.NoError(t, err)
	items, err := ReadOpsPayoutSnapshots(app.db, []int64{agency.ID})
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, "absent", items[0].Status)
	account := OpsPayoutAccount{AccountType: "bank", AccountName: "Northwind Ltd", AccountNo: "6222000012345678", BankName: "Example Bank"}
	first, err := ApplyOpsPayout(app.db, agency.ID, account, "active", items[0].Fingerprint, "ops-payout-create")
	require.NoError(t, err)
	assert.EqualValues(t, 1, first.Version)
	assert.NotContains(t, first.Ciphertext, account.AccountNo)
	replay, err := ApplyOpsPayout(app.db, agency.ID, account, "active", items[0].Fingerprint, "ops-payout-create")
	require.NoError(t, err)
	assert.Equal(t, first, replay)
	_, err = ApplyOpsPayout(app.db, agency.ID, account, "active", items[0].Fingerprint, "ops-payout-stale")
	require.ErrorContains(t, err, "revision conflict")
	account.AccountNo = "6222000098765432"
	_, err = ApplyOpsPayout(app.db, agency.ID, account, "active", items[0].Fingerprint, "ops-payout-create")
	require.ErrorContains(t, err, "identity conflict")
	second, err := ApplyOpsPayout(app.db, agency.ID, account, "active", first.Fingerprint, "ops-payout-replace")
	require.NoError(t, err)
	assert.EqualValues(t, 2, second.Version)
	plain, _, err := decryptPayoutAccount(second.Ciphertext, agency.ID, second.Version)
	require.NoError(t, err)
	assert.Equal(t, account.AccountNo, plain.AccountNo)
	var old model.AgencyWithdrawalAccount
	require.NoError(t, app.db.First(&old, first.AccountID).Error)
	assert.Equal(t, "superseded", old.Status)
	assert.Equal(t, first.Ciphertext, old.Ciphertext, "historical recipient is immutable")
	disabled, err := ApplyOpsPayout(app.db, agency.ID, OpsPayoutAccount{}, "disabled", second.Fingerprint, "ops-payout-disable")
	require.NoError(t, err)
	assert.Equal(t, "disabled", disabled.Status)
	assert.Equal(t, second.AccountID, disabled.AccountID)
	assert.Equal(t, second.Ciphertext, disabled.Ciphertext)
	_, err = ReadOpsPayoutSnapshots(app.db, []int64{agency.ID, agency.ID})
	require.Error(t, err)
	var audits []model.AgencyAuditLog
	require.NoError(t, app.db.Where("action = ?", "withdrawal_account.tokenops").Find(&audits).Error)
	for _, row := range audits {
		assert.NotContains(t, row.AfterJSON, account.AccountNo)
		assert.NotContains(t, row.AfterJSON, account.AccountName)
	}
	var receipts []model.AgencyIdempotencyRecord
	require.NoError(t, app.db.Where("action = ?", "payout.apply").Find(&receipts).Error)
	for _, row := range receipts {
		assert.NotContains(t, row.ResponseJSON, account.AccountNo)
		assert.NotContains(t, row.ResponseJSON, account.AccountName)
	}
}

func runOpsDirectorySnapshotAndReplay(t *testing.T, app *App) {
	t.Helper()
	policy := agencycontract.Policy{DefaultSettlementBPS: 7500, DefaultChildCostBPS: 9000,
		DefaultSalesBPS: 9000, MinSpreadBPS: 500, SalesCapBPS: 30000}
	root, _, err := app.CreateAgency(1, "Directory root", "directory-root", policy)
	require.NoError(t, err)
	child, _, err := app.CreateAgency(1, "Directory child", "directory-child", policy)
	require.NoError(t, err)
	require.NoError(t, app.db.Model(&child).Updates(map[string]any{"parent_agency_id": root.ID, "depth": 2}).Error)
	items, err := ReadOpsDirectorySnapshots(app.db, []int64{root.ID, child.ID})
	require.NoError(t, err)
	require.Len(t, items, 2)
	before := items[0]
	after, err := ApplyOpsDirectory(app.db, root.ID, "Directory renamed", AgencyStatusActive, before.Fingerprint, "ops-directory-first")
	require.NoError(t, err)
	assert.Equal(t, "Directory renamed", after.Name)
	assert.Equal(t, before.InviteCode, after.InviteCode)
	replay, err := ApplyOpsDirectory(app.db, root.ID, "Directory renamed", AgencyStatusActive, before.Fingerprint, "ops-directory-first")
	require.NoError(t, err)
	assert.Equal(t, after, replay)
	_, err = ApplyOpsDirectory(app.db, root.ID, "Lost update", AgencyStatusActive, before.Fingerprint, "ops-directory-stale")
	require.ErrorContains(t, err, "revision conflict")
	_, err = ApplyOpsDirectory(app.db, root.ID, "Changed payload", AgencyStatusActive, before.Fingerprint, "ops-directory-first")
	require.ErrorContains(t, err, "identity conflict")
	require.NoError(t, app.db.Create(&model.AgencySession{AgencyID: &child.ID, TokenHash: "directory-session", ActorType: ActorTypeOperator,
		ActorID: 1, ExpiresAt: time.Now().Unix() + 3600}).Error)
	disabled, err := ApplyOpsDirectory(app.db, root.ID, after.Name, AgencyStatusDisabled, after.Fingerprint, "ops-directory-disabled")
	require.NoError(t, err)
	assert.Equal(t, AgencyStatusDisabled, disabled.Status)
	items, err = ReadOpsDirectorySnapshots(app.db, []int64{child.ID})
	require.NoError(t, err)
	assert.Equal(t, AgencyStatusDisabled, items[0].Status)
	_, err = ApplyOpsDirectory(app.db, child.ID, child.DisplayName, AgencyStatusActive, items[0].Fingerprint, "ops-directory-parent-disabled")
	require.ErrorContains(t, err, "parent is disabled")
	var session model.AgencySession
	require.NoError(t, app.db.Where("token_hash = ?", "directory-session").First(&session).Error)
	assert.NotNil(t, session.RevokedAt)
	// The same transfer function is used by the normal Hub UI and Ops bridge.
	userID := int64(987654)
	binding := model.AgencyUserBinding{UserID: userID, AgencyID: root.ID, Revision: 1, EffectiveAtMS: 1000}
	require.NoError(t, app.db.Create(&binding).Error)
	require.NoError(t, app.db.Create(&model.AgencyActiveUserBinding{UserID: userID, AgencyID: root.ID,
		BindingID: binding.ID, Revision: 1}).Error)
	require.NoError(t, app.db.Create(&model.AgencyFundingAccount{UserID: userID, PaidAvailable: 42, MoneySeq: 7, Version: 8}).Error)
	target, _, err := app.CreateAgency(1, "Customer target", "directory-target", policy)
	require.NoError(t, err)
	transferred, err := ApplyOpsCustomerTransfer(app.db, userID, target.ID, 1, "ops-customer-transfer")
	require.NoError(t, err)
	assert.Equal(t, target.ID, transferred.AgencyID)
	assert.EqualValues(t, 2, transferred.Revision)
	replayed, err := ApplyOpsCustomerTransfer(app.db, userID, target.ID, 1, "ops-customer-transfer")
	require.NoError(t, err)
	assert.Equal(t, transferred, replayed)
	_, err = ApplyOpsCustomerTransfer(app.db, userID, target.ID, 1, "ops-customer-stale")
	require.ErrorContains(t, err, "revision conflict")
	bindings, err := ReadOpsCustomerBindings(app.db, userID-1, 5)
	require.NoError(t, err)
	require.Len(t, bindings, 1)
	assert.Equal(t, target.ID, bindings[0].AgencyID)
	var money model.AgencyFundingAccount
	require.NoError(t, app.db.Where("user_id = ?", userID).First(&money).Error)
	assert.EqualValues(t, 42, money.PaidAvailable)
	assert.EqualValues(t, 7, money.MoneySeq)
	require.NoError(t, app.db.First(&binding, binding.ID).Error)
	assert.NotNil(t, binding.EndedAtMS)
	assert.Equal(t, root.ID, binding.AgencyID)
}

func TestCreateAgencyAndInvitePreview(t *testing.T) {
	app := newAgencyTestApp(t)
	require.NoError(t, app.db.AutoMigrate(&model.User{}, &model.Task{}))
	policy := agencycontract.Policy{DefaultSettlementBPS: 7500, DefaultSalesBPS: 9000, MinSpreadBPS: 500, SalesCapBPS: 30000}
	agency, password, err := app.CreateAgency(1, "测试代理商", "agency_test", policy)
	require.NoError(t, err)
	require.NotEmpty(t, password)
	require.NotEmpty(t, agency.InviteCode)

	recorder := httptest.NewRecorder()
	request := httptest.NewRequest("GET", "/agency/api/v1/public/invitations/"+agency.InviteCode, nil)
	app.Router().ServeHTTP(recorder, request)
	require.Equal(t, 200, recorder.Code)
	require.Contains(t, recorder.Body.String(), "测试代理商")
	require.NotContains(t, recorder.Body.String(), "invite_url")
	require.NotContains(t, recorder.Body.String(), "invite_qr_url")
}

func TestRootActingAgencyCanReadDirectChildPricing(t *testing.T) {
	app := newAgencyTestApp(t)
	require.NoError(t, app.db.AutoMigrate(&model.Channel{}, &model.Ability{}))
	policy := agencycontract.Policy{DefaultSettlementBPS: 7500, DefaultChildCostBPS: 8000, DefaultSalesBPS: 9000, MinSpreadBPS: 500, SalesCapBPS: 30000}
	parent, _, err := app.CreateAgency(1, "代管父代理商", "acting-parent", policy)
	require.NoError(t, err)
	child, _, err := app.CreateAgency(1, "直属下级", "acting-child", policy)
	require.NoError(t, err)
	require.NoError(t, app.db.Model(&model.Agency{}).Where("id = ?", child.ID).Updates(map[string]any{"parent_agency_id": parent.ID, "depth": 2}).Error)
	rootID := int64(9)
	identity := &Identity{ActorType: ActorTypeRoot, ActorID: rootID, AgencyID: &parent.ID}
	loaded, loadedPolicy, err := app.directChild(identity, child.ID)
	require.NoError(t, err)
	require.Equal(t, child.ID, loaded.ID)
	require.Equal(t, policy.DefaultSalesBPS, loadedPolicy.DefaultSalesBPS)
	_, _, err = app.directChild(identity, parent.ID)
	require.Error(t, err)

	channel := model.Channel{Name: "private-upstream-name", Type: 1, Key: "unused", Status: common.ChannelStatusEnabled}
	require.NoError(t, app.db.Create(&channel).Error)
	require.NoError(t, app.db.Create(&model.Ability{Group: "default", Model: "glm-5.3", ChannelId: channel.Id, Enabled: true}).Error)
	seedConfirmedPlatformPricing(t, app, agencycontract.PlatformModelPrice{OriginModelName: "glm-5.3", ChannelCosts: []agencycontract.PlatformChannelCost{{ChannelID: channel.Id, PlatformCostBPS: 7000}}, AgencyCostBPS: 7500, DefaultSalesBPS: 9000})
	recorder := httptest.NewRecorder()
	context, _ := gin.CreateTestContext(recorder)
	context.Request = httptest.NewRequest(http.MethodGet, "/agency/api/v1/children/"+strconv.FormatInt(child.ID, 10)+"/pricing", nil)
	context.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(child.ID, 10)}}
	context.Set("agency_identity", identity)
	app.getChildPricing(context)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	require.Contains(t, recorder.Body.String(), `"agency_cost_bps":7500`)
	require.NotContains(t, recorder.Body.String(), `"channels"`)
	require.NotContains(t, recorder.Body.String(), "private-upstream-name")
}

func TestRootActingAuditIsScopedToAgency(t *testing.T) {
	app := newAgencyTestApp(t)
	first, _, err := app.CreateAgency(1, "审计范围一", "audit-scope-one", agencycontract.Policy{DefaultSettlementBPS: 7500, DefaultSalesBPS: 9000, MinSpreadBPS: 500, SalesCapBPS: 30000})
	require.NoError(t, err)
	second, _, err := app.CreateAgency(1, "审计范围二", "audit-scope-two", agencycontract.Policy{DefaultSettlementBPS: 7500, DefaultSalesBPS: 9000, MinSpreadBPS: 500, SalesCapBPS: 30000})
	require.NoError(t, err)
	root := &Identity{ActorType: ActorTypeRoot, ActorID: 1, AgencyID: &first.ID}
	require.NoError(t, app.db.Create(&model.AgencyAuditLog{EventID: "acting-audit", ActorType: ActorTypeRoot, ActorID: 1, ActingAgencyID: &first.ID, Action: "test", ObjectType: "agency", ObjectID: stringID(first.ID), CreatedAtMS: 2}).Error)
	require.NoError(t, app.db.Create(&model.AgencyAuditLog{EventID: "other-audit", ActorType: ActorTypeRoot, ActorID: 1, ActingAgencyID: &second.ID, Action: "test", ObjectType: "agency", ObjectID: stringID(second.ID), CreatedAtMS: 1}).Error)
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/agency/api/v1/root/audit?page_size=20", nil)
	ctx.Set("agency_identity", root)
	app.listAudit(ctx)
	require.Equal(t, http.StatusOK, ctx.Writer.Status())
	require.Contains(t, recorder.Body.String(), "acting-audit")
	require.NotContains(t, recorder.Body.String(), "other-audit")
}

func TestRootCustomerListIsCrossAgencyScopedAndCursorBound(t *testing.T) {
	app := newAgencyTestApp(t)
	require.NoError(t, app.db.AutoMigrate(&model.User{}, &model.UserSession{}))
	root := model.User{Username: "root-customers", Password: "password", Role: common.RoleRootUser, Status: common.UserStatusEnabled, AuthVersion: 1}
	require.NoError(t, app.db.Create(&root).Error)
	source := model.UserSession{SID: "root-customers-session", UserID: root.Id, Version: 1, UserAuthVersion: 1, Status: model.UserSessionStatusActive, RefreshHash: "root-customers-refresh", LoginMethod: "password", LastActiveAt: 1, ExpiresAt: 4102444800}
	require.NoError(t, app.db.Create(&source).Error)
	token, csrf, err := app.CreateRootSession(int64(root.Id), source.SID, source.Version)
	require.NoError(t, err)
	policy := agencycontract.Policy{DefaultSettlementBPS: 7500, DefaultSalesBPS: 9000, MinSpreadBPS: 500, SalesCapBPS: 30000}
	firstAgency, _, err := app.CreateAgency(int64(root.Id), "Root list A", "root-list-a", policy)
	require.NoError(t, err)
	secondAgency, _, err := app.CreateAgency(int64(root.Id), "Root list B", "root-list-b", policy)
	require.NoError(t, err)
	users := []model.User{{Username: "root-customer-a", Password: "password", Status: common.UserStatusEnabled, AffCode: "root-list-a"}, {Username: "root-customer-b", Password: "password", Status: common.UserStatusEnabled, AffCode: "root-list-b"}}
	for i := range users {
		require.NoError(t, app.db.Create(&users[i]).Error)
	}
	now := time.Now().UnixMilli()
	for index, user := range users {
		agencyID := firstAgency.ID
		if index == 1 {
			agencyID = secondAgency.ID
		}
		binding := model.AgencyUserBinding{UserID: int64(user.Id), AgencyID: agencyID, Revision: 1, InviteSnapshot: "ROOTLIST", CreatedSource: "test", EffectiveAtMS: now, CreatedAt: now / 1000}
		require.NoError(t, app.db.Create(&binding).Error)
		require.NoError(t, app.db.Create(&model.AgencyActiveUserBinding{UserID: int64(user.Id), BindingID: binding.ID, Revision: 1, AgencyID: agencyID, UpdatedAt: now / 1000}).Error)
	}
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/agency/api/v1/root/customers?page_size=1", nil)
	request.AddCookie(&http.Cookie{Name: app.config.CookieName, Value: token})
	app.Router().ServeHTTP(recorder, request)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	var first struct {
		Data struct {
			Items []struct {
				AgencyID string `json:"agency_id"`
			} `json:"items"`
			Meta struct {
				NextCursor string `json:"next_cursor"`
			} `json:"meta"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &first))
	require.Len(t, first.Data.Items, 1)
	require.NotEmpty(t, first.Data.Meta.NextCursor)
	require.NotEmpty(t, first.Data.Items[0].AgencyID)

	second := httptest.NewRecorder()
	secondRequest := httptest.NewRequest(http.MethodGet, "/agency/api/v1/root/customers?page_size=1&cursor="+url.QueryEscape(first.Data.Meta.NextCursor), nil)
	secondRequest.AddCookie(&http.Cookie{Name: app.config.CookieName, Value: token})
	app.Router().ServeHTTP(second, secondRequest)
	require.Equal(t, http.StatusOK, second.Code, second.Body.String())

	forged := httptest.NewRecorder()
	forgedRequest := httptest.NewRequest(http.MethodGet, "/agency/api/v1/root/customers?page_size=1&cursor="+url.QueryEscape(first.Data.Meta.NextCursor)+"&status=changed", nil)
	forgedRequest.AddCookie(&http.Cookie{Name: app.config.CookieName, Value: token})
	app.Router().ServeHTTP(forged, forgedRequest)
	require.Equal(t, http.StatusBadRequest, forged.Code, forged.Body.String())
	_ = csrf
}

func TestRootCreateAgencyReturnsInviteLinkAndQR(t *testing.T) {
	app := newAgencyTestApp(t)
	t.Setenv("AGENCY_HUB_DELIVERY_KEY", "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA")
	require.NoError(t, app.db.AutoMigrate(&model.User{}, &model.UserSession{}, &model.Task{}))
	root := model.User{Username: "root-create-agency", Password: "password", Role: common.RoleRootUser, Status: common.UserStatusEnabled, AuthVersion: 1}
	require.NoError(t, app.db.Create(&root).Error)
	source := model.UserSession{SID: "root-create-agency-session", UserID: root.Id, Version: 1, UserAuthVersion: 1, Status: model.UserSessionStatusActive, RefreshHash: "refresh-root-create-agency", LoginMethod: "password", LastActiveAt: 1, ExpiresAt: 4102444800}
	require.NoError(t, app.db.Create(&source).Error)
	sessionToken, csrf, err := app.CreateRootSession(int64(root.Id), source.SID, source.Version)
	require.NoError(t, err)

	body := `{"display_name":"API Agency","operator_username":"api-operator@example.test","pricing":{"default_settlement_bps":7500,"default_sales_bps":9000,"min_spread_bps":500,"sales_cap_bps":30000}}`
	bodyDigest := sha256.Sum256(normalizeIdempotencyBody([]byte(body)))
	bodyHash := hex.EncodeToString(bodyDigest[:])
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	app.ssoPublicKey = publicKey
	now := time.Now().Unix()
	proof, err := SignSSOTicket(privateKey, SSOTicketClaims{Issuer: "new-api", Audience: "agency-hub-verification", Subject: int64(root.Id), SourceSID: source.SID, SessionVersion: source.Version, JTI: "root-create-agency-proof", KeyID: "test-key", Action: "agency.create", ObjectID: "agency:new", BodyHash: bodyHash, IssuedAt: now, NotBefore: now, ExpiresAt: now + 300})
	require.NoError(t, err)
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest("POST", "/agency/api/v1/root/agencies", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-CSRF-Token", csrf)
	request.Header.Set("Idempotency-Key", "create-agency-invite-link")
	request.Header.Set("X-Agency-Verification-Proof", proof)
	request.AddCookie(&http.Cookie{Name: app.config.CookieName, Value: sessionToken})
	app.Router().ServeHTTP(recorder, request)

	require.Equal(t, 201, recorder.Code, recorder.Body.String())
	var response struct {
		Success bool `json:"success"`
		Data    struct {
			AgencyID            int64  `json:"agency_id"`
			InviteCode          string `json:"invite_code"`
			InviteURL           string `json:"invite_url"`
			InviteQRURL         string `json:"invite_qr_url"`
			DeliveryID          int64  `json:"delivery_id"`
			DeliveryOperationID string `json:"delivery_operation_id"`
			TemporaryPassword   string `json:"temporary_password"`
			Agency              struct {
				ID          int64  `json:"id"`
				InviteCode  string `json:"invite_code"`
				InviteURL   string `json:"invite_url"`
				InviteQRURL string `json:"invite_qr_url"`
			} `json:"agency"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	require.True(t, response.Success)
	require.NotZero(t, response.Data.AgencyID)
	require.NotEmpty(t, response.Data.InviteCode)
	require.NotZero(t, response.Data.DeliveryID)
	require.NotEmpty(t, response.Data.DeliveryOperationID)
	require.NotEmpty(t, response.Data.TemporaryPassword)
	require.Equal(t, response.Data.AgencyID, response.Data.Agency.ID)
	require.Equal(t, response.Data.InviteCode, response.Data.Agency.InviteCode)
	require.Equal(t, "https://gateway.example/register?invite="+response.Data.InviteCode, response.Data.InviteURL)
	require.Equal(t, response.Data.InviteURL, response.Data.Agency.InviteURL)
	require.Equal(t, "https://gateway.example/agency/api/v1/public/invitations/"+response.Data.InviteCode+"/qr", response.Data.InviteQRURL)
	require.Equal(t, response.Data.InviteQRURL, response.Data.Agency.InviteQRURL)
	var delivery model.AgencyDeliverySecret
	require.NoError(t, app.db.First(&delivery, response.Data.DeliveryID).Error)
	require.NotEmpty(t, delivery.Ciphertext)
	require.Equal(t, int64(root.Id), delivery.CreatorRootID)
	var record model.AgencyIdempotencyRecord
	require.NoError(t, app.db.Where("resource_id = ?", "create-agency-invite-link").First(&record).Error)
	require.NotContains(t, record.ResponseJSON, response.Data.TemporaryPassword)

	qrRecorder := httptest.NewRecorder()
	qrRequest := httptest.NewRequest("GET", "/agency/api/v1/public/invitations/"+response.Data.InviteCode+"/qr", nil)
	app.Router().ServeHTTP(qrRecorder, qrRequest)
	require.Equal(t, 200, qrRecorder.Code)
	require.Equal(t, "image/png", qrRecorder.Header().Get("Content-Type"))
	require.True(t, bytes.HasPrefix(qrRecorder.Body.Bytes(), []byte{0x89, 0x50, 0x4e, 0x47}))

	ackBody := `{"operation_id":"` + response.Data.DeliveryOperationID + `"}`
	ackDigest := sha256.Sum256(normalizeIdempotencyBody([]byte(ackBody)))
	ackHash := hex.EncodeToString(ackDigest[:])
	ackProof, err := SignSSOTicket(privateKey, SSOTicketClaims{Issuer: "new-api", Audience: "agency-hub-verification", Subject: int64(root.Id), SourceSID: source.SID, SessionVersion: source.Version, JTI: "root-delivery-ack-proof", KeyID: "test-key", Action: "delivery.ack", ObjectID: fmt.Sprintf("delivery:%d", response.Data.DeliveryID), BodyHash: ackHash, IssuedAt: now, NotBefore: now, ExpiresAt: now + 300})
	require.NoError(t, err)
	ackRecorder := httptest.NewRecorder()
	ackRequest := httptest.NewRequest("POST", fmt.Sprintf("/agency/api/v1/root/deliveries/%d/ack", response.Data.DeliveryID), strings.NewReader(ackBody))
	ackRequest.Header.Set("Content-Type", "application/json")
	ackRequest.Header.Set("X-CSRF-Token", csrf)
	ackRequest.Header.Set("Idempotency-Key", "ack-agency-delivery")
	ackRequest.Header.Set("X-Agency-Verification-Proof", ackProof)
	ackRequest.AddCookie(&http.Cookie{Name: app.config.CookieName, Value: sessionToken})
	app.Router().ServeHTTP(ackRecorder, ackRequest)
	require.Equal(t, 200, ackRecorder.Code, ackRecorder.Body.String())
	require.Contains(t, ackRecorder.Header().Get("Cache-Control"), "no-store")
	require.Contains(t, ackRecorder.Body.String(), response.Data.TemporaryPassword)
	require.NoError(t, app.db.First(&delivery, response.Data.DeliveryID).Error)
	require.Empty(t, delivery.Ciphertext)
	require.NotNil(t, delivery.DeliveredAt)

	// Replaying the acknowledgement is idempotent, but never re-exposes the
	// one-time secret from the durable idempotency response.
	ackReplay := httptest.NewRecorder()
	ackReplayRequest := httptest.NewRequest("POST", fmt.Sprintf("/agency/api/v1/root/deliveries/%d/ack", response.Data.DeliveryID), strings.NewReader(ackBody))
	ackReplayRequest.Header.Set("Content-Type", "application/json")
	ackReplayRequest.Header.Set("X-CSRF-Token", csrf)
	ackReplayRequest.Header.Set("Idempotency-Key", "ack-agency-delivery")
	ackReplayRequest.AddCookie(&http.Cookie{Name: app.config.CookieName, Value: sessionToken})
	app.Router().ServeHTTP(ackReplay, ackReplayRequest)
	require.Equal(t, http.StatusOK, ackReplay.Code, ackReplay.Body.String())
	require.NotContains(t, ackReplay.Body.String(), response.Data.TemporaryPassword)
	require.Contains(t, ackReplay.Body.String(), "[redacted]")
}

func TestSalesPolicyPublishPreservesRootSettlementOverrides(t *testing.T) {
	t.Run("unchanged generated values retain their source", func(t *testing.T) {
		quote, sale := 7500, 8000
		base := agencycontract.Policy{DefaultSalesBPS: 10000, ModelOverrides: []agencycontract.ModelOverride{{OriginModelName: "model-a", ChildCostBPS: &quote, ChildCostSource: agencycontract.PriceSourceDefault, SalesBPS: &sale, SalesSource: agencycontract.PriceSourceInherited}}}
		request := salesPricingRequest{DefaultSalesBPS: 10000}
		request.ModelSalesOverrides = append(request.ModelSalesOverrides, struct {
			OriginModelName string `json:"origin_model_name"`
			SalesBPS        *int   `json:"sales_bps"`
		}{"model-a", &sale})
		request.ModelChildCostOverrides = append(request.ModelChildCostOverrides, struct {
			OriginModelName string `json:"origin_model_name"`
			ChildCostBPS    *int   `json:"child_cost_bps"`
		}{"model-a", &quote})
		candidate, err := mergeSalesPolicy(base, request)
		require.NoError(t, err)
		assert.Equal(t, base, candidate)
	})
	settlement := 7000
	oldSales := 9300
	newSales := 9500
	base := agencycontract.Policy{
		DefaultSettlementBPS: 7500,
		DefaultSalesBPS:      9000,
		MinSpreadBPS:         500,
		SalesCapBPS:          30000,
		ModelOverrides: []agencycontract.ModelOverride{
			{OriginModelName: "settlement-only-model", SettlementBPS: &settlement},
			{OriginModelName: "sales-only-model", SalesBPS: &oldSales},
		},
	}
	candidate, err := mergeSalesPolicy(base, salesPricingRequest{
		DefaultSalesBPS: 9200,
		ModelSalesOverrides: []struct {
			OriginModelName string `json:"origin_model_name"`
			SalesBPS        *int   `json:"sales_bps"`
		}{
			{OriginModelName: "settlement-only-model", SalesBPS: &newSales},
		},
	})
	require.NoError(t, err)
	require.NoError(t, agencycontract.ValidatePolicy(candidate))
	require.Len(t, candidate.ModelOverrides, 2)
	require.Equal(t, "settlement-only-model", candidate.ModelOverrides[0].OriginModelName)
	require.NotNil(t, candidate.ModelOverrides[0].SettlementBPS)
	require.Equal(t, settlement, *candidate.ModelOverrides[0].SettlementBPS)
	require.NotNil(t, candidate.ModelOverrides[0].SalesBPS)
	require.Equal(t, newSales, *candidate.ModelOverrides[0].SalesBPS)
	require.Equal(t, "sales-only-model", candidate.ModelOverrides[1].OriginModelName)
	require.NotNil(t, candidate.ModelOverrides[1].SalesBPS)
	require.Equal(t, oldSales, *candidate.ModelOverrides[1].SalesBPS)
}

func TestPricingErrorsAreSafeChineseMessages(t *testing.T) {
	assert.Equal(t, "模型 deepseek-v4-flash：销售系数必须不低于代理商成本系数与最低价差之和。", pricingErrorMessage(errors.New("model deepseek-v4-flash violates minimum spread")))
	assert.Equal(t, "价格策略配置不符合要求，请检查成本顺序、销售系数、最低价差和数值范围。", pricingErrorMessage(errors.New("internal implementation detail")))
	for _, tc := range []struct {
		name, field, want string
		value             int
		model             bool
	}{
		{"default child below cost", "child", "默认下一级代理商成本系数为 0.7000，最低应为 0.7500（代理商成本 0.7000 + 最低价差 0.0500）。", 7000, false},
		{"model child below cost", "child", "模型 model-a：下一级代理商成本系数为 0.0000，最低应为 0.7500（代理商成本 0.7000 + 最低价差 0.0500）。", 0, true},
		{"default sale below cost", "sales", "默认销售系数为 0.7000，最低应为 0.7500（代理商成本 0.7000 + 最低价差 0.0500）。", 7000, false},
		{"model sale below cost", "sales", "模型 model-a：销售系数为 0.7499，最低应为 0.7500（代理商成本 0.7000 + 最低价差 0.0500）。", 7499, true},
		{"model sale exceeds cap", "sales", "模型 model-a：销售系数为 3.0001，允许范围为 0.0000 到 3.0000。", 30001, true},
		{"default child exceeds cap", "child", "默认下一级代理商成本系数为 3.0001，允许范围为 0.0000 到 3.0000。", 30001, false},
		{"model child negative", "child", "模型 model-a：下一级代理商成本系数为 -0.0001，允许范围为 0.0000 到 3.0000。", -1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy := agencycontract.Policy{DefaultSettlementBPS: 7000, DefaultSalesBPS: 7500, MinSpreadBPS: 500, SalesCapBPS: 30000}
			if tc.model {
				override := agencycontract.ModelOverride{OriginModelName: "model-a"}
				if tc.field == "child" {
					override.ChildCostBPS = &tc.value
				} else {
					override.SalesBPS = &tc.value
				}
				policy.ModelOverrides = []agencycontract.ModelOverride{override}
			} else if tc.field == "child" {
				policy.DefaultChildCostBPS = tc.value
			} else {
				policy.DefaultSalesBPS = tc.value
			}
			err := agencycontract.ValidatePolicy(policy)
			require.Error(t, err)
			assert.Equal(t, tc.want, pricingErrorMessage(fmt.Errorf("pricing validation: %w", err)))
		})
	}
	policy := agencycontract.Policy{DefaultSettlementBPS: 7000, DefaultSalesBPS: 7500, MinSpreadBPS: 500, SalesCapBPS: 30000}
	assert.NoError(t, agencycontract.ValidatePolicy(policy), "blank default child cost is optional")
	policy.DefaultChildCostBPS = 7500
	assert.NoError(t, agencycontract.ValidatePolicy(policy), "exact minimum remains valid")
}

func TestPlatformPricingPublishesLiveModelChannelMatrixAndRejectsAgencyConflict(t *testing.T) {
	client := newFinanceRootClient(t)
	require.NoError(t, client.app.db.AutoMigrate(&model.Channel{}, &model.Ability{}))
	channel := model.Channel{Name: "uzoom-QWEN", Type: 1, Key: "unused", Status: common.ChannelStatusEnabled}
	require.NoError(t, client.app.db.Create(&channel).Error)
	backupChannel := model.Channel{Name: "backup-QWEN", Type: 1, Key: "unused", Status: common.ChannelStatusEnabled}
	require.NoError(t, client.app.db.Create(&backupChannel).Error)
	require.NoError(t, client.app.db.Create(&model.Ability{Group: "default", Model: "glm-5.3", ChannelId: channel.Id, Enabled: true}).Error)
	require.NoError(t, client.app.db.Create(&model.Ability{Group: "default", Model: "glm-5.3", ChannelId: backupChannel.Id, Enabled: true}).Error)

	body := fmt.Sprintf(`{"expected_revision":0,"model_prices":[{"origin_model_name":"glm-5.3","channel_costs":[{"channel_id":%d,"platform_cost_bps":5000},{"channel_id":%d,"platform_cost_bps":5400}],"agency_cost_bps":5500,"default_sales_bps":6000}],"reason":""}`, channel.Id, backupChannel.Id)
	proof := client.proof(t, body, "pricing.platform.publish", "platform_pricing:current", "platform-pricing-first")
	response := client.post("/agency/api/v1/root/platform-pricing/publish", body, "platform-pricing-first", proof)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())

	policy, err := model.LoadAgencyPlatformPolicy(client.app.db)
	require.NoError(t, err)
	require.Equal(t, int64(1), policy.Revision)
	require.Len(t, policy.ModelPrices, 1)
	require.Equal(t, 5500, policy.ModelPrices[0].AgencyCostBPS)
	require.Equal(t, []agencycontract.PlatformChannelCost{{ChannelID: channel.Id, PlatformCostBPS: 5000}, {ChannelID: backupChannel.Id, PlatformCostBPS: 5400}}, policy.ModelPrices[0].ChannelCosts)
	var platformAudit model.AgencyAuditLog
	require.NoError(t, client.app.db.Where("action = ?", "pricing.platform.publish").First(&platformAudit).Error)
	require.Empty(t, platformAudit.Reason)

	request := httptest.NewRequest(http.MethodGet, "/agency/api/v1/root/platform-pricing", nil)
	request.AddCookie(&http.Cookie{Name: client.app.config.CookieName, Value: client.sessionToken})
	recorder := httptest.NewRecorder()
	client.app.Router().ServeHTTP(recorder, request)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	require.Contains(t, recorder.Body.String(), "glm-5.3")
	require.Contains(t, recorder.Body.String(), "uzoom-QWEN")
	require.Contains(t, recorder.Body.String(), "backup-QWEN")
	require.Contains(t, recorder.Body.String(), "\"platform_cost_bps\":5400")
	require.NoError(t, client.app.db.Model(&channel).Update("status", common.ChannelStatusManuallyDisabled).Error)
	require.NoError(t, client.app.db.Model(&backupChannel).Update("status", common.ChannelStatusManuallyDisabled).Error)
	unavailable, err := LoadPlatformPricingCatalog(client.app.db)
	require.NoError(t, err)
	require.Len(t, unavailable.Items, 1)
	require.Len(t, unavailable.Items[0].ChannelCosts, 2)
	for _, cost := range unavailable.Items[0].ChannelCosts {
		assert.False(t, cost.Available)
		assert.Contains(t, []string{channel.Name, backupChannel.Name}, cost.ChannelName)
	}

	retained := fmt.Sprintf(`{"expected_revision":1,"model_prices":[{"origin_model_name":"glm-5.3","channel_costs":[{"channel_id":%d,"platform_cost_bps":5000},{"channel_id":%d,"platform_cost_bps":5400}],"agency_cost_bps":5500,"default_sales_bps":6000}],"reason":"retain temporarily unavailable model"}`, channel.Id, backupChannel.Id)
	retainedProof := client.proof(t, retained, "pricing.platform.publish", "platform_pricing:current", "platform-pricing-retained")
	retainedResponse := client.post("/agency/api/v1/root/platform-pricing/publish", retained, "platform-pricing-retained", retainedProof)
	require.Equal(t, http.StatusOK, retainedResponse.Code, retainedResponse.Body.String())

	negotiatedSales := 6500
	rootPolicy := agencycontract.Policy{
		DefaultSettlementBPS: 5000, DefaultSalesBPS: 6500, MinSpreadBPS: 500, SalesCapBPS: 30000,
		ModelOverrides: []agencycontract.ModelOverride{{OriginModelName: "glm-5.3", SalesBPS: &negotiatedSales}},
	}
	negotiatedAgency, _, err := client.app.CreateAgency(client.rootID, "Negotiated price agency", "negotiated-price-agency", rootPolicy)
	require.NoError(t, err)
	modelKey, err := agencycontract.ModelKey("glm-5.3")
	require.NoError(t, err)
	require.NoError(t, client.app.db.Create(&model.AgencyCustomerSalesOverride{
		AgencyID: negotiatedAgency.ID, UserID: 175, ModelKey: modelKey, OriginModelName: "glm-5.3",
		SalesBPS: 6000, Revision: 1, CreatedByType: ActorTypeRoot, CreatedByID: client.rootID,
	}).Error)

	staleOverride := fmt.Sprintf(`{"expected_revision":2,"model_prices":[{"origin_model_name":"glm-5.3","channel_costs":[{"channel_id":%d,"platform_cost_bps":5000},{"channel_id":%d,"platform_cost_bps":5400}],"agency_cost_bps":5600,"default_sales_bps":6500}],"reason":"raise agency cost"}`, channel.Id, backupChannel.Id)
	staleOverrideProof := client.proof(t, staleOverride, "pricing.platform.publish", "platform_pricing:current", "platform-pricing-stale-customer")
	staleOverrideResponse := client.post("/agency/api/v1/root/platform-pricing/publish", staleOverride, "platform-pricing-stale-customer", staleOverrideProof)
	require.Equal(t, http.StatusConflict, staleOverrideResponse.Code, staleOverrideResponse.Body.String())
	require.Contains(t, staleOverrideResponse.Body.String(), "Negotiated price agency")
	require.Contains(t, staleOverrideResponse.Body.String(), "客户 175")
	require.Contains(t, staleOverrideResponse.Body.String(), "glm-5.3")
	require.Contains(t, staleOverrideResponse.Body.String(), "客户销售系数当前为 0.6000")
	require.Contains(t, staleOverrideResponse.Body.String(), "调整后该代理商成本为 0.5600")
	require.Contains(t, staleOverrideResponse.Body.String(), "最低允许值为 0.6100")
	require.Contains(t, staleOverrideResponse.Body.String(), "客户管理 → 客户销售系数")
	require.NoError(t, client.app.db.Where("agency_id = ? AND user_id = ?", negotiatedAgency.ID, 175).Delete(&model.AgencyCustomerSalesOverride{}).Error)

	lowSales := 6100
	_, _, err = client.app.CreateAgency(client.rootID, "Low sale agency", "low-sale-agency", agencycontract.Policy{
		DefaultSettlementBPS: 5000, DefaultSalesBPS: 6500, MinSpreadBPS: 500, SalesCapBPS: 30000,
		ModelOverrides: []agencycontract.ModelOverride{{OriginModelName: "glm-5.3", SalesBPS: &lowSales}},
	})
	require.NoError(t, err)

	conflicting := fmt.Sprintf(`{"expected_revision":2,"model_prices":[{"origin_model_name":"glm-5.3","channel_costs":[{"channel_id":%d,"platform_cost_bps":5500},{"channel_id":%d,"platform_cost_bps":5600}],"agency_cost_bps":6000,"default_sales_bps":6500}],"reason":"raise cost"}`, channel.Id, backupChannel.Id)
	conflictProof := client.proof(t, conflicting, "pricing.platform.publish", "platform_pricing:current", "platform-pricing-conflict")
	conflict := client.post("/agency/api/v1/root/platform-pricing/publish", conflicting, "platform-pricing-conflict", conflictProof)
	require.Equal(t, http.StatusConflict, conflict.Code, conflict.Body.String())
	require.Contains(t, conflict.Body.String(), "Low sale agency")
}

func TestPlatformPricingPreservesChildCostsAcrossDialects(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			var dialector gorm.Dialector
			if dialect == "sqlite" {
				dialector = sqlite.Open(filepath.Join(t.TempDir(), "pricing.sqlite"))
			} else {
				dsn := strings.TrimSpace(os.Getenv("AGENCY_HUB_TEST_" + strings.ToUpper(dialect) + "_DSN"))
				if os.Getenv("AGENCY_HUB_RUN_EXTERNAL_DB_TESTS") != "1" || dsn == "" {
					t.Skip("isolated external test database is not configured")
				}
				if dialect == "mysql" {
					dialector = mysql.Open(dsn)
				} else {
					dialector = postgres.New(postgres.Config{DSN: dsn, PreferSimpleProtocol: true})
				}
			}
			db, err := gorm.Open(dialector, &gorm.Config{})
			require.NoError(t, err)
			versionQuery := "SELECT VERSION()"
			if dialect == "sqlite" {
				versionQuery = "SELECT sqlite_version()"
			}
			var databaseVersion string
			require.NoError(t, db.Raw(versionQuery).Scan(&databaseVersion).Error)
			t.Logf("%s version: %s", dialect, databaseVersion)
			pool, err := db.DB()
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, pool.Close()) })
			// Use an isolated database: publication owns the singleton platform state.
			require.NoError(t, db.AutoMigrate(&model.Agency{}, &model.AgencyPricePolicyVersion{}, &model.AgencyPricePolicyItem{}, &model.AgencyPlatformPriceState{}, &model.AgencyPlatformPriceVersion{}, &model.AgencyAuditLog{}, &model.AgencyCustomerSalesOverride{}, &model.Channel{}, &model.Ability{}, &model.AgencyOpsEvent{}, &model.AgencyOpsObjectRevision{}))
			db = db.Begin()
			require.NoError(t, db.Error)
			t.Cleanup(func() { require.NoError(t, db.Rollback().Error) })
			app := New(db, db, Config{})
			channel := model.Channel{Name: "pricing-test", Type: 1, Key: "unused", Status: common.ChannelStatusEnabled}
			require.NoError(t, db.Create(&channel).Error)
			for _, name := range []string{"qwen-image-2.0", "new-model"} {
				require.NoError(t, db.Create(&model.Ability{Group: "default", Model: name, ChannelId: channel.Id, Enabled: true}).Error)
			}
			root := model.Agency{Code: "root", InviteCode: "ROOT", DisplayName: "Root agency", Status: AgencyStatusActive, PriceRevision: 1, Version: 1}
			require.NoError(t, db.Create(&root).Error)
			child := model.Agency{Code: "child", InviteCode: "CHILD", DisplayName: "Child agency", ParentAgencyID: &root.ID, Depth: 2, Status: AgencyStatusActive, PriceRevision: 1, Version: 1}
			require.NoError(t, db.Create(&child).Error)
			rootSales, childCost, childSales := 10000, 7000, 7500
			rootPolicy := agencycontract.Policy{Revision: 1, DefaultSettlementBPS: 7000, DefaultSalesBPS: 10000, SalesCapBPS: 30000, ModelOverrides: []agencycontract.ModelOverride{{OriginModelName: "qwen-image-2.0", SalesBPS: &rootSales}}}
			childPolicy := agencycontract.Policy{Revision: 1, DefaultSettlementBPS: childCost, DefaultSalesBPS: childSales, MinSpreadBPS: 500, SalesCapBPS: 30000, ModelOverrides: []agencycontract.ModelOverride{{OriginModelName: "qwen-image-2.0", SettlementBPS: &childCost, SalesBPS: &childSales}}}
			for i, agency := range []*model.Agency{&root, &child} {
				encoded, marshalErr := common.Marshal([]agencycontract.Policy{rootPolicy, childPolicy}[i])
				require.NoError(t, marshalErr)
				version := model.AgencyPricePolicyVersion{AgencyID: agency.ID, Revision: 1, PolicyJSON: string(encoded)}
				require.NoError(t, db.Create(&version).Error)
				agency.CurrentPolicyVersionID = version.ID
				require.NoError(t, db.Model(agency).Update("current_policy_version_id", version.ID).Error)
			}
			var revision int64
			for _, tc := range []struct {
				name         string
				cost, status int
			}{
				{"initial publication", 6500, http.StatusOK},
				{"republish unchanged costs", 6500, http.StatusOK},
				{"root below new cost", 11000, http.StatusConflict},
			} {
				t.Run(tc.name, func(t *testing.T) {
					body, marshalErr := common.Marshal(platformPricingPublishRequest{ExpectedRevision: revision, Reason: tc.name, ModelPrices: []agencycontract.PlatformModelPrice{
						{OriginModelName: "qwen-image-2.0", ChannelCosts: []agencycontract.PlatformChannelCost{{ChannelID: channel.Id, PlatformCostBPS: tc.cost}}, AgencyCostBPS: tc.cost, DefaultSalesBPS: tc.cost},
						{OriginModelName: "new-model", ChannelCosts: []agencycontract.PlatformChannelCost{{ChannelID: channel.Id, PlatformCostBPS: 5000}}, AgencyCostBPS: 5500, DefaultSalesBPS: 7000},
					}})
					require.NoError(t, marshalErr)
					recorder := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(recorder)
					c.Request = httptest.NewRequest(http.MethodPost, "/root/platform-pricing/publish", bytes.NewReader(body))
					c.Set("agency_identity", &Identity{ActorType: ActorTypeRoot, ActorID: 1})
					app.publishPlatformPricing(c)
					require.Equal(t, tc.status, recorder.Code, recorder.Body.String())
					if tc.status == http.StatusOK {
						revision++
					} else {
						assert.Contains(t, recorder.Body.String(), "Root agency：模型 qwen-image-2.0：销售系数为 1.0000，最低应为 1.1000")
						assert.NotContains(t, recorder.Body.String(), "Child agency")
					}
					saved, loadErr := model.LoadAgencyPlatformPolicy(db)
					require.NoError(t, loadErr)
					assert.Equal(t, revision, saved.Revision)
				})
			}
			_, savedChild, err := app.loadAgencyPolicy(child.ID)
			require.NoError(t, err)
			assert.Equal(t, int64(2), savedChild.Revision)
			qwenPrice, err := agencycontract.Resolve(savedChild, "qwen-image-2.0")
			require.NoError(t, err)
			assert.Equal(t, childCost, qwenPrice.SettlementBPS, "an existing manual child cost must be preserved")
			assert.Equal(t, childSales, qwenPrice.SalesBPS, "an existing manual sale must be preserved")
			newModelPrice, err := agencycontract.Resolve(savedChild, "new-model")
			require.NoError(t, err)
			assert.Equal(t, 6000, newModelPrice.SettlementBPS, "a newly confirmed model inherits its parent boundary")
			assert.Equal(t, 7000, newModelPrice.SalesBPS)
			for _, tc := range []struct {
				name                string
				cost, sales, status int
			}{
				{"below minimum child cost", 7000, 7500, http.StatusUnprocessableEntity},
				{"below minimum sale", 0, 7499, http.StatusUnprocessableEntity},
				{"exact minimum child cost", 7500, 7500, http.StatusOK},
				{"blank child cost", 0, 7500, http.StatusOK},
			} {
				t.Run(tc.name, func(t *testing.T) {
					body := fmt.Sprintf(`{"expected_revision":%d,"default_sales_bps":%d,"default_child_cost_bps":%d,"model_sales_overrides":[{"origin_model_name":"qwen-image-2.0","sales_bps":7500}],"reason":""}`, savedChild.Revision, tc.sales, tc.cost)
					recorder := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(recorder)
					c.Request = httptest.NewRequest(http.MethodPost, "/sales/publish", strings.NewReader(body))
					c.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(child.ID, 10)}}
					c.Set("agency_identity", &Identity{ActorType: ActorTypeRoot, ActorID: 1})
					app.publishRootSalesPricing(c)
					require.Equal(t, tc.status, recorder.Code, recorder.Body.String())
					if tc.status == http.StatusOK {
						savedChild.Revision++
					} else {
						assert.Contains(t, recorder.Body.String(), "最低应为 0.7500（代理商成本 0.7000 + 最低价差 0.0500）")
					}
					_, current, loadErr := app.loadAgencyPolicy(child.ID)
					require.NoError(t, loadErr)
					assert.Equal(t, savedChild.Revision, current.Revision)
					assert.Equal(t, childCost, current.DefaultSettlementBPS)
				})
			}
			// Invalid inherited pricing must still block publication; children are
			// validated against their own cost, not exempted from validation.
			_, invalidChild, err := app.loadAgencyPolicy(child.ID)
			require.NoError(t, err)
			invalidChild.DefaultChildCostBPS = 7000
			invalidChild.ChildCostSource = agencycontract.PriceSourceManual
			encoded, err := common.Marshal(invalidChild)
			require.NoError(t, err)
			require.NoError(t, db.Model(&model.AgencyPricePolicyVersion{}).Where("agency_id = ? AND revision = ?", child.ID, invalidChild.Revision).Update("policy_json", string(encoded)).Error)
			platform, err := model.LoadAgencyPlatformPolicy(db)
			require.NoError(t, err)
			body, err := common.Marshal(platformPricingPublishRequest{ExpectedRevision: revision, Reason: "invalid inherited policy", ModelPrices: platform.ModelPrices})
			require.NoError(t, err)
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/root/platform-pricing/publish", bytes.NewReader(body))
			c.Set("agency_identity", &Identity{ActorType: ActorTypeRoot, ActorID: 1})
			app.publishPlatformPricing(c)
			assert.Equal(t, http.StatusConflict, recorder.Code, recorder.Body.String())
			assert.Contains(t, recorder.Body.String(), "Child agency：默认下一级代理商成本系数为 0.7000，最低应为 0.7500")
			unchanged, err := model.LoadAgencyPlatformPolicy(db)
			require.NoError(t, err)
			assert.Equal(t, platform, unchanged)
		})
	}
}

func TestPayoutAccountEncryptionRoundTrip(t *testing.T) {
	t.Setenv("AGENCY_PAYOUT_KEY", "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA")
	input := withdrawalAccountRequest{
		AccountType: "bank",
		AccountName: "测试账户",
		AccountNo:   "6222021234567890",
		BankName:    "测试银行",
		Last4:       "7890",
	}
	ciphertext, keyID, err := encryptPayoutAccount(input, 7, 1)
	require.NoError(t, err)
	require.NotEmpty(t, ciphertext)
	require.Equal(t, "agency-payout-v1", keyID)
	output, decryptKeyID, err := decryptPayoutAccount(ciphertext, 7, 1)
	require.NoError(t, err)
	require.Equal(t, keyID, decryptKeyID)
	require.Equal(t, input, output)
	_, _, err = decryptPayoutAccount(ciphertext, 8, 1)
	require.Error(t, err)
	_, _, err = decryptPayoutAccount(ciphertext, 7, 2)
	require.Error(t, err)
	tampered, err := base64.RawURLEncoding.DecodeString(ciphertext)
	require.NoError(t, err)
	tampered[len(tampered)-1] ^= 0x01
	_, _, err = decryptPayoutAccount(base64.RawURLEncoding.EncodeToString(tampered), 7, 1)
	require.Error(t, err)
}

func TestPayoutAccountEncryptionReadsHistoricalKeyAfterRotation(t *testing.T) {
	oldKey := "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	newKey := "0101010101010101010101010101010101010101010101010101010101010101"
	t.Setenv("AGENCY_PAYOUT_KEY", oldKey)
	t.Setenv("AGENCY_PAYOUT_KEY_ID", "agency-payout-v1")
	input := withdrawalAccountRequest{AccountType: "bank", AccountName: "历史账户", AccountNo: "6222021234567890", Last4: "7890"}
	ciphertext, _, err := encryptPayoutAccount(input, 7, 1)
	require.NoError(t, err)

	oldKeysFile := t.TempDir() + "/old-keys"
	require.NoError(t, os.WriteFile(oldKeysFile, []byte("agency-payout-v1="+oldKey+"\n"), 0o600))
	t.Setenv("AGENCY_PAYOUT_KEY", newKey)
	t.Setenv("AGENCY_PAYOUT_KEY_ID", "agency-payout-v2")
	t.Setenv("AGENCY_PAYOUT_OLD_KEYS_FILE", oldKeysFile)

	output, keyID, err := decryptPayoutAccount(ciphertext, 7, 1)
	require.NoError(t, err)
	require.Equal(t, "agency-payout-v1", keyID)
	require.Equal(t, input, output)

	newCiphertext, keyID, err := encryptPayoutAccount(input, 7, 2)
	require.NoError(t, err)
	require.Equal(t, "agency-payout-v2", keyID)
	_, keyID, err = decryptPayoutAccount(newCiphertext, 7, 2)
	require.NoError(t, err)
	require.Equal(t, "agency-payout-v2", keyID)
}

func TestSSOTicketRejectsFutureValidityWindow(t *testing.T) {
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	now := time.Now().Unix()
	ticket, err := SignSSOTicket(privateKey, SSOTicketClaims{
		Issuer: "new-api", Audience: "agency-hub", Subject: 1,
		SourceSID: "sid", JTI: "future-ticket", KeyID: "k1",
		IssuedAt: now + 120, NotBefore: now + 120, ExpiresAt: now + 180,
	})
	require.NoError(t, err)
	_, err = VerifySSOTicket(publicKey, ticket, "new-api", "agency-hub")
	require.Error(t, err)

	ticket, err = SignSSOTicket(privateKey, SSOTicketClaims{
		Issuer: "new-api", Audience: "agency-hub", Subject: 1,
		SourceSID: "sid", JTI: "current-ticket", KeyID: "k1",
		IssuedAt: now, NotBefore: now, ExpiresAt: now + 60,
	})
	require.NoError(t, err)
	claims, err := VerifySSOTicket(publicKey, ticket, "new-api", "agency-hub")
	require.NoError(t, err)
	require.Equal(t, "current-ticket", claims.JTI)
}

func TestBillingEventIsIdempotent(t *testing.T) {
	app := newAgencyTestApp(t)
	require.NoError(t, app.db.AutoMigrate(&model.User{}, &model.Task{}))
	agencyID := int64(7)
	bindingID := int64(1)
	event := agencycontract.BillingEvent{SchemaVersion: agencycontract.SchemaVersion, EventID: "evt-1", OperationID: "op-1", UserID: 100, AgencyID: &agencyID, BindingID: &bindingID, OriginModelName: "model", CurrencyCode: "CNY", CommissionEligible: true, CommissionAmountMicros: 100, ChargedTotalQuota: 900, SettlementCostQuota: 750, TheoreticalCommissionQuota: 150, PaidAllocatedQuota: 600, CommissionQuota: 100, OccurredAtMS: 1}
	require.NoError(t, app.ProcessBillingEvent(event))
	require.NoError(t, app.ProcessBillingEvent(event))
	// Simulate an approved payout that locked the full available balance.
	var lockedBalance model.AgencyCommissionBalance
	require.NoError(t, app.db.Where("agency_id = ? AND currency_code = ?", agencyID, "CNY").First(&lockedBalance).Error)
	require.NoError(t, app.db.Model(&lockedBalance).
		Updates(map[string]any{"available_micros": 0, "locked_micros": 100, "version": lockedBalance.Version + 1}).Error)
	require.NoError(t, app.db.Create(&model.AgencyWithdrawal{RequestNo: "wd-1", AgencyID: agencyID, CurrencyCode: "CNY", AmountMicros: 100, Status: "approved", Version: 1, CreatedAtMS: 1, UpdatedAtMS: 1}).Error)
	reversal := event
	reversal.EventID = "evt-2"
	reversal.EventType = "agency.billing_reversed"
	reversal.OriginalEventID = "evt-1"
	reversal.CommissionAmountMicros = 0
	reversal.ReversedCommissionAmountMicros = 40
	require.NoError(t, app.ProcessBillingEvent(reversal))
	var balance model.AgencyCommissionBalance
	require.NoError(t, app.db.Where("agency_id = ? AND currency_code = ?", agencyID, "CNY").First(&balance).Error)
	require.Equal(t, int64(-40), balance.AvailableMicros)
	require.Equal(t, int64(40), balance.ReversedMicros)
	var withdrawal model.AgencyWithdrawal
	require.NoError(t, app.db.Where("request_no = ?", "wd-1").First(&withdrawal).Error)
	require.Equal(t, "on_hold", withdrawal.Status)
	var count int64
	require.NoError(t, app.db.Model(&model.AgencyCommissionLedger{}).Where("event_id = ?", "evt-1").Count(&count).Error)
	require.Equal(t, int64(1), count)
}

func TestBillingEventRejectsPayloadHashConflict(t *testing.T) {
	app := newAgencyTestApp(t)
	agencyID := int64(8)
	event := agencycontract.BillingEvent{
		SchemaVersion: agencycontract.SchemaVersion, EventID: "evt-conflict",
		EventType: "agency.billing_finalized", OperationID: "op-conflict",
		UserID: 108, AgencyID: &agencyID, OriginModelName: "model", CurrencyCode: "CNY",
		CommissionEligible: true, CommissionAmountMicros: 100, OccurredAtMS: 1,
	}
	require.NoError(t, app.ProcessBillingEvent(event))
	conflict := event
	conflict.CommissionAmountMicros = 101
	require.ErrorContains(t, app.ProcessBillingEvent(conflict), "payload hash conflict")
	var count int64
	require.NoError(t, app.db.Model(&model.AgencyCommissionLedger{}).Where("event_id = ?", event.EventID).Count(&count).Error)
	require.Equal(t, int64(1), count)
}

func TestBillingEventRecordsUsageFactForNonCommissionableUsage(t *testing.T) {
	app := newAgencyTestApp(t)
	agencyID := int64(81)
	bindingID := int64(810)
	event := agencycontract.BillingEvent{
		SchemaVersion: agencycontract.SchemaVersion, EventID: "evt-usage-skipped",
		EventType: "agency.billing_finalized", OperationID: "op-usage-skipped",
		UserID: 8100, AgencyID: &agencyID, BindingID: &bindingID,
		OriginModelName: "hunyuan/hy3", Endpoint: "/v1/chat/completions",
		BusinessStatus: "success", BillingStatus: "finalized", CurrencyCode: "CNY",
		SalesBPS: 9000, CommissionEligible: false, CommissionSkipReason: "agency_disabled",
		StandardQuota: 1000, ChargedTotalQuota: 900, OccurredAtMS: time.Now().UnixMilli(),
	}
	require.NoError(t, app.ProcessBillingEvent(event))
	require.NoError(t, app.ProcessBillingEvent(event))

	var usageCount int64
	require.NoError(t, app.db.Model(&model.AgencyUsageFact{}).Where("event_id = ?", event.EventID).Count(&usageCount).Error)
	require.Equal(t, int64(1), usageCount)
	var usage model.AgencyUsageFact
	require.NoError(t, app.db.Where("event_id = ?", event.EventID).First(&usage).Error)
	require.Equal(t, agencyID, *usage.AgencyID)
	require.Equal(t, bindingID, *usage.BindingID)
	require.Equal(t, "agency_disabled", usage.SkipReason)
	require.Equal(t, int64(900), usage.ChargedQuota)

	var commissionCount int64
	require.NoError(t, app.db.Model(&model.AgencyCommissionLedger{}).Where("event_id = ?", event.EventID).Count(&commissionCount).Error)
	require.Equal(t, int64(0), commissionCount)
	var stat model.AgencyDailyStat
	require.NoError(t, app.db.Where("agency_id = ? AND currency_code = ?", agencyID, "CNY").First(&stat).Error)
	require.Equal(t, int64(1), stat.Calls)
	require.Equal(t, int64(900), stat.ChargedQuota)
	require.Equal(t, int64(0), stat.CommissionMicros)
}

func TestDirectorySearchAcrossDialects(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			db := reconciliationConcurrentDB(t, dialect)
			require.NoError(t, db.AutoMigrate(&model.User{}))
			app := New(db, db, Config{})
			suffix := common.GetUUID()[:8]
			first := model.Agency{Code: suffix + "a", InviteCode: suffix + "A", DisplayName: "Literal_%" + suffix, Status: AgencyStatusActive}
			second := model.Agency{Code: suffix + "b", InviteCode: suffix + "B", DisplayName: "Other " + suffix, Status: AgencyStatusDisabled, DisabledReason: "archived_test_data"}
			require.NoError(t, db.Create(&first).Error)
			require.NoError(t, db.Create(&second).Error)
			op := model.AgencyOperatorAccount{AgencyID: first.ID, NormalizedUsername: suffix + "@fixture.invalid", Username: suffix + "@fixture.invalid", Status: OperatorStatusActive}
			require.NoError(t, db.Create(&op).Error)
			users := []model.User{
				{Username: suffix + "one", DisplayName: "Customer_%" + suffix, Email: suffix + "@fixture.invalid", AffCode: suffix + "one"},
				{Username: suffix + "two", DisplayName: "Other", AffCode: suffix + "two"},
			}
			require.NoError(t, db.Create(&users).Error)
			for i, agencyID := range []int64{first.ID, second.ID} {
				require.NoError(t, db.Create(&model.AgencyActiveUserBinding{UserID: int64(users[i].Id), AgencyID: agencyID, BindingID: int64(i + 1), Revision: 1}).Error)
			}
			t.Cleanup(func() {
				require.NoError(t, db.Where("user_id IN ?", []int{users[0].Id, users[1].Id}).Delete(&model.AgencyActiveUserBinding{}).Error)
				require.NoError(t, db.Where("id IN ?", []int{users[0].Id, users[1].Id}).Delete(&model.User{}).Error)
				require.NoError(t, db.Delete(&op).Error)
				require.NoError(t, db.Where("id IN ?", []int64{first.ID, second.ID}).Delete(&model.Agency{}).Error)
			})
			for _, tc := range []struct {
				name, search string
				agencyID     int64
				want         []int
			}{
				{"literal wildcards", "_%", first.ID, []int{users[0].Id}},
				{"email case insensitive", strings.ToUpper(users[0].Email), first.ID, []int{users[0].Id}},
				{"exact ID", strconv.Itoa(users[0].Id), first.ID, []int{users[0].Id}},
				{"never cross agency", users[1].Username, first.ID, []int{}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					q, err := filterCustomerDirectory(db.Model(&model.AgencyActiveUserBinding{}).Where("agency_id = ?", tc.agencyID), tc.search)
					require.NoError(t, err)
					ids := []int{}
					require.NoError(t, q.Order("user_id").Pluck("user_id", &ids).Error)
					assert.Equal(t, tc.want, ids)
				})
			}
			for _, search := range []string{"_%", strings.ToUpper(op.Username), first.InviteCode, strconv.FormatInt(first.ID, 10)} {
				recorder := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(recorder)
				c.Request = httptest.NewRequest(http.MethodGet, "/root/agencies?search="+url.QueryEscape(search), nil)
				c.Set("agency_identity", &Identity{ActorType: ActorTypeRoot, ActorID: 1})
				app.listAgencies(c)
				require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
				assert.Contains(t, recorder.Body.String(), first.DisplayName)
				assert.NotContains(t, recorder.Body.String(), second.DisplayName)
			}
			for _, include := range []bool{false, true} {
				recorder := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(recorder)
				c.Request = httptest.NewRequest(http.MethodGet, fmt.Sprintf("/root/agencies?search=%s&include_archived=%t", second.InviteCode, include), nil)
				c.Set("agency_identity", &Identity{ActorType: ActorTypeRoot, ActorID: 1})
				app.listAgencies(c)
				require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
				assert.Equal(t, include, strings.Contains(recorder.Body.String(), second.DisplayName))
			}
			_, err := filterCustomerDirectory(db, strings.Repeat("a", 101))
			require.Error(t, err)
		})
	}
}

func TestCustomerUsageAndTopupsAreScopedToEventAgency(t *testing.T) {
	app := newAgencyTestApp(t)
	require.NoError(t, app.db.AutoMigrate(&model.User{}))
	agencyA := model.Agency{Code: "scope-a", DisplayName: "Scope A", Status: AgencyStatusActive, InviteCode: "SCOPEA", Version: 1}
	agencyB := model.Agency{Code: "scope-b", DisplayName: "Scope B", Status: AgencyStatusActive, InviteCode: "SCOPEB", Version: 1}
	require.NoError(t, app.db.Create(&agencyA).Error)
	require.NoError(t, app.db.Create(&agencyB).Error)
	user := model.User{Username: "scoped-customer"}
	require.NoError(t, app.db.Create(&user).Error)
	require.NoError(t, app.db.Create(&model.AgencyUserBinding{UserID: int64(user.Id), AgencyID: agencyA.ID, Revision: 1, InviteSnapshot: agencyA.InviteCode, CreatedSource: "test", EffectiveAtMS: 1, CreatedAt: 1}).Error)
	require.NoError(t, app.db.Create(&model.AgencyUserBinding{UserID: int64(user.Id), AgencyID: agencyB.ID, Revision: 2, InviteSnapshot: agencyB.InviteCode, CreatedSource: "test", EffectiveAtMS: 2, CreatedAt: 2}).Error)
	require.NoError(t, app.db.Create(&model.AgencyUsageFact{EventID: "evt-agency-a", ComponentID: "default", UserID: int64(user.Id), AgencyID: &agencyA.ID, OriginModelName: "model-a", BusinessStatus: "success", InputTokens: 11, OutputTokens: 7, CacheReadTokens: 3, CacheWriteTokens: 2, ChargedQuota: 10, CurrencyCode: "CNY", OccurredAtMS: 10}).Error)
	require.NoError(t, app.db.Create(&model.AgencyUsageFact{EventID: "evt-agency-b", ComponentID: "default", UserID: int64(user.Id), AgencyID: &agencyB.ID, OriginModelName: "model-b", BusinessStatus: "success", ChargedQuota: 20, CurrencyCode: "CNY", OccurredAtMS: 20}).Error)
	require.NoError(t, app.db.Create(&model.AgencyTopupFact{SourceOperationID: "topup-agency-a", UserID: int64(user.Id), AgencyID: &agencyA.ID, CreditedQuota: 100, CurrencyCode: "CNY", OccurredAtMS: 10}).Error)
	require.NoError(t, app.db.Create(&model.AgencyTopupFact{SourceOperationID: "topup-agency-b", UserID: int64(user.Id), AgencyID: &agencyB.ID, CreditedQuota: 200, CurrencyCode: "CNY", OccurredAtMS: 20}).Error)

	identity := &Identity{ActorType: ActorTypeOperator, ActorID: 1, AgencyID: &agencyA.ID}
	usageRecorder := httptest.NewRecorder()
	usageContext, _ := gin.CreateTestContext(usageRecorder)
	usageContext.Request = httptest.NewRequest(http.MethodGet, "/agency/api/v1/customers/1/usage", nil)
	usageContext.Params = gin.Params{{Key: "user_id", Value: fmt.Sprintf("%d", user.Id)}}
	usageContext.Set("agency_identity", identity)
	app.customerUsage(usageContext)
	require.Equal(t, http.StatusOK, usageRecorder.Code, usageRecorder.Body.String())
	require.Contains(t, usageRecorder.Body.String(), "evt-agency-a")
	require.NotContains(t, usageRecorder.Body.String(), "evt-agency-b")
	require.Contains(t, usageRecorder.Body.String(), `"input_tokens":"11"`)
	require.Contains(t, usageRecorder.Body.String(), `"output_tokens":"7"`)
	require.Contains(t, usageRecorder.Body.String(), `"cache_read_tokens":"3"`)
	require.Contains(t, usageRecorder.Body.String(), `"cache_write_tokens":"2"`)

	topupRecorder := httptest.NewRecorder()
	topupContext, _ := gin.CreateTestContext(topupRecorder)
	topupContext.Request = httptest.NewRequest(http.MethodGet, "/agency/api/v1/customers/1/topups", nil)
	topupContext.Params = gin.Params{{Key: "user_id", Value: fmt.Sprintf("%d", user.Id)}}
	topupContext.Set("agency_identity", identity)
	app.customerTopups(topupContext)
	require.Equal(t, http.StatusOK, topupRecorder.Code, topupRecorder.Body.String())
	require.Contains(t, topupRecorder.Body.String(), "topup-agency-a")
	require.NotContains(t, topupRecorder.Body.String(), "topup-agency-b")
}

func TestCustomerFactCursorPagingIsBoundToCustomerAndAgency(t *testing.T) {
	app := newAgencyTestApp(t)
	require.NoError(t, app.db.AutoMigrate(&model.User{}))
	agency := model.Agency{Code: "cursor-agency", DisplayName: "Cursor Agency", Status: AgencyStatusActive, InviteCode: "CURSOR", Version: 1}
	require.NoError(t, app.db.Create(&agency).Error)
	user := model.User{Username: "cursor-customer", AffCode: "cursor-customer-aff"}
	other := model.User{Username: "cursor-other", AffCode: "cursor-other-aff"}
	require.NoError(t, app.db.Create(&user).Error)
	require.NoError(t, app.db.Create(&other).Error)
	require.NoError(t, app.db.Create(&model.AgencyUserBinding{UserID: int64(user.Id), AgencyID: agency.ID, Revision: 1, InviteSnapshot: agency.InviteCode, CreatedSource: "test", EffectiveAtMS: 1, CreatedAt: 1}).Error)
	require.NoError(t, app.db.Create(&model.AgencyUserBinding{UserID: int64(other.Id), AgencyID: agency.ID, Revision: 1, InviteSnapshot: agency.InviteCode, CreatedSource: "test", EffectiveAtMS: 1, CreatedAt: 1}).Error)
	require.NoError(t, app.db.Create(&model.AgencyUsageFact{EventID: "cursor-usage-1", ComponentID: "default", UserID: int64(user.Id), AgencyID: &agency.ID, OccurredAtMS: 20}).Error)
	require.NoError(t, app.db.Create(&model.AgencyUsageFact{EventID: "cursor-usage-2", ComponentID: "default", UserID: int64(user.Id), AgencyID: &agency.ID, OccurredAtMS: 10}).Error)

	identity := &Identity{ActorType: ActorTypeOperator, ActorID: 1, AgencyID: &agency.ID}
	firstRecorder := httptest.NewRecorder()
	firstContext, _ := gin.CreateTestContext(firstRecorder)
	firstContext.Request = httptest.NewRequest(http.MethodGet, fmt.Sprintf("/agency/api/v1/customers/%d/usage?page_size=1", user.Id), nil)
	firstContext.Params = gin.Params{{Key: "user_id", Value: fmt.Sprintf("%d", user.Id)}}
	firstContext.Set("agency_identity", identity)
	app.customerUsage(firstContext)
	require.Equal(t, http.StatusOK, firstRecorder.Code, firstRecorder.Body.String())
	var first struct {
		Data struct {
			Meta struct {
				NextCursor string `json:"next_cursor"`
			} `json:"meta"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(firstRecorder.Body.Bytes(), &first))
	require.NotEmpty(t, first.Data.Meta.NextCursor)

	secondRecorder := httptest.NewRecorder()
	secondContext, _ := gin.CreateTestContext(secondRecorder)
	secondContext.Request = httptest.NewRequest(http.MethodGet, fmt.Sprintf("/agency/api/v1/customers/%d/usage?cursor=%s&page_size=1", user.Id, url.QueryEscape(first.Data.Meta.NextCursor)), nil)
	secondContext.Params = gin.Params{{Key: "user_id", Value: fmt.Sprintf("%d", user.Id)}}
	secondContext.Set("agency_identity", identity)
	app.customerUsage(secondContext)
	require.Equal(t, http.StatusOK, secondRecorder.Code, secondRecorder.Body.String())
	require.Contains(t, secondRecorder.Body.String(), "cursor-usage-2")

	crossRecorder := httptest.NewRecorder()
	crossContext, _ := gin.CreateTestContext(crossRecorder)
	crossContext.Request = httptest.NewRequest(http.MethodGet, fmt.Sprintf("/agency/api/v1/customers/%d/usage?cursor=%s&page_size=1", other.Id, url.QueryEscape(first.Data.Meta.NextCursor)), nil)
	crossContext.Params = gin.Params{{Key: "user_id", Value: fmt.Sprintf("%d", other.Id)}}
	crossContext.Set("agency_identity", identity)
	app.customerUsage(crossContext)
	require.Equal(t, http.StatusBadRequest, crossRecorder.Code, crossRecorder.Body.String())
}

func TestRebuildDeliveryCreatesPendingRowForExistingOutbox(t *testing.T) {
	app := newAgencyTestApp(t)
	agencyID := int64(17)
	event := agencycontract.BillingEvent{SchemaVersion: agencycontract.SchemaVersion, EventID: "evt-rebuild", OperationID: "op-rebuild", UserID: 101, AgencyID: &agencyID, OriginModelName: "model", CurrencyCode: "CNY", OccurredAtMS: 1}
	payload, err := common.Marshal(event)
	require.NoError(t, err)
	payloadHash, err := agencycontract.CanonicalHash(event)
	require.NoError(t, err)
	require.NoError(t, app.db.Create(&model.AgencyBillingOutbox{EventID: event.EventID, OperationID: event.OperationID, EventKind: "agency.billing_finalized", UserID: event.UserID, Payload: string(payload), PayloadHash: payloadHash, SchemaVersion: event.SchemaVersion, CreatedAtMS: 1}).Error)

	require.NoError(t, app.RebuildDelivery(event.EventID))
	var delivery model.AgencyEventDelivery
	require.NoError(t, app.db.Where("event_id = ?", event.EventID).First(&delivery).Error)
	require.Equal(t, "pending", delivery.Status)
	require.NotZero(t, delivery.CreatedAt)
}

func TestConsumerPoisonsMalformedAndUnknownSchemaEvents(t *testing.T) {
	app := newAgencyTestApp(t)
	require.NoError(t, app.db.Create(&model.AgencyBillingOutbox{EventID: "evt-poison-json", OperationID: "op-poison-json", EventKind: "agency.billing_finalized", UserID: 1, Payload: "{", PayloadHash: "bad", SchemaVersion: agencycontract.SchemaVersion, CreatedAtMS: 1}).Error)
	require.NoError(t, app.db.Create(&model.AgencyEventDelivery{EventID: "evt-poison-json", Status: "pending", NextRetryAt: 1, CreatedAt: 1}).Error)
	agencyID := int64(18)
	event := agencycontract.BillingEvent{SchemaVersion: "agency.billing.v999", EventID: "evt-poison-version", OperationID: "op-poison-version", UserID: 2, AgencyID: &agencyID, OriginModelName: "model", CurrencyCode: "CNY", CommissionEligible: true, CommissionAmountMicros: 10, OccurredAtMS: 1}
	payload, err := common.Marshal(event)
	require.NoError(t, err)
	payloadHash, err := agencycontract.CanonicalHash(event)
	require.NoError(t, err)
	require.NoError(t, app.db.Create(&model.AgencyBillingOutbox{EventID: event.EventID, OperationID: event.OperationID, EventKind: "agency.billing_finalized", UserID: event.UserID, Payload: string(payload), PayloadHash: payloadHash, SchemaVersion: event.SchemaVersion, CreatedAtMS: 1}).Error)
	require.NoError(t, app.db.Create(&model.AgencyEventDelivery{EventID: event.EventID, Status: "pending", NextRetryAt: 1, CreatedAt: 1}).Error)

	require.NoError(t, app.RunConsumerOnce(t.Context(), 10))
	var deliveries []model.AgencyEventDelivery
	require.NoError(t, app.db.Where("event_id IN ?", []string{"evt-poison-json", "evt-poison-version"}).Order("event_id").Find(&deliveries).Error)
	require.Len(t, deliveries, 2)
	require.Equal(t, "poison", deliveries[0].Status)
	require.Equal(t, "poison", deliveries[1].Status)
	var ledgerCount int64
	require.NoError(t, app.db.Model(&model.AgencyCommissionLedger{}).Count(&ledgerCount).Error)
	require.Equal(t, int64(0), ledgerCount)
}

func TestConsumerLeaseFencePreventsStaleWorkerFinancialCommit(t *testing.T) {
	app := newAgencyTestApp(t)
	agencyID := int64(19)
	event := agencycontract.BillingEvent{
		SchemaVersion: agencycontract.SchemaVersion, EventID: "evt-stale-worker",
		EventType: "agency.billing_finalized", OperationID: "op-stale-worker",
		UserID: 19, AgencyID: &agencyID, OriginModelName: "model", CurrencyCode: "CNY",
		CommissionEligible: true, CommissionAmountMicros: 25, OccurredAtMS: time.Now().UnixMilli(),
	}
	payload, err := common.Marshal(event)
	require.NoError(t, err)
	payloadHash, err := agencycontract.CanonicalHash(event)
	require.NoError(t, err)
	require.NoError(t, app.db.Create(&model.AgencyBillingOutbox{
		EventID: event.EventID, OperationID: event.OperationID, EventKind: event.EventType,
		UserID: event.UserID, Payload: string(payload), PayloadHash: payloadHash,
		SchemaVersion: event.SchemaVersion, CreatedAtMS: event.OccurredAtMS,
	}).Error)
	delivery := model.AgencyEventDelivery{
		EventID: event.EventID, Status: "claimed", LeaseOwner: "worker-new",
		LeaseToken: 200, LeaseUntil: time.Now().Unix() + 60, NextRetryAt: 0, CreatedAt: time.Now().Unix(),
	}
	require.NoError(t, app.db.Create(&delivery).Error)
	stale := delivery
	stale.LeaseOwner = "worker-old"
	stale.LeaseToken = 100
	err = app.processBillingEventWithLease(t.Context(), event, stale)
	require.ErrorContains(t, err, "lease lost")
	var count int64
	require.NoError(t, app.db.Model(&model.AgencyCommissionLedger{}).Count(&count).Error)
	require.Equal(t, int64(0), count)
}

func TestConsumerPoisonsOutboxPayloadHashMismatch(t *testing.T) {
	app := newAgencyTestApp(t)
	agencyID := int64(20)
	event := agencycontract.BillingEvent{
		SchemaVersion: agencycontract.SchemaVersion, EventID: "evt-outbox-hash-mismatch",
		EventType: "agency.billing_finalized", OperationID: "op-outbox-hash-mismatch",
		UserID: 20, AgencyID: &agencyID, OriginModelName: "model", CurrencyCode: "CNY",
		CommissionEligible: true, CommissionAmountMicros: 25, OccurredAtMS: 1,
	}
	payload, err := common.Marshal(event)
	require.NoError(t, err)
	require.NoError(t, app.db.Create(&model.AgencyBillingOutbox{
		EventID: event.EventID, OperationID: event.OperationID, EventKind: event.EventType,
		UserID: event.UserID, Payload: string(payload), PayloadHash: "tampered",
		SchemaVersion: event.SchemaVersion, CreatedAtMS: 1,
	}).Error)
	require.NoError(t, app.db.Create(&model.AgencyEventDelivery{
		EventID: event.EventID, Status: "pending", NextRetryAt: 1, CreatedAt: 1,
	}).Error)
	require.NoError(t, app.RunConsumerOnce(t.Context(), 1))
	var delivery model.AgencyEventDelivery
	require.NoError(t, app.db.Where("event_id = ?", event.EventID).First(&delivery).Error)
	require.Equal(t, "poison", delivery.Status)
	var count int64
	require.NoError(t, app.db.Model(&model.AgencyCommissionLedger{}).Count(&count).Error)
	require.Equal(t, int64(0), count)
}

func TestConsumerAcceptsHistoricalPayloadWithoutNewZeroValueFields(t *testing.T) {
	app := newAgencyTestApp(t)
	event := agencycontract.BillingEvent{
		SchemaVersion: agencycontract.SchemaVersion, EventID: "evt-legacy-funding",
		EventType: "agency.funding_adjusted", FinancialChargeID: "quota_grant-31-1",
		OperationID: "quota_grant-31-1", JournalRevision: 1, MoneySeq: 1,
		EventCount: 1, OccurredAtMS: 1, UserID: 31, BusinessStatus: "quota_grant",
		BillingStatus: "funding_adjusted", CommissionSkipReason: "noncommissionable_funding_adjustment",
	}
	encoded, err := common.Marshal(event)
	require.NoError(t, err)
	// Simulate an immutable event written before these fields were added to
	// BillingEvent without omitempty. A newer consumer must hash the stored
	// payload bytes instead of silently adding zero-value fields.
	payload := strings.ReplaceAll(string(encoded), ",\"nonpaid_allocated_quota\":0", "")
	payload = strings.ReplaceAll(payload, ",\"debt_allocated_quota\":0", "")
	require.NotEqual(t, billingPayloadHash(string(encoded)), billingPayloadHash(payload))
	require.NoError(t, app.db.Create(&model.AgencyBillingOutbox{
		EventID: event.EventID, OperationID: event.OperationID, EventIndex: 0, EventCount: 1,
		EventKind: event.EventType, UserID: event.UserID, MoneySeq: event.MoneySeq,
		Payload: payload, PayloadHash: billingPayloadHash(payload),
		SchemaVersion: event.SchemaVersion, CreatedAtMS: event.OccurredAtMS,
	}).Error)
	require.NoError(t, app.db.Create(&model.AgencyEventDelivery{
		EventID: event.EventID, Status: "pending", NextRetryAt: 1, CreatedAt: 1,
	}).Error)

	require.NoError(t, app.RunConsumerOnce(t.Context(), 1))
	var delivery model.AgencyEventDelivery
	require.NoError(t, app.db.Where("event_id = ?", event.EventID).First(&delivery).Error)
	require.Equal(t, "done", delivery.Status)
	var source model.AgencySourceEvent
	require.NoError(t, app.db.Where("event_id = ?", event.EventID).First(&source).Error)
	require.Equal(t, "skipped", source.ProcessingStatus)
}

func TestConsumerProcessesLateLowIDDeliveryAfterHigherIDDone(t *testing.T) {
	app := newAgencyTestApp(t)
	agencyID := int64(21)
	high := agencycontract.BillingEvent{
		SchemaVersion: agencycontract.SchemaVersion, EventID: "evt-high-id",
		EventType: "agency.billing_finalized", OperationID: "op-high-id",
		UserID: 21, AgencyID: &agencyID, OriginModelName: "model", CurrencyCode: "CNY",
		CommissionEligible: true, CommissionAmountMicros: 30, OccurredAtMS: time.Now().UnixMilli(),
	}
	low := high
	low.EventID = "evt-low-id"
	low.OperationID = "op-low-id"
	low.CommissionAmountMicros = 40
	for _, item := range []struct {
		event      agencycontract.BillingEvent
		deliveryID int64
	}{{event: high, deliveryID: 100}, {event: low, deliveryID: 1}} {
		payload, err := common.Marshal(item.event)
		require.NoError(t, err)
		payloadHash, err := agencycontract.CanonicalHash(item.event)
		require.NoError(t, err)
		require.NoError(t, app.db.Create(&model.AgencyBillingOutbox{
			EventID: item.event.EventID, OperationID: item.event.OperationID,
			EventKind: item.event.EventType, UserID: item.event.UserID, Payload: string(payload),
			PayloadHash: payloadHash, SchemaVersion: item.event.SchemaVersion,
			CreatedAtMS: item.event.OccurredAtMS,
		}).Error)
		require.NoError(t, app.db.Create(&model.AgencyEventDelivery{
			ID: item.deliveryID, EventID: item.event.EventID, Status: "pending",
			NextRetryAt: 1, CreatedAt: 1,
		}).Error)
		if item.deliveryID == 100 {
			require.NoError(t, app.RunConsumerOnce(t.Context(), 1))
		}
	}
	require.NoError(t, app.RunConsumerOnce(t.Context(), 10))
	var balance model.AgencyCommissionBalance
	require.NoError(t, app.db.Where("agency_id = ? AND currency_code = ?", agencyID, "CNY").First(&balance).Error)
	require.Equal(t, int64(70), balance.AvailableMicros)
	var pending int64
	require.NoError(t, app.db.Model(&model.AgencyEventDelivery{}).Where("status <> ?", "done").Count(&pending).Error)
	require.Equal(t, int64(0), pending)
}

func TestConsumerRetriesReversalBeforeOriginalAndLaterSettles(t *testing.T) {
	app := newAgencyTestApp(t)
	agencyID := int64(22)
	original := agencycontract.BillingEvent{
		SchemaVersion: agencycontract.SchemaVersion, EventID: "evt-reversal-original",
		EventType: "agency.billing_finalized", OperationID: "op-reversal-original",
		UserID: 22, AgencyID: &agencyID, OriginModelName: "model", CurrencyCode: "CNY",
		CommissionEligible: true, CommissionAmountMicros: 100, OccurredAtMS: time.Now().UnixMilli(),
	}
	reversal := original
	reversal.EventID = "evt-reversal-first"
	reversal.EventType = "agency.billing_reversed"
	reversal.OriginalEventID = original.EventID
	reversal.OperationID = "op-reversal-first"
	reversal.CommissionAmountMicros = 0
	reversal.ReversedCommissionAmountMicros = 35
	for _, event := range []agencycontract.BillingEvent{reversal, original} {
		payload, err := common.Marshal(event)
		require.NoError(t, err)
		payloadHash, err := agencycontract.CanonicalHash(event)
		require.NoError(t, err)
		require.NoError(t, app.db.Create(&model.AgencyBillingOutbox{
			EventID: event.EventID, OperationID: event.OperationID, EventKind: event.EventType,
			UserID: event.UserID, Payload: string(payload), PayloadHash: payloadHash,
			SchemaVersion: event.SchemaVersion, CreatedAtMS: event.OccurredAtMS,
		}).Error)
		require.NoError(t, app.db.Create(&model.AgencyEventDelivery{
			EventID: event.EventID, Status: "pending", NextRetryAt: 1, CreatedAt: 1,
		}).Error)
		if event.EventID == reversal.EventID {
			require.NoError(t, app.RunConsumerOnce(t.Context(), 1))
			var firstDelivery model.AgencyEventDelivery
			require.NoError(t, app.db.Where("event_id = ?", reversal.EventID).First(&firstDelivery).Error)
			require.Equal(t, "retry", firstDelivery.Status)
			require.NoError(t, app.db.Model(&firstDelivery).Update("next_retry_at", 1).Error)
		}
	}
	require.NoError(t, app.RunConsumerOnce(t.Context(), 10))
	require.NoError(t, app.db.Model(&model.AgencyEventDelivery{}).Where("event_id = ?", reversal.EventID).Update("next_retry_at", 1).Error)
	require.NoError(t, app.RunConsumerOnce(t.Context(), 10))
	var balance model.AgencyCommissionBalance
	require.NoError(t, app.db.Where("agency_id = ? AND currency_code = ?", agencyID, "CNY").First(&balance).Error)
	require.Equal(t, int64(65), balance.AvailableMicros)
	require.Equal(t, int64(35), balance.ReversedMicros)
}

func TestWithdrawalPayingGateRequiresImmutableAccountSnapshot(t *testing.T) {
	app := newAgencyTestApp(t)
	agency := model.Agency{Code: "wd-agency", DisplayName: "Withdrawal Agency", Status: AgencyStatusActive, InviteCode: "WDINVITE", Version: 1}
	require.NoError(t, app.db.Create(&agency).Error)
	account := model.AgencyWithdrawalAccount{AgencyID: agency.ID, Version: 1, Ciphertext: "encrypted-account-v1", KeyID: "key-1", Last4: "1234", Status: "active", CreatedAtMS: 1}
	require.NoError(t, app.db.Create(&account).Error)
	require.NoError(t, app.db.Create(&model.AgencyCommissionBalance{AgencyID: agency.ID, CurrencyCode: "CNY", AvailableMicros: 10, LockedMicros: 100, Version: 1}).Error)
	hash := sha256.Sum256([]byte(account.Ciphertext))
	withdrawal := model.AgencyWithdrawal{RequestNo: "wd-snapshot", AgencyID: agency.ID, CurrencyCode: "CNY", AmountMicros: 100, Status: "approved", Version: 1, AccountID: account.ID, AccountVersion: account.Version, AccountSnapshotHash: hex.EncodeToString(hash[:]), AccountSnapshot: account.Ciphertext, AccountSnapshotKeyID: account.KeyID, CreatedAtMS: 1, UpdatedAtMS: 1}
	require.NoError(t, app.db.Create(&withdrawal).Error)

	require.NoError(t, app.db.Transaction(func(tx *gorm.DB) error {
		return app.validateWithdrawalPayingGate(tx, withdrawal)
	}))
	require.NoError(t, app.db.Model(&account).Update("ciphertext", "encrypted-account-v2").Error)
	err := app.db.Transaction(func(tx *gorm.DB) error {
		return app.validateWithdrawalPayingGate(tx, withdrawal)
	})
	require.ErrorContains(t, err, "snapshot")
}

func TestWithdrawalUnknownPaymentCannotRestartOrCancelButCanBeMarkedPaid(t *testing.T) {
	app := newAgencyTestApp(t)
	agency := model.Agency{Code: "wd-agency-2", DisplayName: "Withdrawal Agency 2", Status: AgencyStatusActive, InviteCode: "WDINVITE2", Version: 1}
	require.NoError(t, app.db.Create(&agency).Error)
	require.NoError(t, app.db.Create(&model.AgencyCommissionBalance{AgencyID: agency.ID, CurrencyCode: "CNY", LockedMicros: 100, Version: 1}).Error)
	withdrawal := model.AgencyWithdrawal{RequestNo: "wd-unknown", AgencyID: agency.ID, CurrencyCode: "CNY", AmountMicros: 100, Status: "on_hold", PreviousStatus: "payment_unknown", Version: 1, CreatedAtMS: 1, UpdatedAtMS: 1}
	require.NoError(t, app.db.Create(&withdrawal).Error)

	cancel := httptest.NewRecorder()
	cancelRequest := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/agency/api/v1/root/withdrawals/%d/transition", withdrawal.ID), strings.NewReader(`{"target_status":"cancelled","expected_version":1,"reason":"operator retry"}`))
	cancelRequest.Header.Set("Content-Type", "application/json")
	cancelContext, _ := gin.CreateTestContext(cancel)
	cancelContext.Request = cancelRequest
	cancelContext.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", withdrawal.ID)}}
	cancelContext.Set("agency_identity", &Identity{ActorType: ActorTypeRoot, ActorID: 1})
	cancelContext.Set("agency_transition_expected_version", int64(1))
	cancelContext.Set("agency_transition_reason", "operator retry")
	app.transitionWithdrawal(cancelContext, "cancelled")
	require.Equal(t, http.StatusConflict, cancel.Code, cancel.Body.String())

	markPaid := httptest.NewRecorder()
	paidRequest := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/agency/api/v1/root/withdrawals/%d/mark-paid", withdrawal.ID), strings.NewReader(`{"expected_version":1,"payment_reference":"bank-ref-unknown-1"}`))
	paidRequest.Header.Set("Content-Type", "application/json")
	paidContext, _ := gin.CreateTestContext(markPaid)
	paidContext.Request = paidRequest
	paidContext.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", withdrawal.ID)}}
	paidContext.Set("agency_identity", &Identity{ActorType: ActorTypeRoot, ActorID: 1})
	app.markWithdrawalPaid(paidContext)
	require.Equal(t, http.StatusOK, markPaid.Code, markPaid.Body.String())
	var stored model.AgencyWithdrawal
	require.NoError(t, app.db.First(&stored, withdrawal.ID).Error)
	require.Equal(t, "paid", stored.Status)
	require.Equal(t, "bank-ref-unknown-1", stored.PaymentReference)
}

func TestWithdrawalPaymentUnknownDoesNotDependOnExpiredLease(t *testing.T) {
	app := newAgencyTestApp(t)
	agency := model.Agency{Code: "wd-agency-unknown-lease", DisplayName: "Unknown Lease Agency", Status: AgencyStatusActive, InviteCode: "WDUNKNOWNLEASE", Version: 1}
	require.NoError(t, app.db.Create(&agency).Error)
	require.NoError(t, app.db.Create(&model.AgencyCommissionBalance{AgencyID: agency.ID, CurrencyCode: "CNY", LockedMicros: 100, Version: 1}).Error)
	withdrawal := model.AgencyWithdrawal{
		RequestNo: "wd-unknown-expired-lease", AgencyID: agency.ID, CurrencyCode: "CNY",
		AmountMicros: 100, Status: "payment_unknown", Version: 1,
		PaymentLeaseOwner: "root:7", PaymentLeaseToken: 123, PaymentLeaseUntil: time.Now().Unix() - 1,
		CreatedAtMS: 1, UpdatedAtMS: 1,
	}
	require.NoError(t, app.db.Create(&withdrawal).Error)

	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/agency/api/v1/root/withdrawals/%d/mark-paid", withdrawal.ID), strings.NewReader(`{"expected_version":1,"payment_reference":"bank-ref-unknown-expired-lease"}`))
	request.Header.Set("Content-Type", "application/json")
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = request
	ctx.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", withdrawal.ID)}}
	ctx.Set("agency_identity", &Identity{ActorType: ActorTypeRoot, ActorID: 1})
	app.markWithdrawalPaid(ctx)

	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	var stored model.AgencyWithdrawal
	require.NoError(t, app.db.First(&stored, withdrawal.ID).Error)
	require.Equal(t, "paid", stored.Status)
}

func TestWithdrawalMarkPaidRequiresCurrentPaymentLease(t *testing.T) {
	app := newAgencyTestApp(t)
	agency := model.Agency{Code: "wd-agency-lease", DisplayName: "Withdrawal Agency Lease", Status: AgencyStatusActive, InviteCode: "WDLEASE", Version: 1}
	require.NoError(t, app.db.Create(&agency).Error)
	leaseToken := time.Now().UnixNano()
	require.NoError(t, app.db.Create(&model.AgencyCommissionBalance{AgencyID: agency.ID, CurrencyCode: "CNY", LockedMicros: 100, Version: 1}).Error)
	withdrawal := model.AgencyWithdrawal{
		RequestNo: "wd-lease", AgencyID: agency.ID, CurrencyCode: "CNY", AmountMicros: 100,
		Status: "paying", Version: 1, PaymentLeaseOwner: "root:1",
		PaymentLeaseToken: leaseToken, PaymentLeaseUntil: time.Now().Unix() + 60,
		CreatedAtMS: 1, UpdatedAtMS: 1,
	}
	require.NoError(t, app.db.Create(&withdrawal).Error)

	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/agency/api/v1/root/withdrawals/%d/mark-paid", withdrawal.ID), strings.NewReader(`{"expected_version":1,"payment_reference":"bank-ref-lease"}`))
	request.Header.Set("Content-Type", "application/json")
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = request
	ctx.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", withdrawal.ID)}}
	ctx.Set("agency_identity", &Identity{ActorType: ActorTypeRoot, ActorID: 1})
	app.markWithdrawalPaid(ctx)
	require.Equal(t, http.StatusConflict, recorder.Code, recorder.Body.String())

	recorder = httptest.NewRecorder()
	request = httptest.NewRequest(http.MethodPost, fmt.Sprintf("/agency/api/v1/root/withdrawals/%d/mark-paid", withdrawal.ID), strings.NewReader(fmt.Sprintf(`{"expected_version":1,"payment_lease_token":"%d","payment_reference":"bank-ref-lease"}`, leaseToken)))
	request.Header.Set("Content-Type", "application/json")
	ctx, _ = gin.CreateTestContext(recorder)
	ctx.Request = request
	ctx.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", withdrawal.ID)}}
	ctx.Set("agency_identity", &Identity{ActorType: ActorTypeRoot, ActorID: 1})
	app.markWithdrawalPaid(ctx)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	var stored model.AgencyWithdrawal
	require.NoError(t, app.db.First(&stored, withdrawal.ID).Error)
	require.Equal(t, "paid", stored.Status)
	require.Equal(t, int64(0), stored.PaymentLeaseToken)
}

func TestWithdrawalPaymentReferenceIsUniqueByChannel(t *testing.T) {
	app := newAgencyTestApp(t)
	agency := model.Agency{Code: "wd-agency-ref", DisplayName: "Withdrawal Agency Ref", Status: AgencyStatusActive, InviteCode: "WDREF", Version: 1}
	require.NoError(t, app.db.Create(&agency).Error)
	require.NoError(t, app.db.Create(&model.AgencyCommissionBalance{AgencyID: agency.ID, CurrencyCode: "CNY", LockedMicros: 200, Version: 1}).Error)
	first := model.AgencyWithdrawal{RequestNo: "wd-ref-1", AgencyID: agency.ID, CurrencyCode: "CNY", AmountMicros: 100, Status: "payment_unknown", Version: 1, CreatedAtMS: 1, UpdatedAtMS: 1}
	second := model.AgencyWithdrawal{RequestNo: "wd-ref-2", AgencyID: agency.ID, CurrencyCode: "CNY", AmountMicros: 100, Status: "payment_unknown", Version: 1, CreatedAtMS: 1, UpdatedAtMS: 1}
	require.NoError(t, app.db.Create(&first).Error)
	require.NoError(t, app.db.Create(&second).Error)
	for _, item := range []struct {
		id       int64
		expected int
	}{{id: first.ID, expected: http.StatusOK}, {id: second.ID, expected: http.StatusConflict}} {
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/agency/api/v1/root/withdrawals/%d/mark-paid", item.id), strings.NewReader(`{"expected_version":1,"payment_channel":"bank","payment_reference":"same-bank-ref"}`))
		request.Header.Set("Content-Type", "application/json")
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Request = request
		ctx.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", item.id)}}
		ctx.Set("agency_identity", &Identity{ActorType: ActorTypeRoot, ActorID: 1})
		app.markWithdrawalPaid(ctx)
		require.Equal(t, item.expected, recorder.Code, recorder.Body.String())
	}
	var refs int64
	require.NoError(t, app.db.Model(&model.AgencyWithdrawalPaymentReference{}).Where("payment_channel = ? AND payment_reference = ?", "bank", "same-bank-ref").Count(&refs).Error)
	require.Equal(t, int64(1), refs)
}

func TestAgencyCanCancelSubmittedWithdrawalAndUnlockFunds(t *testing.T) {
	app := newAgencyTestApp(t)
	agency, _, err := app.CreateAgency(1, "Withdrawal Cancel Agency", "wd_cancel_operator", agencycontract.Policy{
		DefaultSettlementBPS: 7500, DefaultSalesBPS: 9000, MinSpreadBPS: 500, SalesCapBPS: 30000,
	})
	require.NoError(t, err)
	require.NoError(t, app.db.Create(&model.AgencyCommissionBalance{
		AgencyID: agency.ID, CurrencyCode: "CNY", AvailableMicros: 25, LockedMicros: 100, Version: 1,
	}).Error)
	withdrawal := model.AgencyWithdrawal{
		RequestNo: "wd-cancel", AgencyID: agency.ID, CurrencyCode: "CNY", AmountMicros: 100,
		Status: "submitted", Version: 1, CreatedAtMS: 1, UpdatedAtMS: 1,
	}
	require.NoError(t, app.db.Create(&withdrawal).Error)

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/agency/api/v1/withdrawals/1/cancel", strings.NewReader(`{"expected_version":1,"reason":"撤回申请"}`))
	ctx.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", withdrawal.ID)}}
	ctx.Set("agency_identity", &Identity{ActorType: ActorTypeOperator, ActorID: 11, AgencyID: &agency.ID})
	app.cancelOwnWithdrawal(ctx)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())

	var stored model.AgencyWithdrawal
	require.NoError(t, app.db.First(&stored, withdrawal.ID).Error)
	require.Equal(t, "cancelled", stored.Status)
	var balance model.AgencyCommissionBalance
	require.NoError(t, app.db.Where("agency_id = ? AND currency_code = ?", agency.ID, "CNY").First(&balance).Error)
	require.Equal(t, int64(125), balance.AvailableMicros)
	require.Equal(t, int64(0), balance.LockedMicros)
}

func TestDisabledAgencyCannotCreateWithdrawalInManagedSession(t *testing.T) {
	app := newAgencyTestApp(t)
	agency, _, err := app.CreateAgency(1, "Disabled Withdrawal Agency", "wd_disabled_operator", agencycontract.Policy{
		DefaultSettlementBPS: 7500, DefaultSalesBPS: 9000, MinSpreadBPS: 500, SalesCapBPS: 30000,
	})
	require.NoError(t, err)
	require.NoError(t, app.db.Model(&model.Agency{}).Where("id = ?", agency.ID).Update("status", AgencyStatusDisabled).Error)

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/agency/api/v1/withdrawals", strings.NewReader(`{"currency_code":"CNY","amount_micros":100,"account_id":1}`))
	ctx.Request.Header.Set("Content-Type", "application/json")
	ctx.Set("agency_identity", &Identity{ActorType: ActorTypeRoot, ActorID: 1, AgencyID: &agency.ID})
	app.createWithdrawal(ctx)

	require.Equal(t, http.StatusForbidden, recorder.Code, recorder.Body.String())
	require.Contains(t, recorder.Body.String(), "agency_disabled")
}

func TestCNYWithdrawalRejectsSubCentPrecision(t *testing.T) {
	app := newAgencyTestApp(t)
	agency, _, err := app.CreateAgency(1, "CNY precision agency", "cny_precision_operator", agencycontract.Policy{
		DefaultSettlementBPS: 7500, DefaultSalesBPS: 9000, MinSpreadBPS: 500, SalesCapBPS: 30000,
	})
	require.NoError(t, err)

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/agency/api/v1/withdrawals", strings.NewReader(`{"currency_code":"CNY","amount_micros":"10001","account_id":"1"}`))
	ctx.Request.Header.Set("Content-Type", "application/json")
	ctx.Set("agency_identity", &Identity{ActorType: ActorTypeOperator, ActorID: 7, AgencyID: &agency.ID})
	app.createWithdrawal(ctx)

	require.Equal(t, http.StatusUnprocessableEntity, recorder.Code, recorder.Body.String())
	require.Contains(t, recorder.Body.String(), "invalid_withdrawal_precision")
	require.Contains(t, recorder.Body.String(), "最多保留两位小数")
}

func TestAuditViewsResolveBusinessNamesFromObjectTypeAndID(t *testing.T) {
	app := newAgencyTestApp(t)
	require.NoError(t, app.db.AutoMigrate(&model.User{}))
	agency, _, err := app.CreateAgency(1, "审计代理商", "audit_operator", agencycontract.Policy{
		DefaultSettlementBPS: 7500, DefaultSalesBPS: 9000, MinSpreadBPS: 500, SalesCapBPS: 30000,
	})
	require.NoError(t, err)
	user := model.User{Username: "audit_customer", DisplayName: "审计客户"}
	require.NoError(t, app.db.Create(&user).Error)
	account := model.AgencyWithdrawalAccount{AgencyID: agency.ID, Version: 1, Ciphertext: "encrypted", KeyID: "test", Last4: "6789", Status: "active", CreatedAtMS: 1}
	require.NoError(t, app.db.Create(&account).Error)
	withdrawal := model.AgencyWithdrawal{RequestNo: "WD-AUDIT-1", AgencyID: agency.ID, CurrencyCode: "CNY", AmountMicros: 10_000, Status: "submitted", Version: 1, AccountID: account.ID, AccountVersion: 1, CreatedAtMS: 1, UpdatedAtMS: 1}
	require.NoError(t, app.db.Create(&withdrawal).Error)

	views, err := app.auditViews([]model.AgencyAuditLog{
		{EventID: "user", ObjectType: "user", ObjectID: strconv.Itoa(user.Id)},
		{EventID: "agency", ObjectType: "agency", ObjectID: stringID(agency.ID)},
		{EventID: "account", ObjectType: "withdrawal_account", ObjectID: stringID(account.ID)},
		{EventID: "withdrawal", ObjectType: "withdrawal", ObjectID: stringID(withdrawal.ID)},
	})
	require.NoError(t, err)
	require.Equal(t, "审计客户", views[0].ObjectName)
	require.Equal(t, "审计代理商", views[1].ObjectName)
	require.Equal(t, "收款账户 · 尾号 6789", views[2].ObjectName)
	require.Equal(t, "WD-AUDIT-1", views[3].ObjectName)
}

func TestWithdrawalVerificationScopeIsActionBound(t *testing.T) {
	agencyID := int64(42)
	createRecorder := httptest.NewRecorder()
	createContext, _ := gin.CreateTestContext(createRecorder)
	createContext.Request = httptest.NewRequest(http.MethodPost, "/agency/api/v1/withdrawals", nil)
	createContext.Set("agency_identity", &Identity{ActorType: ActorTypeOperator, ActorID: 7, AgencyID: &agencyID})
	action, objectID, ok := expectedProofScope(createContext, currentIdentity(createContext))
	require.True(t, ok)
	require.Equal(t, "withdrawal.create", action)
	require.Equal(t, "agency:42", objectID)
	require.True(t, proofScopeMatchesRequest(createContext, currentIdentity(createContext), "withdrawal.create", "agency:42"))
	require.False(t, proofScopeMatchesRequest(createContext, currentIdentity(createContext), "withdrawal.cancel", "agency:42"))

	cancelRecorder := httptest.NewRecorder()
	cancelContext, _ := gin.CreateTestContext(cancelRecorder)
	cancelContext.Request = httptest.NewRequest(http.MethodPost, "/agency/api/v1/withdrawals/99/cancel", nil)
	cancelContext.Params = gin.Params{{Key: "id", Value: "99"}}
	cancelContext.Set("agency_identity", &Identity{ActorType: ActorTypeOperator, ActorID: 7, AgencyID: &agencyID})
	action, objectID, ok = expectedProofScope(cancelContext, currentIdentity(cancelContext))
	require.True(t, ok)
	require.Equal(t, "withdrawal.cancel", action)
	require.Equal(t, "withdrawal:99", objectID)
	require.True(t, proofScopeMatchesRequest(cancelContext, currentIdentity(cancelContext), "withdrawal.cancel", "withdrawal:99"))
	require.False(t, proofScopeMatchesRequest(cancelContext, currentIdentity(cancelContext), "withdrawal.cancel", "withdrawal:98"))
	require.True(t, requiresAgencyVerification("/agency/api/v1/withdrawals"))
}

func TestWithdrawalAccountVerificationScopeIsActionBound(t *testing.T) {
	agencyID := int64(42)
	tests := []struct {
		name     string
		method   string
		path     string
		paramID  string
		action   string
		objectID string
	}{
		{name: "create", method: http.MethodPost, path: "/agency/api/v1/withdrawal-accounts", action: "withdrawal_account.create", objectID: "agency:42"},
		{name: "update", method: http.MethodPatch, path: "/agency/api/v1/withdrawal-accounts/12", paramID: "12", action: "withdrawal_account.update", objectID: "withdrawal_account:12"},
		{name: "disable", method: http.MethodPost, path: "/agency/api/v1/withdrawal-accounts/12/disable", paramID: "12", action: "withdrawal_account.disable", objectID: "withdrawal_account:12"},
		{name: "reveal", method: http.MethodPost, path: "/agency/api/v1/root/withdrawal-accounts/12/reveal", paramID: "12", action: "withdrawal_account.reveal", objectID: "withdrawal_account:12"},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			context, _ := gin.CreateTestContext(recorder)
			context.Request = httptest.NewRequest(testCase.method, testCase.path, nil)
			if testCase.paramID != "" {
				context.Params = gin.Params{{Key: "id", Value: testCase.paramID}}
			}
			context.Set("agency_identity", &Identity{ActorType: ActorTypeOperator, ActorID: 7, AgencyID: &agencyID})

			action, objectID, ok := expectedProofScope(context, currentIdentity(context))
			require.True(t, ok)
			require.Equal(t, testCase.action, action)
			require.Equal(t, testCase.objectID, objectID)
			require.True(t, proofScopeMatchesRequest(context, currentIdentity(context), testCase.action, testCase.objectID))
			require.False(t, proofScopeMatchesRequest(context, currentIdentity(context), testCase.action, testCase.objectID+"x"))
		})
	}
}

func TestRootManagementVerificationScopeIsActionBound(t *testing.T) {
	tests := []struct {
		name     string
		method   string
		path     string
		params   gin.Params
		action   string
		objectID string
	}{
		{name: "agency create", method: http.MethodPost, path: "/agency/api/v1/root/agencies", action: "agency.create", objectID: "agency:new"},
		{name: "agency update", method: http.MethodPatch, path: "/agency/api/v1/root/agencies/8", params: gin.Params{{Key: "id", Value: "8"}}, action: "agency.update", objectID: "agency:8"},
		{name: "agency disable", method: http.MethodPost, path: "/agency/api/v1/root/agencies/8/disable", params: gin.Params{{Key: "id", Value: "8"}}, action: "agency.disable", objectID: "agency:8"},
		{name: "root pricing", method: http.MethodPost, path: "/agency/api/v1/root/agencies/8/pricing/publish", params: gin.Params{{Key: "id", Value: "8"}}, action: "pricing.root.publish", objectID: "agency:8"},
		{name: "user bind", method: http.MethodPost, path: "/agency/api/v1/root/users/55/bind", params: gin.Params{{Key: "user_id", Value: "55"}}, action: "user.bind", objectID: "user:55"},
		{name: "user transfer", method: http.MethodPost, path: "/agency/api/v1/root/users/55/transfer", params: gin.Params{{Key: "user_id", Value: "55"}}, action: "user.transfer", objectID: "user:55"},
		{name: "reconciliation resolve", method: http.MethodPost, path: "/agency/api/v1/root/reconciliation/issues/9/resolve", params: gin.Params{{Key: "id", Value: "9"}}, action: "reconciliation.resolve", objectID: "reconciliation_issue:9"},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			context, _ := gin.CreateTestContext(recorder)
			context.Request = httptest.NewRequest(testCase.method, testCase.path, nil)
			context.Params = testCase.params
			context.Set("agency_identity", &Identity{ActorType: ActorTypeRoot, ActorID: 1})

			action, objectID, ok := expectedProofScope(context, currentIdentity(context))
			require.True(t, ok)
			require.Equal(t, testCase.action, action)
			require.Equal(t, testCase.objectID, objectID)
			require.True(t, proofScopeMatchesRequest(context, currentIdentity(context), testCase.action, testCase.objectID))
			require.False(t, proofScopeMatchesRequest(context, currentIdentity(context), testCase.action, testCase.objectID+"x"))
		})
	}
	require.True(t, requiresAgencyVerification("/agency/api/v1/root/provisioning/7/cancel"))
}

func TestSessionRouterDoesNotAcceptMissingCookie(t *testing.T) {
	app := newAgencyTestApp(t)
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest("GET", "/agency/api/v1/auth/me", nil)
	app.Router().ServeHTTP(recorder, request)
	require.Equal(t, 401, recorder.Code)
}

func TestExportWorkerMaterializesUsageCSV(t *testing.T) {
	app := newAgencyTestApp(t)
	app.config.ExportDir = t.TempDir()
	agencyID := int64(9)
	job := model.AgencyExportJob{ActorType: ActorTypeOperator, ActorID: 4, AgencyID: &agencyID, Kind: "usage", FilterJSON: "{}", Status: "queued", ExpiresAt: time.Now().Add(time.Hour).Unix(), CreatedAtMS: 1}
	require.NoError(t, app.db.Create(&job).Error)
	require.NoError(t, app.db.Create(&model.AgencyUsageFact{EventID: "evt-export", ComponentID: "default", UserID: 12, AgencyID: &agencyID, OriginModelName: "demo", BusinessStatus: "success", StandardQuota: 10, ChargedQuota: 12, CurrencyCode: "TOKENS", OccurredAtMS: 100}).Error)
	processed, err := app.ProcessExportJobs(1)
	require.NoError(t, err)
	require.Equal(t, 1, processed)
	var stored model.AgencyExportJob
	require.NoError(t, app.db.First(&stored, job.ID).Error)
	require.Equal(t, "ready", stored.Status)
	require.Equal(t, int64(1), stored.RowCount)
	data, err := os.ReadFile(app.config.ExportDir + "/" + stored.FileKey)
	require.NoError(t, err)
	require.True(t, bytes.HasPrefix(data, []byte{0xef, 0xbb, 0xbf}))
	require.Contains(t, string(data), "evt-export")
}

func TestExportCSVEscapesFormulaCells(t *testing.T) {
	var buffer bytes.Buffer
	require.NoError(t, ExportCSV(csv.NewWriter(&buffer), []string{"value"}, [][]string{{"=1+1"}, {"safe"}}))
	require.Contains(t, buffer.String(), "'=1+1")
}

func TestDurableFundingReservationCountsNonpaidSegments(t *testing.T) {
	db, err := gorm.Open(sqlite.Open("file:agency-funding-test-"+strings.ReplaceAll(t.Name(), "/", "-")+"?mode=memory&cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	previousRedisEnabled := common.RedisEnabled
	common.RedisEnabled = false
	t.Cleanup(func() { common.RedisEnabled = previousRedisEnabled })
	previousDB := model.DB
	model.DB = db
	t.Cleanup(func() { model.DB = previousDB })
	require.NoError(t, model.MigrateAgency(db))
	require.NoError(t, db.AutoMigrate(&model.User{}))
	user := &model.User{Username: "durable-funding-user", BillingMode: model.AgencyDurableBillingMode, Quota: 0}
	require.NoError(t, db.Create(user).Error)
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		return model.ApplyAgencyQuotaDeltaTx(tx, int64(user.Id), 100, "test_grant")
	}))
	paid, err := model.TryReserveUserQuotaAndAgency(user.Id, 60, "charge-1", 60)
	require.NoError(t, err)
	require.Equal(t, int64(0), paid)
	paid, err = model.TryReserveUserQuotaAndAgency(user.Id, 40, "charge-1", 100)
	require.NoError(t, err)
	require.Equal(t, int64(0), paid)
	var account model.AgencyFundingAccount
	require.NoError(t, db.First(&account, user.Id).Error)
	require.Equal(t, int64(0), account.NonpaidAvailable)
	var allocationTotal int64
	require.NoError(t, db.Model(&model.AgencyFundingAllocation{}).Where("charge_id = ?", "charge-1").Select("COALESCE(SUM(nonpaid_consumed + consumed + debt_consumed), 0)").Scan(&allocationTotal).Error)
	require.Equal(t, int64(100), allocationTotal)
	_, err = model.TryReserveUserQuotaAndAgency(user.Id, 40, "charge-1", 100)
	require.NoError(t, err)
	_, err = model.TryReserveUserQuotaAndAgency(user.Id, 10, "charge-1", 200)
	require.Error(t, err)
	var storedUser model.User
	require.NoError(t, db.First(&storedUser, user.Id).Error)
	require.Equal(t, 0, storedUser.Quota)
	require.NoError(t, db.Model(&model.AgencyFundingAllocation{}).Where("charge_id = ?", "charge-1").Select("COALESCE(SUM(nonpaid_consumed + consumed + debt_consumed), 0)").Scan(&allocationTotal).Error)
	require.Equal(t, int64(100), allocationTotal)
	// An administrative debit may revoke an unused administrator grant, but it
	// must never confiscate verified paid funding.
	require.NoError(t, model.ApplyAgencyQuotaDelta(int64(user.Id), 30, "admin_grant"))
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&model.User{}).Where("id = ?", user.Id).Update("quota", gorm.Expr("quota + ?", 50)).Error; err != nil {
			return err
		}
		return model.RecordAgencyTopup(tx, int64(user.Id), "stripe", "topup-paid-1", "payment_callback", 50, 0)
	}))
	require.NoError(t, model.ApplyAgencyQuotaDelta(int64(user.Id), -20, "admin_debit"))
	require.NoError(t, db.First(&account, user.Id).Error)
	require.Equal(t, int64(50), account.PaidAvailable)
	require.Equal(t, int64(10), account.NonpaidAvailable)
	var lot model.AgencyFundingLot
	require.NoError(t, db.Where("source_id = ?", "topup-paid-1").First(&lot).Error)
	require.Equal(t, int64(50), lot.PaidAvailable)
	debtUser := &model.User{Username: "durable-debt-user", AffCode: "durable-debt-aff", BillingMode: model.AgencyDurableBillingMode, Quota: -25}
	require.NoError(t, db.Create(debtUser).Error)
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		return model.EnsureAgencyFundingAccount(tx, int64(debtUser.Id))
	}))
	var debtAccount model.AgencyFundingAccount
	require.NoError(t, db.First(&debtAccount, debtUser.Id).Error)
	require.Equal(t, int64(25), debtAccount.DebtQuota)
}

func TestProvisioningWorkerDrainsBarrierAndBindsLegacyUser(t *testing.T) {
	app := newAgencyTestApp(t)
	require.NoError(t, app.db.AutoMigrate(&model.User{}, &model.Task{}))
	previousDB := model.DB
	model.DB = app.db
	t.Cleanup(func() { model.DB = previousDB })
	policy := agencycontract.Policy{DefaultSettlementBPS: 7500, DefaultSalesBPS: 9000, MinSpreadBPS: 500, SalesCapBPS: 30000}
	agency, _, err := app.CreateAgency(1, "provisioning-agency", "provisioning_operator", policy)
	require.NoError(t, err)
	user := &model.User{Username: "provisioning-legacy", BillingMode: "legacy", AuthVersion: 1, Quota: 42}
	require.NoError(t, app.db.Create(user).Error)
	job, created, err := app.enqueueProvisioningJob(int64(user.Id), agency.InviteCode, 1, "migration")
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, provisioningQueued, job.Status)
	var pending model.User
	require.NoError(t, app.db.First(&pending, user.Id).Error)
	require.Equal(t, model.AgencyProvisioningBillingMode, pending.BillingMode)
	err = model.IncreaseUserQuota(user.Id, 1, true)
	require.ErrorIs(t, err, model.ErrAgencyProvisioning)
	_, err = model.TryReserveUserQuotaAndAgency(user.Id, 1, "provisioning-charge", 1)
	require.ErrorIs(t, err, model.ErrAgencyProvisioning)
	processed, err := app.ProcessProvisioningJobs(1)
	require.NoError(t, err)
	require.Equal(t, 1, processed)
	var completed model.AgencyProvisioningJob
	require.NoError(t, app.db.First(&completed, job.ID).Error)
	require.Equal(t, provisioningCompleted, completed.Status)
	require.NotZero(t, completed.CompletedAtMS)
	var bound model.AgencyActiveUserBinding
	require.NoError(t, app.db.Where("user_id = ?", user.Id).First(&bound).Error)
	require.NotZero(t, bound.BindingID)
	require.NoError(t, app.db.First(&pending, user.Id).Error)
	require.Equal(t, model.AgencyDurableBillingMode, pending.BillingMode)
	var account model.AgencyFundingAccount
	require.NoError(t, app.db.First(&account, user.Id).Error)
	require.Equal(t, int64(42), account.NonpaidAvailable)
}

func TestProvisioningWorkerPersistsBlockersAndRetries(t *testing.T) {
	app := newAgencyTestApp(t)
	require.NoError(t, app.db.AutoMigrate(&model.User{}, &model.Task{}))
	policy := agencycontract.Policy{DefaultSettlementBPS: 7500, DefaultSalesBPS: 9000, MinSpreadBPS: 500, SalesCapBPS: 30000}
	agency, _, err := app.CreateAgency(1, "blocking-agency", "blocking_operator", policy)
	require.NoError(t, err)
	user := &model.User{Username: "provisioning-blocked", BillingMode: "legacy", AuthVersion: 1}
	require.NoError(t, app.db.Create(user).Error)
	task := &model.Task{UserId: user.Id, TaskID: "upstream-blocker", Status: model.TaskStatusInProgress, Progress: "25%"}
	require.NoError(t, app.db.Create(task).Error)
	job, _, err := app.enqueueProvisioningJob(int64(user.Id), agency.InviteCode, 1, "migration")
	require.NoError(t, err)
	_, err = app.ProcessProvisioningJobs(1)
	require.NoError(t, err)
	var blocked model.AgencyProvisioningJob
	require.NoError(t, app.db.First(&blocked, job.ID).Error)
	require.Equal(t, provisioningBlocked, blocked.Status)
	require.Equal(t, "in_flight_tasks", blocked.BlockReason)
	require.Contains(t, blocked.BlockingTasks, "upstream-blocker")
	require.NoError(t, app.db.Model(&model.Task{}).Where("id = ?", task.ID).Updates(map[string]any{"status": model.TaskStatusSuccess, "progress": "100%"}).Error)
	_, err = app.ProcessProvisioningJobs(1)
	require.NoError(t, err)
	require.NoError(t, app.db.First(&blocked, job.ID).Error)
	require.Equal(t, provisioningCompleted, blocked.Status)
}

func TestProvisioningCancellationReleasesAdmissionBarrier(t *testing.T) {
	app := newAgencyTestApp(t)
	require.NoError(t, app.db.AutoMigrate(&model.User{}, &model.Task{}))
	user := &model.User{Username: "provisioning-cancelled", BillingMode: "legacy", AuthVersion: 1}
	require.NoError(t, app.db.Create(user).Error)
	agency := model.Agency{Code: "cancel-agency", DisplayName: "cancel", Status: AgencyStatusActive, InviteCode: "CANCELINVITE", PriceRevision: 1, StateRevision: 1, Version: 1, CreatedByType: ActorTypeRoot, CreatedByID: 1, CreatedAt: 1, UpdatedAt: 1}
	require.NoError(t, app.db.Create(&agency).Error)
	job, _, err := app.enqueueProvisioningJob(int64(user.Id), agency.InviteCode, 1, "cancel test")
	require.NoError(t, err)
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest("POST", "/agency/api/v1/root/provisioning/"+fmt.Sprint(job.ID)+"/cancel", strings.NewReader(`{"reason":"operator cancelled"}`))
	ctx.Params = gin.Params{{Key: "id", Value: fmt.Sprint(job.ID)}}
	ctx.Set("agency_identity", &Identity{ActorType: ActorTypeRoot, ActorID: 1})
	app.cancelProvisioning(ctx)
	require.Equal(t, 200, recorder.Code)
	var stored model.AgencyProvisioningJob
	require.NoError(t, app.db.First(&stored, job.ID).Error)
	require.Equal(t, provisioningCancelled, stored.Status)
	var storedUser model.User
	require.NoError(t, app.db.First(&storedUser, user.Id).Error)
	require.Equal(t, "legacy", storedUser.BillingMode)
	processed, err := app.ProcessProvisioningJobs(1)
	require.NoError(t, err)
	require.Equal(t, 0, processed)
}

func TestProvisioningFencingTokenPreventsStaleCommit(t *testing.T) {
	app := newAgencyTestApp(t)
	require.NoError(t, app.db.AutoMigrate(&model.User{}, &model.Task{}))
	agency := model.Agency{Code: "fence-agency", DisplayName: "fence", Status: AgencyStatusActive, InviteCode: "FENCEINVITE", PriceRevision: 1, StateRevision: 1, Version: 1, CreatedByType: ActorTypeRoot, CreatedByID: 1, CreatedAt: 1, UpdatedAt: 1}
	require.NoError(t, app.db.Create(&agency).Error)
	user := &model.User{Username: "provisioning-fenced", BillingMode: "legacy", AuthVersion: 1}
	require.NoError(t, app.db.Create(user).Error)
	job, _, err := app.enqueueProvisioningJob(int64(user.Id), agency.InviteCode, 1, "fence test")
	require.NoError(t, err)
	claimed, token, err := app.claimProvisioningJob(job.ID)
	require.NoError(t, err)
	require.True(t, claimed)
	var owned model.AgencyProvisioningJob
	require.NoError(t, app.db.First(&owned, job.ID).Error)
	require.Equal(t, token, owned.FencingToken)
	// A retry owner supersedes the old token. The stale worker must fail before
	// it creates a binding, even though the user remains in provisioning mode.
	require.NoError(t, app.db.Model(&model.AgencyProvisioningJob{}).Where("id = ?", job.ID).Update("fencing_token", token+1).Error)
	err = app.commitProvisioningJob(owned)
	require.Error(t, err)
	var binding model.AgencyActiveUserBinding
	require.ErrorIs(t, app.db.Where("user_id = ?", user.Id).First(&binding).Error, gorm.ErrRecordNotFound)
}

func TestInternalMockChannelsStayHiddenFromAgencyCatalogs(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			if dialect == "sqlite" {
				runAgencyCatalogVisibility(t, newAgencyTestApp(t))
				return
			}
			dsn := strings.TrimSpace(os.Getenv("AGENCY_HUB_TEST_" + strings.ToUpper(dialect) + "_DSN"))
			if os.Getenv("AGENCY_HUB_RUN_EXTERNAL_DB_TESTS") != "1" || dsn == "" {
				t.Skip("isolated external test database is not configured")
			}
			var driver gorm.Dialector = mysql.Open(dsn)
			if dialect == "postgres" {
				driver = postgres.New(postgres.Config{DSN: dsn, PreferSimpleProtocol: true})
			}
			db, err := gorm.Open(driver, &gorm.Config{})
			require.NoError(t, err)
			pool, err := db.DB()
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, pool.Close()) })
			require.NoError(t, model.MigrateAgency(db))
			require.NoError(t, db.AutoMigrate(&model.Channel{}, &model.Ability{}, &model.Model{}, &model.Vendor{}))
			db = db.Begin()
			require.NoError(t, db.Error)
			t.Cleanup(func() { require.NoError(t, db.Rollback().Error) })
			runAgencyCatalogVisibility(t, New(db, db, Config{SalesCapBPS: 30000}))
		})
	}
}

func runAgencyCatalogVisibility(t *testing.T, app *App) {
	t.Helper()
	// External engines migrate before the rollback-only fixture transaction.
	if app.db.Dialector.Name() == "sqlite" {
		require.NoError(t, app.db.AutoMigrate(&model.Channel{}, &model.Ability{}, &model.Model{}, &model.Vendor{}))
	}
	publicChannel := model.Channel{Name: "public-deepseek", Type: 1, Key: "unused", Status: common.ChannelStatusEnabled}
	require.NoError(t, app.db.Create(&publicChannel).Error)
	mockChannel := model.Channel{Name: "model-mock-deepseek", Type: 1, Key: "unused", Status: common.ChannelStatusEnabled}
	require.NoError(t, app.db.Create(&mockChannel).Error)
	publicMock := model.Channel{Name: "  MoCk-custom", Type: 1, Key: "unused", Status: common.ChannelStatusEnabled}
	require.NoError(t, app.db.Create(&publicMock).Error)
	disabled := model.Channel{Name: "disabled-upstream", Type: 1, Key: "unused", Status: common.ChannelStatusManuallyDisabled}
	require.NoError(t, app.db.Create(&disabled).Error)
	abilities := []model.Ability{
		{Group: "default", Model: "glm-5.3", ChannelId: publicChannel.Id, Enabled: true},
		{Group: "default", Model: "deepseek-v4-flash", ChannelId: publicChannel.Id, Enabled: true},
		{Group: "mock-default", Model: "deepseek-v4-flash", ChannelId: mockChannel.Id, Enabled: true},
		{Group: "mock-default", Model: "model-mock-deepseek", ChannelId: mockChannel.Id, Enabled: true},
		{Group: "mock-default", Model: "doubao-seedance-2-0-fast-260128", ChannelId: mockChannel.Id, Enabled: true},
		{Group: "default", Model: "public-group-mock", ChannelId: publicMock.Id, Enabled: true},
		{Group: "default", Model: "dated-mock", ChannelId: mockChannel.Id, Enabled: true},
		{Group: "default", Model: "disabled-model", ChannelId: disabled.Id, Enabled: true},
		{Group: "default", Model: "disabled-ability", ChannelId: publicChannel.Id, Enabled: false},
		{Group: "default", Model: "deepseek-v4-flash", ChannelId: disabled.Id, Enabled: true},
	}
	for index := range abilities {
		require.NoError(t, app.db.Create(&abilities[index]).Error)
	}
	platformPolicy := agencycontract.PlatformPolicy{
		Revision: 1,
		ModelPrices: []agencycontract.PlatformModelPrice{
			{OriginModelName: "glm-5.3", ChannelCosts: []agencycontract.PlatformChannelCost{{ChannelID: publicChannel.Id, PlatformCostBPS: 5000}}, AgencyCostBPS: 5500, DefaultSalesBPS: 9000},
			{OriginModelName: "deepseek-v4-flash", ChannelCosts: []agencycontract.PlatformChannelCost{{ChannelID: publicChannel.Id, PlatformCostBPS: 3000}, {ChannelID: mockChannel.Id, PlatformCostBPS: 100}}, AgencyCostBPS: 3500, DefaultSalesBPS: 9000},
			{OriginModelName: "model-mock-deepseek", ChannelCosts: []agencycontract.PlatformChannelCost{{ChannelID: mockChannel.Id, PlatformCostBPS: 100}}, AgencyCostBPS: 1500, DefaultSalesBPS: 9000},
			{OriginModelName: "doubao-seedance-2-0-fast-260128", ChannelCosts: []agencycontract.PlatformChannelCost{{ChannelID: mockChannel.Id, PlatformCostBPS: 100}}, AgencyCostBPS: 1500, DefaultSalesBPS: 9000},
		},
	}
	for _, name := range []string{"public-group-mock", "dated-mock", "disabled-model", "disabled-ability", "legacy-without-route"} {
		price := agencycontract.PlatformModelPrice{OriginModelName: name, PlatformCostBPS: 1000, AgencyCostBPS: 1500, DefaultSalesBPS: 9000}
		if name == "disabled-model" {
			price.ChannelCosts = []agencycontract.PlatformChannelCost{{ChannelID: disabled.Id, PlatformCostBPS: 1000}}
		}
		platformPolicy.ModelPrices = append(platformPolicy.ModelPrices, price)
	}
	require.NoError(t, agencycontract.ValidatePlatformPolicy(platformPolicy))
	policyJSON, err := common.Marshal(platformPolicy)
	require.NoError(t, err)
	require.NoError(t, app.db.Create(&model.AgencyPlatformPriceVersion{ID: 1, Revision: 1, PolicyJSON: string(policyJSON), PolicyHash: "test", CreatedByID: 1, CreatedAtMS: 1}).Error)
	require.NoError(t, app.db.Create(&model.AgencyPlatformPriceState{ID: 1, Revision: 1, CurrentVersionID: 1, UpdatedAtMS: 1}).Error)

	catalog, err := LoadPlatformPricingCatalog(app.db)
	require.NoError(t, err)
	catalogModels := make([]string, 0, len(catalog.Items))
	for _, item := range catalog.Items {
		// The editor retains historical prices in its publication payload, but
		// only live routes may become visible choices for any agency role.
		for _, channel := range item.ChannelCosts {
			if channel.Available {
				catalogModels = append(catalogModels, item.OriginModelName)
				break
			}
		}
		for _, cost := range item.ChannelCosts {
			assert.NotEqual(t, mockChannel.Id, cost.ChannelID, "mock channel costs must not leak into the catalog")
		}
	}
	assert.Equal(t, []string{"deepseek-v4-flash", "glm-5.3"}, catalogModels)

	modelsRecorder := httptest.NewRecorder()
	modelsContext, _ := gin.CreateTestContext(modelsRecorder)
	modelsContext.Request = httptest.NewRequest(http.MethodGet, "/agency/api/v1/models", nil)
	app.listPublicModels(modelsContext)
	require.Equal(t, http.StatusOK, modelsRecorder.Code, modelsRecorder.Body.String())
	var modelsResponse struct {
		Data struct {
			Items   []string         `json:"items"`
			Catalog []map[string]any `json:"catalog"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(modelsRecorder.Body.Bytes(), &modelsResponse))
	assert.Equal(t, []string{"deepseek-v4-flash", "glm-5.3"}, modelsResponse.Data.Items)
	assert.Len(t, modelsResponse.Data.Catalog, 2)
	assert.NotContains(t, modelsRecorder.Body.String(), "public-deepseek")
	assert.NotContains(t, modelsRecorder.Body.String(), `"channels"`)

	parentAgencyID := int64(1)
	agency := model.Agency{ID: 99, DisplayName: "internal-mock-test", ParentAgencyID: &parentAgencyID}
	agencyPolicy := agencycontract.Policy{DefaultSettlementBPS: 5000, DefaultSalesBPS: 9000, MinSpreadBPS: 500, SalesCapBPS: 30000}
	salesRecorder := httptest.NewRecorder()
	salesContext, _ := gin.CreateTestContext(salesRecorder)
	salesContext.Request = httptest.NewRequest(http.MethodGet, "/agency/api/v1/pricing/model-sales", nil)
	app.respondModelSales(salesContext, agency, agencyPolicy, false)
	require.Equal(t, http.StatusOK, salesRecorder.Code, salesRecorder.Body.String())
	var salesResponse struct {
		Data struct {
			Items []struct {
				OriginModelName string `json:"origin_model_name"`
				Channels        []struct {
					ChannelID   int    `json:"channel_id"`
					ChannelName string `json:"channel_name"`
				} `json:"channels"`
			} `json:"items"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(salesRecorder.Body.Bytes(), &salesResponse))
	salesModels := make([]string, 0, len(salesResponse.Data.Items))
	for _, item := range salesResponse.Data.Items {
		salesModels = append(salesModels, item.OriginModelName)
		assert.Empty(t, item.Channels)
	}
	assert.ElementsMatch(t, []string{"deepseek-v4-flash", "glm-5.3"}, salesModels)
	assert.NotContains(t, salesRecorder.Body.String(), `"channels"`)
	assert.NotContains(t, salesRecorder.Body.String(), "public-deepseek")
	assert.NotContains(t, salesRecorder.Body.String(), "model-mock")
	assert.NotContains(t, salesRecorder.Body.String(), "doubao-seedance-2-0-fast-260128")

	rootRecorder := httptest.NewRecorder()
	rootContext, _ := gin.CreateTestContext(rootRecorder)
	rootContext.Request = httptest.NewRequest(http.MethodGet, "/agency/api/v1/root/agencies/99/pricing/model-sales", nil)
	app.respondModelSales(rootContext, agency, agencyPolicy, true)
	require.Equal(t, http.StatusOK, rootRecorder.Code, rootRecorder.Body.String())
	assert.Contains(t, rootRecorder.Body.String(), `"channels"`)
	assert.Contains(t, rootRecorder.Body.String(), "public-deepseek")
	assert.NotContains(t, rootRecorder.Body.String(), "model-mock")
	// Direct child-cost editing uses the same live offers, not saved overrides.
	agencyPolicy.DefaultChildCostBPS = 6000
	encoded, err := common.Marshal(agencyPolicy)
	require.NoError(t, err)
	parent := model.Agency{Code: "catalog-parent", InviteCode: "CATALOGP", DisplayName: "catalog parent", Status: AgencyStatusActive}
	require.NoError(t, app.db.Create(&parent).Error)
	parentVersion := model.AgencyPricePolicyVersion{AgencyID: parent.ID, Revision: 1, PolicyJSON: string(encoded), PolicyHash: "catalog-parent"}
	require.NoError(t, app.db.Create(&parentVersion).Error)
	require.NoError(t, app.db.Model(&parent).Update("current_policy_version_id", parentVersion.ID).Error)
	child := model.Agency{Code: "catalog-child", InviteCode: "CATALOGC", DisplayName: "catalog child", ParentAgencyID: &parent.ID, Status: AgencyStatusActive}
	require.NoError(t, app.db.Create(&child).Error)
	childVersion := model.AgencyPricePolicyVersion{AgencyID: child.ID, Revision: 1, PolicyJSON: string(encoded), PolicyHash: "catalog-child"}
	require.NoError(t, app.db.Create(&childVersion).Error)
	require.NoError(t, app.db.Model(&child).Update("current_policy_version_id", childVersion.ID).Error)
	childRecorder := httptest.NewRecorder()
	childContext, _ := gin.CreateTestContext(childRecorder)
	childContext.Request = httptest.NewRequest(http.MethodGet, "/agency/api/v1/children/1/pricing", nil)
	childContext.Params = gin.Params{{Key: "id", Value: stringID(child.ID)}}
	childContext.Set("agency_identity", &Identity{ActorType: ActorTypeOperator, ActorID: 1, AgencyID: &parent.ID})
	app.getChildPricing(childContext)
	require.Equal(t, http.StatusOK, childRecorder.Code, childRecorder.Body.String())
	var childResponse struct {
		Data struct {
			Models []childPricingModel `json:"model_overrides"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(childRecorder.Body.Bytes(), &childResponse))
	childModels := make([]string, 0, len(childResponse.Data.Models))
	for _, item := range childResponse.Data.Models {
		childModels = append(childModels, item.OriginModelName)
	}
	assert.Equal(t, []string{"deepseek-v4-flash", "glm-5.3"}, childModels)
	// Toggling availability changes the offer, not its saved price or history.
	require.NoError(t, app.db.Model(&disabled).Update("status", common.ChannelStatusEnabled).Error)
	activeRecorder := httptest.NewRecorder()
	activeContext, _ := gin.CreateTestContext(activeRecorder)
	activeContext.Request = httptest.NewRequest(http.MethodGet, "/agency/api/v1/pricing/model-sales", nil)
	app.respondModelSales(activeContext, agency, agencyPolicy, false)
	require.Equal(t, http.StatusOK, activeRecorder.Code, activeRecorder.Body.String())
	assert.Contains(t, activeRecorder.Body.String(), "disabled-model")
	for _, name := range []string{"public-group-mock", "dated-mock", "disabled-model", "disabled-ability", "legacy-without-route"} {
		assert.NotContains(t, salesRecorder.Body.String(), name)
		assert.NotContains(t, rootRecorder.Body.String(), name)
	}
	require.NoError(t, app.db.Model(&mockChannel).Update("status", common.ChannelStatusManuallyDisabled).Error)
	catalog, err = LoadPlatformPricingCatalog(app.db)
	require.NoError(t, err)
	for _, item := range catalog.Items {
		for _, channel := range item.ChannelCosts {
			assert.NotEqual(t, mockChannel.Id, channel.ChannelID, "a disabled mock must not reappear as a historical channel cost")
		}
	}
	stored, err := model.LoadAgencyPlatformPolicy(app.db)
	require.NoError(t, err)
	assert.Equal(t, platformPolicy, stored, "visibility must not delete or rewrite historical prices")
}

func TestPlatformPricingCatalogHidesCostForChannelRemappedToAnotherModel(t *testing.T) {
	app := newAgencyTestApp(t)
	require.NoError(t, app.db.AutoMigrate(&model.Channel{}, &model.Ability{}))
	legacyBridge := model.Channel{Name: "legacy-bridge", Type: 1, Key: "unused", Status: common.ChannelStatusEnabled}
	currentH3 := model.Channel{Name: "current-h3", Type: 1, Key: "unused", Status: common.ChannelStatusEnabled}
	require.NoError(t, app.db.Create(&legacyBridge).Error)
	require.NoError(t, app.db.Create(&currentH3).Error)
	require.NoError(t, app.db.Create(&model.Ability{Group: "default", Model: "MiniMax-H3-261013", ChannelId: legacyBridge.Id, Enabled: true}).Error)
	require.NoError(t, app.db.Create(&model.Ability{Group: "default", Model: "MiniMax-H3", ChannelId: currentH3.Id, Enabled: true}).Error)

	policy := agencycontract.PlatformPolicy{
		Revision: 1,
		ModelPrices: []agencycontract.PlatformModelPrice{
			{
				OriginModelName: "MiniMax-H3",
				ChannelCosts: []agencycontract.PlatformChannelCost{
					{ChannelID: legacyBridge.Id, PlatformCostBPS: 10000},
					{ChannelID: currentH3.Id, PlatformCostBPS: 10000},
				},
				AgencyCostBPS:   10000,
				DefaultSalesBPS: 10000,
			},
		},
	}
	encoded, err := common.Marshal(policy)
	require.NoError(t, err)
	require.NoError(t, app.db.Create(&model.AgencyPlatformPriceVersion{ID: 1, Revision: 1, PolicyJSON: string(encoded), PolicyHash: "test", CreatedByID: 1, CreatedAtMS: 1}).Error)
	require.NoError(t, app.db.Create(&model.AgencyPlatformPriceState{ID: 1, Revision: 1, CurrentVersionID: 1, UpdatedAtMS: 1}).Error)

	catalog, err := LoadPlatformPricingCatalog(app.db)
	require.NoError(t, err)
	var h3 *PlatformPricingCatalogRow
	for index := range catalog.Items {
		if catalog.Items[index].OriginModelName == "MiniMax-H3" {
			h3 = &catalog.Items[index]
			break
		}
	}
	require.NotNil(t, h3)
	require.Len(t, h3.ChannelCosts, 1)
	assert.Equal(t, currentH3.Id, h3.ChannelCosts[0].ChannelID)
	assert.NotContains(t, h3.ChannelNames, legacyBridge.Name)
}

func TestPlatformPricingCatalogUsesEmptyArraysForUnavailableModel(t *testing.T) {
	app := newAgencyTestApp(t)
	require.NoError(t, app.db.AutoMigrate(&model.Channel{}, &model.Ability{}))
	policy := agencycontract.PlatformPolicy{Revision: 1, ModelPrices: []agencycontract.PlatformModelPrice{
		{OriginModelName: "unavailable-model", AgencyCostBPS: 9000, DefaultSalesBPS: 10000},
	}}
	encoded, err := common.Marshal(policy)
	require.NoError(t, err)
	require.NoError(t, app.db.Create(&model.AgencyPlatformPriceVersion{ID: 1, Revision: 1, PolicyJSON: string(encoded), PolicyHash: "test", CreatedByID: 1, CreatedAtMS: 1}).Error)
	require.NoError(t, app.db.Create(&model.AgencyPlatformPriceState{ID: 1, Revision: 1, CurrentVersionID: 1, UpdatedAtMS: 1}).Error)
	catalog, err := LoadPlatformPricingCatalog(app.db)
	require.NoError(t, err)
	require.Len(t, catalog.Items, 1)
	encoded, err = common.Marshal(catalog.Items[0])
	require.NoError(t, err)
	assert.Contains(t, string(encoded), `"channel_names":[]`)
	assert.Contains(t, string(encoded), `"channel_costs":[]`)
}
