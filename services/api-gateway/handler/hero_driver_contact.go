package handler

import (
	"errors"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Contact details are available only for the signed-in Hero's referrals or
// contacts they added themselves. Driver lists continue to mask phone numbers.
func (a *heroesAPI) driverContact(c *gin.Context) {
	id := c.Param("id")
	if uuid.Validate(id) != nil {
		driverError(c, 404, "driver_not_found", "Partner was not found")
		return
	}
	var phone string
	err := a.pool.QueryRow(c.Request.Context(), `
		SELECT COALESCE(u.phone_e164,'') FROM heroes_all_referrals r
		JOIN users u ON u.id=r.driver_id
		WHERE r.id=$1::uuid AND r.hero_id=$2::uuid
		UNION ALL
		SELECT phone FROM heroes_driver_leads WHERE id=$1::uuid AND hero_id=$2::uuid
		LIMIT 1`, id, heroID(c)).Scan(&phone)
	if errors.Is(err, pgx.ErrNoRows) {
		driverError(c, 404, "driver_not_found", "Partner was not found")
		return
	}
	if err != nil {
		heroFailure(c)
		return
	}
	phone, valid := normalizePhone(phone)
	if !valid {
		driverError(c, 404, "contact_unavailable", "No callable phone number is available for this partner")
		return
	}
	heroData(c, gin.H{"phone": phone})
}
