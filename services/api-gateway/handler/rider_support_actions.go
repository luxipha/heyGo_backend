package handler

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/luxipha/heyGo_backend/shared/contracts"
	"github.com/luxipha/heyGo_backend/shared/messaging"
)

func (a *supportAPI) userStatus(c *gin.Context) {
	owner, _, ok := supportActor(c)
	if !ok {
		return
	}
	id, ok := supportCaseID(c)
	if !ok {
		return
	}
	var body struct {
		Action string `json:"action"`
	}
	if c.ShouldBindJSON(&body) != nil || (body.Action != "close" && body.Action != "reopen") {
		driverError(c, 400, "invalid_action", "Choose close or reopen")
		return
	}
	tx, err := a.pool.Begin(c.Request.Context())
	if err != nil {
		accountError(c)
		return
	}
	defer tx.Rollback(c.Request.Context())
	var current string
	err = tx.QueryRow(c.Request.Context(), `SELECT status FROM support_cases WHERE id=$1::UUID AND opened_by=$2::UUID FOR UPDATE`, id, owner).Scan(&current)
	if errors.Is(err, pgx.ErrNoRows) {
		driverError(c, 404, "case_not_found", "Request not found")
		return
	}
	if err != nil {
		accountError(c)
		return
	}
	target := "closed"
	if body.Action == "reopen" {
		target = "open"
	}
	if current != target {
		_, err = tx.Exec(c.Request.Context(), `UPDATE support_cases SET status=$3,updated_at=NOW() WHERE id=$1::UUID AND opened_by=$2::UUID`, id, owner, target)
		if err != nil {
			driverError(c, 409, "case_update_failed", "Could not update this request. Refresh and try again.")
			return
		}

		payload, _ := json.Marshal(gin.H{"caseId": id, "status": target})
		if _, err = messaging.AppendEventTx(c.Request.Context(), tx, owner, "support-case-user-status:"+id+":"+uuid.NewString(), "support.case.updated", payload); err != nil {
			accountError(c)
			return
		}
	}
	if tx.Commit(c.Request.Context()) != nil {
		accountError(c)
		return
	}
	c.JSON(http.StatusOK, contracts.APIResponse{Data: gin.H{"status": target}})
}

func (a *supportAPI) riderPhoto(c *gin.Context) {
	owner := riderAccountOwner(c)
	var key string
	err := a.pool.QueryRow(c.Request.Context(), `SELECT storage_key FROM rider_profile_photos WHERE rider_id=$1::UUID`, owner).Scan(&key)
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(200, contracts.APIResponse{Data: gin.H{"photoUrl": nil}})
		return
	}
	if err != nil {
		accountError(c)
		return
	}
	if a.files == nil {
		driverError(c, 503, "photo_unavailable", "Photo is unavailable")
		return
	}
	url, err := a.files.PresignGet(c.Request.Context(), key, 5*time.Minute)
	if err != nil {
		accountError(c)
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(200, contracts.APIResponse{Data: gin.H{"photoUrl": url}})
}

func (a *supportAPI) saveRiderPhoto(c *gin.Context) {
	owner := riderAccountOwner(c)
	var body struct {
		UploadID string `json:"uploadId"`
	}
	if c.ShouldBindJSON(&body) != nil || uuid.Validate(body.UploadID) != nil {
		driverError(c, 400, "invalid_photo", "Choose a photo first")
		return
	}
	if a.files == nil {
		driverError(c, 503, "photo_unavailable", "Photo upload is unavailable")
		return
	}
	var existing bool
	if err := a.pool.QueryRow(c.Request.Context(), `SELECT EXISTS(SELECT 1 FROM rider_profile_photos WHERE rider_id=$1::UUID AND upload_id=$2::UUID)`, owner, body.UploadID).Scan(&existing); err != nil {
		accountError(c)
		return
	}
	if existing {
		a.riderPhoto(c)
		return
	}
	if err := a.verifySupportUploads(c, owner, []string{body.UploadID}); err != nil {
		driverError(c, 400, "invalid_photo", "Photo upload expired. Choose it again.")
		return
	}
	tx, err := a.pool.Begin(c.Request.Context())
	if err != nil {
		accountError(c)
		return
	}
	defer tx.Rollback(c.Request.Context())
	// Serialize profile changes with account deletion and name updates.
	var locked string
	if err = tx.QueryRow(c.Request.Context(), `SELECT id::TEXT FROM users WHERE id=$1::UUID AND active=TRUE FOR UPDATE`, owner).Scan(&locked); err != nil {
		accountError(c)
		return
	}
	var key, kind string
	err = tx.QueryRow(c.Request.Context(), `UPDATE support_uploads SET consumed_at=NOW(),use_case='rider_profile_photo' WHERE id=$1::UUID AND owner_id=$2::UUID AND consumed_at IS NULL AND expires_at>NOW() RETURNING storage_key,content_type`, body.UploadID, owner).Scan(&key, &kind)
	if err != nil || !strings.HasPrefix(kind, "image/") {
		driverError(c, 400, "invalid_photo", "Choose a JPEG or PNG photo")
		return
	}
	_, err = tx.Exec(c.Request.Context(), `INSERT INTO rider_profile_photos(rider_id,upload_id,storage_key) VALUES($1::UUID,$2::UUID,$3) ON CONFLICT(rider_id) DO UPDATE SET upload_id=EXCLUDED.upload_id,storage_key=EXCLUDED.storage_key,updated_at=NOW()`, owner, body.UploadID, key)
	if err != nil || tx.Commit(c.Request.Context()) != nil {
		accountError(c)
		return
	}
	a.riderPhoto(c)
}
