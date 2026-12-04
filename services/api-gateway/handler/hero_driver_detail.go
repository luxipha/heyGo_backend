package handler

import (
	"context"
	"errors"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/luxipha/heyGo_backend/shared/driverstate"
	"github.com/luxipha/heyGo_backend/shared/referrals"
)

// What a Hero sees of one registration requirement. No document files or
// metadata are ever included.
type heroRequirement struct {
	Type        string `json:"type"`
	Status      string `json:"status"`
	Optional    bool   `json:"optional,omitempty"`
	Reason      string `json:"reason,omitempty"`
	SentDaysAgo *int   `json:"sentDaysAgo,omitempty"`
}

func heroRequirementStatus(status string) string {
	switch status {
	case "approved", "completed":
		return "approved"
	case "pending", "under_review", "report_received":
		return "in_review"
	case "rejected", "failed":
		return "rejected"
	case "expired":
		return "expired"
	}
	return "missing"
}

// driverRequirements follows the admin's requirement settings: items switched
// off are absent and optional ones are marked. It returns nil for a driver who
// has claimed a code but does not have the driver role yet.
func (a *heroesAPI) driverRequirements(ctx context.Context, driver string) ([]heroRequirement, error) {
	state, err := driverstate.Read(ctx, a.pool, driver)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	type document struct {
		reason    string
		submitted time.Time
	}
	documents := map[string]document{}
	rows, err := a.pool.Query(ctx, `SELECT DISTINCT ON (type) type,COALESCE(rejection_reason,''),submitted_at FROM driver_documents WHERE driver_id=$1::uuid ORDER BY type,submitted_at DESC,id DESC`, driver)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var kind string
		var d document
		if err = rows.Scan(&kind, &d.reason, &d.submitted); err != nil {
			return nil, err
		}
		documents[kind] = d
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	var identityReason string
	err = a.pool.QueryRow(ctx, `SELECT COALESCE(manual_verification_reason,'') FROM driver_profiles WHERE driver_id=$1::uuid`, driver).Scan(&identityReason)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	result := make([]heroRequirement, 0, len(state.Requirements))
	for _, r := range state.Requirements {
		item := heroRequirement{Type: r.Type, Status: heroRequirementStatus(r.Status), Optional: r.Mode == driverstate.ModeOptional}
		d, sent := documents[r.Type]
		if r.Type == "manual_identity" {
			item.Type = "identity"
			d.reason = identityReason
		}
		if item.Status == "rejected" {
			item.Reason = d.reason
		}
		if item.Status == "in_review" && sent {
			days := max(0, int(time.Since(d.submitted).Hours()/24))
			item.SentDaysAgo = &days
		}
		result = append(result, item)
	}
	return result, nil
}

// driverDetail serves one of the signed-in Hero's linked drivers. :id is the
// referral id from GET /heroes/drivers.
func (a *heroesAPI) driverDetail(c *gin.Context) {
	ctx := c.Request.Context()
	notFound := func() { driverError(c, 404, "driver_not_found", "Driver not found") }
	referral, err := uuid.Parse(c.Param("id"))
	if err != nil {
		notFound()
		return
	}
	var driver string
	err = a.pool.QueryRow(ctx, `SELECT driver_id::text FROM heroes_all_referrals WHERE id=$1::uuid AND hero_id=$2::uuid`, referral.String(), heroID(c)).Scan(&driver)
	if errors.Is(err, pgx.ErrNoRows) {
		notFound()
		return
	}
	if err != nil {
		heroFailure(c)
		return
	}
	var vehicle string
	var drivingSince, lastTrip, insuranceRenews *time.Time
	var weekTrips int
	var rating *float64
	// Trip exclusions match referrals.ProgressSQL; the rating matches rider_home.go.
	err = a.pool.QueryRow(ctx, `WITH driven AS (SELECT t.completed_at FROM trips t WHERE t.assigned_driver_id=$1::uuid AND t.status='completed' AND t.rider_id IS DISTINCT FROM t.assigned_driver_id
 AND NOT EXISTS(SELECT 1 FROM simulation_participants sp WHERE sp.actor_user_id=t.rider_id OR sp.actor_user_id=t.assigned_driver_id))
 SELECT COALESCE((SELECT BTRIM(CONCAT_WS(' ',v.make,v.model)) FROM driver_vehicles v WHERE v.driver_id=$1::uuid),''),
 (SELECT first_online_at FROM driver_first_online WHERE driver_id=$1::uuid),
 (SELECT max(completed_at) FROM driven),
 (SELECT count(*) FROM driven WHERE completed_at>=now()-interval '7 days'),
 (SELECT ROUND(AVG(r.rating),2)::float8 FROM trip_ratings r JOIN trips rated ON rated.id=r.trip_id WHERE r.subject_id=$1::uuid AND r.actor_id=rated.rider_id AND rated.assigned_driver_id=$1::uuid AND rated.status='completed'),
 (SELECT CASE WHEN d.status='approved' AND d.expires_at>now() THEN d.expires_at END FROM driver_documents d WHERE d.driver_id=$1::uuid AND d.type='auto_insurance' ORDER BY d.submitted_at DESC,d.id DESC LIMIT 1)`, driver).Scan(&vehicle, &drivingSince, &lastTrip, &weekTrips, &rating, &insuranceRenews)
	if err != nil {
		heroFailure(c)
		return
	}
	result := gin.H{"weekTrips": weekTrips}
	if vehicle != "" {
		result["vehicle"] = vehicle
	}
	if drivingSince != nil {
		result["drivingSince"] = drivingSince
	}
	if lastTrip != nil {
		result["lastTrip"] = lastTrip
	}
	if rating != nil {
		result["rating"] = *rating
	}
	if insuranceRenews != nil {
		result["insuranceRenews"] = insuranceRenews
	}
	requirements, err := a.driverRequirements(ctx, driver)
	if err != nil {
		heroFailure(c)
		return
	}
	if requirements != nil {
		result["requirements"] = requirements
	}
	all, err := referrals.ListReferralStages(ctx, a.pool, heroID(c), referral.String())
	if err != nil {
		heroFailure(c)
		return
	}
	stages := make([]referrals.StageProgress, 0, len(all))
	for _, s := range all {
		s.DriverID, s.DriverPhone, s.DriverNameSource, s.ApprovedBy = "", "", "", nil
		if s.Position > 0 {
			stages = append(stages, s)
			continue
		}
		status := "waiting"
		switch {
		case s.PaidAt != nil:
			status = "paid"
		case s.CreditedAt != nil:
			status = "earned"
		case s.QualifiedAt != nil:
			status = "qualified"
		}
		result["activation"] = gin.H{"rewardKobo": s.RewardKobo, "status": status}
	}
	if len(stages) > 0 {
		result["stages"] = stages
	}
	heroData(c, result)
}
