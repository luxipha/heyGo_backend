package handler

import (
	"errors"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	gatewayauth "github.com/luxipha/heyGo_backend/services/api-gateway/auth"
)

// Derive the identity from the authenticated account, never from request input.
func (a *interstateAPI) linkIntentPhone(c *gin.Context) (string, bool) {
	user, ok := gatewayauth.CurrentUser(c)
	if !ok || user.ID == "" {
		driverError(c, 401, "authentication_required", "Verify your phone to save this trip.")
		return "", false
	}
	var phone string
	err := a.pool.QueryRow(c.Request.Context(), `SELECT phone_e164 FROM users WHERE id=$1::uuid AND active AND phone_verified_at IS NOT NULL AND phone_e164 IS NOT NULL`, user.ID).Scan(&phone)
	if errors.Is(err, pgx.ErrNoRows) {
		driverError(c, 403, "phone_verification_required", "Verify your phone to save this trip.")
		return "", false
	}
	if err != nil {
		interstateFail(c, err)
		return "", false
	}
	return gatewayauth.TokenHash(phone), true
}

// POST /t/{code} is a selection only. Login OTP supplies the authenticated phone.
// No Rider enrollment, booking or payment is performed by this endpoint.
func (a *interstateAPI) saveLinkIntent(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	hash, ok := a.linkIntentPhone(c)
	if !ok {
		return
	}
	code := strings.ToUpper(c.Param("trackingCode"))
	var body struct {
		Seats int `json:"seats"`
	}
	if !isInterstateShareCode(code) || c.ShouldBindJSON(&body) != nil || body.Seats < 1 || body.Seats > 6 {
		driverError(c, 400, "invalid_interstate_selection", "Choose between 1 and 6 seats.")
		return
	}
	policy, err := readInterstatePolicy(c.Request.Context(), a.pool)
	if err != nil {
		interstateFail(c, err)
		return
	}
	if !policy.Enabled {
		driverError(c, 409, "interstate_closed", "This trip is no longer available.")
		return
	}
	user, _ := gatewayauth.CurrentUser(c)
	id := uuid.NewString()
	var expiry time.Time
	// Revalidate current availability; saving does not lock or consume capacity.
	err = a.pool.QueryRow(c.Request.Context(), `INSERT INTO interstate_link_intents(user_id,id,trip_id,phone_hash,seats,expires_at,created_at)
 SELECT $1::uuid,$2::uuid,t.id,$3::text,$4::integer,LEAST(t.depart_at,$5::timestamptz + INTERVAL '7 days'),$5::timestamptz
 FROM interstate_trips t WHERE t.share_code=$6 AND t.status='open' AND t.requests_open AND t.depart_at>$5::timestamptz
 AND EXISTS(SELECT 1 FROM driver_eligibility e WHERE e.driver_id=t.driver_id AND e.eligible_to_drive)
 AND t.seats-COALESCE((SELECT SUM(b.seats) FROM interstate_bookings b WHERE b.trip_id=t.id AND b.status='confirmed'),0)>=$4::integer
 ON CONFLICT(user_id) DO UPDATE SET id=EXCLUDED.id,trip_id=EXCLUDED.trip_id,phone_hash=EXCLUDED.phone_hash,seats=EXCLUDED.seats,expires_at=EXCLUDED.expires_at,created_at=EXCLUDED.created_at
 RETURNING expires_at`, user.ID, id, hash, body.Seats, a.clock(), code).Scan(&expiry)
	if errors.Is(err, pgx.ErrNoRows) {
		driverError(c, 409, "interstate_selection_unavailable", "These seats are no longer available. Refresh the trip.")
		return
	}
	if err != nil {
		interstateFail(c, err)
		return
	}
	heroData(c, gin.H{"id": id, "code": code, "seats": body.Seats, "expiresAt": expiry})
}

func (a *interstateAPI) pendingLinkIntent(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	hash, ok := a.linkIntentPhone(c)
	if !ok {
		return
	}
	user, _ := gatewayauth.CurrentUser(c)
	var id, code string
	var seats int
	var expiry time.Time
	err := a.pool.QueryRow(c.Request.Context(), `SELECT i.id::text,t.share_code,i.seats,i.expires_at FROM interstate_link_intents i JOIN interstate_trips t ON t.id=i.trip_id WHERE i.user_id=$1::uuid AND i.phone_hash=$2 AND i.expires_at>$3`, user.ID, hash, a.clock()).Scan(&id, &code, &seats, &expiry)
	if errors.Is(err, pgx.ErrNoRows) {
		heroData(c, gin.H{"intent": nil})
		return
	}
	if err != nil {
		interstateFail(c, err)
		return
	}
	heroData(c, gin.H{"intent": gin.H{"id": id, "code": code, "seats": seats, "expiresAt": expiry}})
}

// Acknowledge the exact selection, so an old app response cannot erase a newer one.
func (a *interstateAPI) dismissLinkIntent(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	hash, ok := a.linkIntentPhone(c)
	if !ok {
		return
	}
	id, err := uuid.Parse(c.Param("intentID"))
	if err != nil {
		driverError(c, 400, "invalid_interstate_selection", "This selection could not be cleared.")
		return
	}
	user, _ := gatewayauth.CurrentUser(c)
	_, err = a.pool.Exec(c.Request.Context(), `DELETE FROM interstate_link_intents WHERE user_id=$1::uuid AND id=$2::uuid AND phone_hash=$3`, user.ID, id, hash)
	if err != nil {
		interstateFail(c, err)
		return
	}
	heroData(c, gin.H{"cleared": true})
}
