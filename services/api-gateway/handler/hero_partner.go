package handler

import (
	"context"
	"errors"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
)

// Only status metadata is shared with the referring Hero. Document files remain private.
func (a *heroesAPI) populateHeroPartner(ctx context.Context, driver string, out gin.H) error {
	passenger, err := a.driverRequirements(ctx, driver)
	if err != nil {
		return err
	}
	var wheel, purpose string
	var firstOnline *time.Time
	out["verificationNotice"] = ""
	err = a.pool.QueryRow(ctx, `SELECT COALESCE(p.wheel_type,''),COALESCE(p.purpose,''),o.first_online_at FROM users u LEFT JOIN logistics_partner_profiles p ON p.driver_id=u.id LEFT JOIN driver_first_online o ON o.driver_id=u.id WHERE u.id=$1::uuid`, driver).Scan(&wheel, &purpose, &firstOnline)
	if err != nil {
		return err
	}
	if firstOnline != nil {
		out["drivingSince"] = firstOnline
	}
	if wheel != "" {
		out["wheelType"], out["purpose"] = wheel, purpose
	}
	if purpose == "" || purpose == "rides" {
		out["partnerType"] = "driver"
		if passenger != nil {
			out["requirements"] = passenger
		}
		return nil
	}
	if err != nil {
		return err
	}
	out["wheelType"], out["purpose"] = wheel, purpose
	out["partnerType"] = "dispatch_rider"
	if purpose == "rides_and_packages" {
		out["partnerType"] = "driver_and_dispatch"
	}
	// Use the partner's market, an existing review's market, or the sole configured
	// market. Never choose arbitrarily between different markets' requirements.
	var documents []string
	err = a.pool.QueryRow(ctx, `WITH market AS (
 SELECT COALESCE(driver_market_at(l.location),
 (SELECT q.market_code FROM logistics_partner_reviews r JOIN logistics_requirement_policies q ON q.version=r.policy_version WHERE r.driver_id=$1::uuid ORDER BY r.reviewed_at DESC LIMIT 1),
 (SELECT min(q.market_code) FROM logistics_requirement_policies q WHERE q.wheel_type=$2 AND q.purpose=$3 HAVING count(DISTINCT q.market_code)=1)) code
 FROM users u LEFT JOIN driver_live_locations l ON l.driver_id=u.id WHERE u.id=$1::uuid)
 SELECT q.required_documents FROM logistics_requirement_policies q,market WHERE q.market_code=market.code AND q.wheel_type=$2 AND q.purpose=$3
 AND q.version=(SELECT max(newer.version) FROM logistics_requirement_policies newer WHERE newer.market_code=q.market_code AND newer.wheel_type=q.wheel_type AND newer.purpose=q.purpose) AND q.enabled`, driver, wheel, purpose).Scan(&documents)
	if errors.Is(err, pgx.ErrNoRows) {
		out["verificationNotice"] = "Delivery verification requirements are not available yet."
		// Identity is always required; passenger requirements are not a substitute.
		for _, r := range passenger {
			if r.Type == "identity" {
				out["requirements"] = []heroRequirement{r}
			}
		}
		return nil
	}
	if err != nil {
		return err
	}
	requirements := []heroRequirement{}
	if purpose == "rides_and_packages" {
		requirements = append(requirements, passenger...)
	} else {
		for _, r := range passenger {
			if r.Type == "identity" {
				requirements = append(requirements, r)
			}
		}
	}
	for _, kind := range documents {
		var status, reason string
		var days *int
		if kind == "vehicle_inspection" {
			err = a.pool.QueryRow(ctx, `SELECT CASE WHEN i.vehicle_revision=v.inspection_revision THEN i.status ELSE 'required' END FROM driver_inspections_records i JOIN driver_vehicle_records v ON v.id=i.vehicle_id WHERE v.id=selected_driver_vehicle($1::uuid) ORDER BY i.created_at DESC,i.id DESC LIMIT 1`, driver).Scan(&status)
		} else {
			err = a.pool.QueryRow(ctx, `SELECT CASE WHEN status='approved' AND expires_at<=now() THEN 'expired' ELSE status END,COALESCE(rejection_reason,''),GREATEST(0,floor(extract(epoch FROM (now()-submitted_at))/86400))::int FROM driver_documents WHERE driver_id=$1::uuid AND type=$2 ORDER BY submitted_at DESC,id DESC LIMIT 1`, driver, kind).Scan(&status, &reason, &days)
		}
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		item := heroRequirement{Type: kind, Status: heroRequirementStatus(status)}
		if item.Status == "rejected" {
			item.Reason = reason
		}
		if item.Status == "in_review" {
			item.SentDaysAgo = days
		}
		found := false
		for i, r := range requirements {
			if r.Type == kind {
				requirements[i] = item
				found = true
				break
			}
		}
		if !found {
			requirements = append(requirements, item)
		}
	}
	if passenger != nil {
		out["requirements"] = requirements
	}
	return nil
}
