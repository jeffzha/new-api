package agencyhub

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/agencycontract"
	"gorm.io/gorm"
)

type OpsPriceSnapshot struct {
	AgencyID    int64                      `json:"agencyId"`
	Revision    int64                      `json:"revision"`
	Fingerprint string                     `json:"fingerprint"`
	RawPolicy   agencycontract.Policy      `json:"rawPolicy"`
	Policy      agencycontract.Policy      `json:"policy"`
	Customers   []OpsCustomerSalesOverride `json:"customers"`
}

// ReadOpsPriceSnapshot reads one agency only. Call inside a repeatable-read
// transaction when exporting; writers hold the same agency lock as the UI.
func ReadOpsPriceSnapshot(db *gorm.DB, agencyID int64) (OpsPriceSnapshot, error) {
	app := &App{db: db, config: Config{SalesCapBPS: agencycontract.DefaultSalesCapBPS}}
	agency, policy, err := app.loadAgencyPolicy(agencyID)
	if err != nil {
		return OpsPriceSnapshot{}, err
	}
	var rows []model.AgencyCustomerSalesOverride
	if err := db.Where("agency_id = ?", agencyID).Order("user_id, model_key").Find(&rows).Error; err != nil {
		return OpsPriceSnapshot{}, err
	}
	// Include even inactive/historical overrides in CAS; do not erase them on
	// the basis of an incomplete source fingerprint.
	effective, err := app.effectiveAgencyPolicy(agency, policy)
	if err != nil {
		return OpsPriceSnapshot{}, err
	}
	fingerprint, err := opsPriceFingerprint(agency, policy, effective, rows)
	if err != nil {
		return OpsPriceSnapshot{}, err
	}
	snapshot := OpsPriceSnapshot{AgencyID: agencyID, Revision: agency.PriceRevision,
		Fingerprint: fingerprint, RawPolicy: policy,
		Customers: []OpsCustomerSalesOverride{}}
	snapshot.Policy = effective
	var bindings []model.AgencyActiveUserBinding
	if err := db.Where("agency_id = ?", agencyID).Find(&bindings).Error; err != nil {
		return OpsPriceSnapshot{}, err
	}
	active := make(map[int64]bool, len(bindings))
	for _, row := range bindings {
		active[row.UserID] = true
	}
	for _, row := range rows {
		if active[row.UserID] {
			snapshot.Customers = append(snapshot.Customers, OpsCustomerSalesOverride{
				UserID: row.UserID, OriginModelName: row.OriginModelName, SalesBPS: row.SalesBPS})
		}
	}
	return snapshot, nil
}

func opsPriceFingerprint(agency model.Agency, policy, effective agencycontract.Policy, rows []model.AgencyCustomerSalesOverride) (string, error) {
	body, err := common.Marshal(map[string]any{"agency": agency, "policy": policy, "effective": effective, "customers": rows})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(body)), nil
}

type inheritedPrice struct {
	AgencyID int64  `json:"agencyId"`
	Before   string `json:"before"`
	After    string `json:"after"`
}

// The same locked rows and the same fingerprint contract as a single bridge
// read, but batch the policy and customer lookups for a whole affected level.
func opsPriceFingerprints(tx *gorm.DB, agencies []model.Agency) (map[int64]string, error) {
	if len(agencies) == 0 {
		return nil, nil
	}
	platform, err := model.LoadAgencyPlatformPolicy(tx)
	if err != nil {
		return nil, err
	}
	out := make(map[int64]string, len(agencies))
	for batch := range slices.Chunk(agencies, 250) {
		ids, versions := make([]int64, len(batch)), make([]int64, len(batch))
		for i, a := range batch {
			ids[i], versions[i] = a.ID, a.CurrentPolicyVersionID
		}
		var policies []model.AgencyPricePolicyVersion
		if err := tx.Where("id IN ?", versions).Find(&policies).Error; err != nil {
			return nil, err
		}
		byID := make(map[int64]model.AgencyPricePolicyVersion, len(policies))
		for _, p := range policies {
			byID[p.ID] = p
		}
		var rows []model.AgencyCustomerSalesOverride
		if err := tx.Where("agency_id IN ?", ids).Order("agency_id, user_id, model_key").Find(&rows).Error; err != nil {
			return nil, err
		}
		customers := make(map[int64][]model.AgencyCustomerSalesOverride)
		for _, r := range rows {
			customers[r.AgencyID] = append(customers[r.AgencyID], r)
		}
		for _, a := range batch {
			p, ok := byID[a.CurrentPolicyVersionID]
			if !ok || p.AgencyID != a.ID {
				return nil, errors.New("agency pricing path is incomplete")
			}
			var raw agencycontract.Policy
			if err := common.UnmarshalJsonStr(p.PolicyJSON, &raw); err != nil {
				return nil, err
			}
			raw.Revision = p.Revision
			effective := agencycontract.ConfirmedModelPolicy(raw, platform)
			if a.ParentAgencyID == nil {
				effective, err = agencycontract.ApplyPlatformPolicyForAgency(raw, platform, a.ID)
				if err != nil {
					return nil, err
				}
			}
			prices := customers[a.ID]
			if prices == nil {
				prices = []model.AgencyCustomerSalesOverride{}
			}
			out[a.ID], err = opsPriceFingerprint(a, raw, effective, prices)
			if err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

func inheritedPriceChanges(tx *gorm.DB, before map[int64]string) ([]inheritedPrice, error) {
	if len(before) == 0 {
		return nil, nil
	}
	ids := make([]int64, 0, len(before))
	for id := range before {
		ids = append(ids, id)
	}
	var agencies []model.Agency
	if err := tx.Where("id IN ?", ids).Order("id ASC").Find(&agencies).Error; err != nil {
		return nil, err
	}
	if len(agencies) != len(before) {
		return nil, agencycontract.ErrPolicyRevision
	}
	after, err := opsPriceFingerprints(tx, agencies)
	if err != nil {
		return nil, err
	}
	var changes []inheritedPrice
	for _, a := range agencies {
		if before[a.ID] != after[a.ID] {
			changes = append(changes, inheritedPrice{AgencyID: a.ID, Before: before[a.ID], After: after[a.ID]})
		}
	}
	return changes, nil
}
