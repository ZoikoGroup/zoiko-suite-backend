package domain

import (
	"errors"
	"strings"
	"time"
)

// LEG-11: territory / encumbrance review flags and the backfill of IP assets that predate the newer model.
//
// A review flag says register data needs a person's attention. It is never a finding: whether a right is infringed,
// valid or properly encumbered is outside what this register decides (spec 13: no automated determination of
// infringement, validity or title disputes), and every flag says it rests on REGISTER_DATA_ONLY.

// IPBackfillVersion is the shape the backfill brings an asset up to. A later shape is a new version, so an asset
// backfilled under an earlier one is brought up again rather than skipped.
const IPBackfillVersion = 1

// Review flag reasons, as they appear in the event detail.
const (
	ReviewTerritoryLapsed         = "TERRITORY_LAPSED"
	ReviewTerritoryRefused        = "TERRITORY_REFUSED"
	ReviewTerritoryNotRecorded    = "TERRITORY_NOT_RECORDED"
	ReviewNoGrantedCoverage       = "NO_GRANTED_COVERAGE"
	ReviewLicenceTerritoryGap     = "LICENCE_TERRITORY_NOT_GRANTED"
	ReviewEncumbranceOnEndedAsset = "ENCUMBRANCE_ON_ENDED_ASSET"
	ReviewEncumbranceRenewal      = "ENCUMBRANCE_RENEWAL_WINDOW"
	ReviewEncumbrancePeriodic     = "ENCUMBRANCE_PERIODIC_REVIEW"
	ReviewLicencePastEnd          = "LICENCE_PAST_END_DATE"
	ReviewLicenceOnEndedAsset     = "LICENCE_ON_ENDED_ASSET"
)

// IPReviewBasis is what every review flag rests on.
const IPReviewBasis = "REGISTER_DATA_ONLY"

// Backfill territory bases.
const (
	BackfillTerritoryDerived        = "DERIVED_FROM_JURISDICTION"
	BackfillTerritoryAlready        = "ALREADY_RECORDED"
	BackfillTerritoryNoJurisdiction = "NO_JURISDICTION"
	BackfillTerritoryNotACode       = "JURISDICTION_NOT_A_TERRITORY_CODE"
	BackfillTerritoryAssetFinal     = "ASSET_FINAL"
)

var (
	ErrIPBackfillReasonRequired = errors.New("reason is required: a backfill is run for a stated reason")
	ErrIPBackfillLimit          = errors.New("limit must be between 1 and 1000")
	ErrIPBackfillEntity         = errors.New("legal_entity_id is required")
)

// IPBackfillMark records what the backfill did to one asset.
type IPBackfillMark struct {
	MarkID          string `json:"mark_id"`
	AssetID         string `json:"asset_id"`
	BackfillVersion int    `json:"backfill_version"`
	TerritoryBasis  string `json:"territory_basis"`
	TerritoryID     string `json:"territory_id,omitempty"`
	// OwnershipStatus is RECORDED, or UNVERIFIED: no ownership history exists and none was made up, so the owner
	// shown is the owning legal entity (LEGAL_ENTITY_DEFAULT).
	OwnershipStatus string `json:"ownership_status"`
	// ClassesStatus is RECORDED, UNVERIFIED (applicable, nothing recorded) or NOT_APPLICABLE.
	ClassesStatus string `json:"classes_status"`
	// Both checks are always NOT_CHECKED: the backfill asks no office, security register or rules service.
	TerritoryCodeCheck  string    `json:"territory_code_check"`
	OfficeRegisterCheck string    `json:"office_register_check"`
	Reason              string    `json:"reason"`
	BackfilledBy        string    `json:"backfilled_by"`
	BackfilledAt        time.Time `json:"backfilled_at"`
}

// BackfillIPAssetRequest backfills one asset.
type BackfillIPAssetRequest struct {
	Reason string `json:"reason"`
}

func (r *BackfillIPAssetRequest) Validate() error {
	r.Reason = strings.TrimSpace(r.Reason)
	if r.Reason == "" {
		return ErrIPBackfillReasonRequired
	}
	return nil
}

// BackfillIPAssetsRequest backfills a legal entity's assets that have no mark for the current version, oldest first.
type BackfillIPAssetsRequest struct {
	LegalEntityID string `json:"legal_entity_id"`
	Reason        string `json:"reason"`
	// Limit is how many assets one call handles (default 200, at most 1000); call again until remaining is 0.
	Limit int `json:"limit,omitempty"`
	// DryRun reports what would be done and writes nothing.
	DryRun bool `json:"dry_run,omitempty"`
}

func (r *BackfillIPAssetsRequest) Validate() error {
	r.LegalEntityID, r.Reason = strings.TrimSpace(r.LegalEntityID), strings.TrimSpace(r.Reason)
	switch {
	case r.LegalEntityID == "":
		return ErrIPBackfillEntity
	case r.Reason == "":
		return ErrIPBackfillReasonRequired
	case r.Limit < 0 || r.Limit > 1000:
		return ErrIPBackfillLimit
	}
	if r.Limit == 0 {
		r.Limit = 200
	}
	return nil
}

// IPBackfillResult is the outcome of a backfill call.
type IPBackfillResult struct {
	BackfillVersion int  `json:"backfill_version"`
	DryRun          bool `json:"dry_run"`
	Processed       int  `json:"processed"`
	// Remaining counts the entity's assets still without a mark for this version after the call.
	Remaining int              `json:"remaining"`
	Assets    []IPBackfillMark `json:"assets"`
}

// IPBackfillStatus summarises an entity's backfill progress.
type IPBackfillStatus struct {
	BackfillVersion int `json:"backfill_version"`
	Total           int `json:"total_assets"`
	Backfilled      int `json:"backfilled"`
	Pending         int `json:"pending"`
	// OwnershipUnverified and ClassesUnverified count backfilled assets whose ownership or classes are still not on record.
	OwnershipUnverified int `json:"ownership_unverified"`
	ClassesUnverified   int `json:"classes_unverified"`
}

