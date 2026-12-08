package handler

import (
	"context"
	"time"

	"github.com/gin-gonic/gin"
)

// Only status metadata is shared with the referring Hero. Document files remain private.
//
// Every partner (car, motorbike or bicycle) has one checklist that follows the
// vehicle type (migration 166), so the requirements are the same ones the
// partner and Admin see. partnerType still tells the Hero what the partner does.
func (a *heroesAPI) populateHeroPartner(ctx context.Context, driver string, out gin.H) error {
	requirements, err := a.driverRequirements(ctx, driver)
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
	switch purpose {
	case "packages":
		out["partnerType"] = "dispatch_rider"
	case "rides_and_packages":
		out["partnerType"] = "driver_and_dispatch"
	default:
		out["partnerType"] = "driver"
	}
	if requirements != nil {
		out["requirements"] = requirements
	}
	return nil
}
