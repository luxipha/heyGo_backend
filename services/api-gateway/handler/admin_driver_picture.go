package handler

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/luxipha/heyGo_backend/shared/contracts"
)

// A portrait replacement is separate from identity submission: it never changes
// the driver's identity decision, face match, eligibility or account approval.
func (a *adminAPI) replaceDriverPicture(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if !adminHasPermission(c, permissionDriverWrite) {
		driverError(c, 403, "admin_permission_denied", "Driver review permission is required")
		return
	}
	driver, ok := reviewDriverID(c)
	if !ok {
		return
	}
	var body struct {
		UploadID           string  `json:"uploadId"`
		ExpectedDocumentID *string `json:"expectedDocumentId"`
	}
	if c.ShouldBindJSON(&body) != nil || uuid.Validate(body.UploadID) != nil || body.ExpectedDocumentID == nil || (*body.ExpectedDocumentID != "" && uuid.Validate(*body.ExpectedDocumentID) != nil) {
		driverError(c, 400, "invalid_picture", "Choose a new driver picture and reload the current record")
		return
	}
	if a.files == nil {
		driverError(c, 503, "document_storage_unavailable", "Picture storage is unavailable")
		return
	}
	tx, err := a.pool.Begin(c.Request.Context())
	if err != nil {
		reviewFailure(c)
		return
	}
	defer tx.Rollback(c.Request.Context())
	var identityStatus string
	err = tx.QueryRow(c.Request.Context(), `SELECT manual_verification_status FROM driver_profiles WHERE driver_id=$1::uuid FOR UPDATE`, driver).Scan(&identityStatus)
	if errors.Is(err, pgx.ErrNoRows) {
		driverError(c, 404, "driver_not_found", "Driver was not found")
		return
	}
	if err != nil {
		reviewFailure(c)
		return
	}
	var previous string
	err = tx.QueryRow(c.Request.Context(), `SELECT id::text FROM driver_documents WHERE driver_id=$1::uuid AND type='driver_picture' ORDER BY submitted_at DESC,id DESC LIMIT 1`, driver).Scan(&previous)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		reviewFailure(c)
		return
	}
	if previous != *body.ExpectedDocumentID {
		driverError(c, 409, "picture_changed", "The driver picture changed. Reload before replacing it.")
		return
	}
	var key, contentType string
	var size int64
	err = tx.QueryRow(c.Request.Context(), `SELECT storage_key,content_type,size_bytes FROM admin_document_uploads WHERE id=$1::uuid AND admin_id=$2::uuid AND driver_id=$3::uuid AND type='driver_picture' AND side='document' AND consumed_at IS NULL AND expires_at>NOW() FOR UPDATE`, body.UploadID, currentAdmin(c).ID, driver).Scan(&key, &contentType, &size)
	if errors.Is(err, pgx.ErrNoRows) {
		driverError(c, 400, "invalid_upload", "The picture upload expired or is unavailable. Choose the picture again.")
		return
	}
	if err != nil {
		reviewFailure(c)
		return
	}
	if (contentType != "image/jpeg" && contentType != "image/png") || size <= 0 || size > maxDriverDocumentBytes {
		driverError(c, 400, "invalid_picture", "Choose a JPEG or PNG picture up to 15 MB")
		return
	}
	info, err := a.files.Head(c.Request.Context(), key)
	if err != nil || info.Size != size || !strings.EqualFold(info.ContentType, contentType) {
		driverError(c, 400, "upload_incomplete", "The picture upload is incomplete. Try again.")
		return
	}
	source, err := a.files.Get(c.Request.Context(), key)
	if err != nil {
		reviewFailure(c)
		return
	}
	data, err := io.ReadAll(io.LimitReader(source, maxDriverDocumentBytes+1))
	source.Close()
	if err != nil || int64(len(data)) != size || !validDriverPicture(data, contentType) {
		driverError(c, 400, "invalid_picture", "Choose a readable JPEG or PNG picture up to 15 MB")
		return
	}
	id := uuid.NewString()
	// Freeze the selected bytes; the reservation's signed PUT can still be live.
	finalKey := fmt.Sprintf("driver-pictures/%s/%s", driver, id)
	if err = a.files.Put(c.Request.Context(), finalKey, contentType, bytes.NewReader(data), size); err != nil {
		reviewFailure(c)
		return
	}
	status := "under_review"
	if identityStatus == "approved" {
		status = "approved"
	}
	metadata, _ := json.Marshal(gin.H{"files": []documentEvidenceFile{{Side: "document", StorageKey: finalKey, ContentType: contentType, SizeBytes: size}}, "replacedDocumentId": previous, "uploadedBy": currentAdmin(c).ID})
	_, err = tx.Exec(c.Request.Context(), `INSERT INTO driver_documents(id,driver_id,type,status,storage_key,metadata,reviewed_at) VALUES($1::uuid,$2::uuid,'driver_picture',$3,$4,$5::jsonb,CASE WHEN $3='approved' THEN NOW() END)`, id, driver, status, finalKey, metadata)
	if err == nil {
		_, err = tx.Exec(c.Request.Context(), `UPDATE admin_document_uploads SET consumed_at=NOW() WHERE id=$1::uuid`, body.UploadID)
	}
	if err == nil {
		_, err = tx.Exec(c.Request.Context(), `UPDATE driver_profiles SET updated_at=NOW() WHERE driver_id=$1::uuid`, driver)
	}
	if err == nil {
		err = adminAudit(c, tx, "driver.picture.replaced", driver, gin.H{"documentId": id, "previousDocumentId": previous})
	}
	if err == nil {
		_, err = insertDriverEvent(c, tx, driver, "driver.document.updated", gin.H{"id": id, "type": "driver_picture", "status": status})
	}
	if err != nil || tx.Commit(c.Request.Context()) != nil {
		reviewFailure(c)
		return
	}
	c.JSON(http.StatusOK, contracts.APIResponse{Data: gin.H{"id": id, "status": status}})
}

func validDriverPicture(data []byte, contentType string) bool {
	config, format, err := image.DecodeConfig(bytes.NewReader(data))
	return err == nil && config.Width > 0 && config.Height > 0 && int64(config.Width)*int64(config.Height) <= 40_000_000 && ((format == "jpeg" && contentType == "image/jpeg") || (format == "png" && contentType == "image/png"))
}
