package handler

import (
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/luxipha/heyGo_backend/shared/contracts"
	"strings"
	"time"
)

func (a *adminAPI) staffRiderNotes(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	id, ok := moderationRiderID(c)
	if !ok {
		return
	}
	limit, at, last, ok := staffPage(c)
	if !ok {
		return
	}
	rows, e := a.pool.Query(c.Request.Context(), `SELECT n.id::TEXT,n.kind,n.body,n.risk_level,n.actor_id::TEXT,u.username,n.created_at FROM rider_staff_notes n JOIN admin_users u ON u.id=n.actor_id WHERE n.rider_id=$1 AND (($2 AND n.kind='internal') OR ($3 AND n.kind='payment') OR ($4 AND n.kind='risk')) AND ($5::TIMESTAMPTZ IS NULL OR (n.created_at,n.id)<($5,$6::UUID)) ORDER BY n.created_at DESC,n.id DESC LIMIT $7`, id, adminHasPermission(c, permissionSupportRead), adminHasPermission(c, permissionFinanceRead), adminHasPermission(c, permissionSafetyRead), at, last, limit+1)
	if e != nil {
		driverError(c, 503, "rider_notes_unavailable", "Staff notes could not be loaded")
		return
	}
	defer rows.Close()
	items := make([]gin.H, 0)
	var next *string
	for rows.Next() {
		var noteID, kind, body, actor, name string
		var risk *string
		var created time.Time
		if e = rows.Scan(&noteID, &kind, &body, &risk, &actor, &name, &created); e != nil {
			driverError(c, 503, "rider_notes_unavailable", "Staff notes could not be loaded")
			return
		}
		items = append(items, gin.H{"id": noteID, "kind": kind, "body": body, "riskLevel": risk, "actorId": actor, "actorName": name, "createdAt": created})
		if len(items) == limit {
			v := encodeDriverTripHistoryCursor(driverTripHistoryCursor{OccurredAt: created, ID: noteID})
			next = &v
		}
	}
	if rows.Err() != nil {
		driverError(c, 503, "rider_notes_unavailable", "Staff notes could not be loaded")
		return
	}
	if len(items) > limit {
		items = items[:limit]
	} else {
		next = nil
	}
	c.JSON(200, contracts.APIResponse{Data: items, Meta: contracts.APIMeta{NextCursor: next}})
}
func (a *adminAPI) createStaffRiderNote(c *gin.Context) {
	id, ok := moderationRiderID(c)
	if !ok {
		return
	}
	var body struct {
		Kind      string  `json:"kind"`
		Body      string  `json:"body"`
		RiskLevel *string `json:"riskLevel"`
	}
	if c.ShouldBindJSON(&body) != nil {
		driverError(c, 400, "invalid_note", "Note is required")
		return
	}
	body.Body = strings.TrimSpace(body.Body)
	allowed := body.Kind == "internal" && adminHasPermission(c, permissionSupportWrite) || body.Kind == "payment" && adminHasPermission(c, permissionFinanceWrite) || body.Kind == "risk" && adminHasPermission(c, permissionSafetyWrite)
	if !allowed {
		driverError(c, 403, "admin_permission_denied", "This note requires its owning staff permission")
		return
	}
	if len([]rune(body.Body)) < 5 || len([]rune(body.Body)) > 4000 || (body.Kind == "risk" && (body.RiskLevel == nil || (*body.RiskLevel != "low" && *body.RiskLevel != "medium" && *body.RiskLevel != "high"))) || (body.Kind != "risk" && body.RiskLevel != nil) {
		driverError(c, 400, "invalid_note", "Enter a note of 5 to 4000 characters and a valid risk level when assessing risk")
		return
	}
	tx, e := a.pool.Begin(c.Request.Context())
	if e != nil {
		driverError(c, 503, "note_unavailable", "Note could not be saved")
		return
	}
	defer tx.Rollback(c.Request.Context())
	var exists bool
	e = tx.QueryRow(c.Request.Context(), `SELECT EXISTS(SELECT 1 FROM users WHERE id=$1 AND roles @> ARRAY['rider']::TEXT[])`, id).Scan(&exists)
	if e != nil || !exists {
		driverError(c, 404, "rider_not_found", "Rider was not found")
		return
	}
	note := uuid.New()
	var created time.Time
	e = tx.QueryRow(c.Request.Context(), `INSERT INTO rider_staff_notes(id,rider_id,actor_id,kind,body,risk_level)VALUES($1,$2,$3::UUID,$4,$5,$6) RETURNING created_at`, note, id, currentAdmin(c).ID, body.Kind, body.Body, body.RiskLevel).Scan(&created)
	if e == nil {
		e = insertAdminAudit(c, tx, currentAdmin(c).ID, "rider.note.created", "", "rider", id.String(), gin.H{"noteId": note.String(), "kind": body.Kind}, gin.H{}, gin.H{})
	}
	if e == nil {
		e = tx.Commit(c.Request.Context())
	}
	if e != nil {
		driverError(c, 503, "note_unavailable", "Note could not be saved")
		return
	}
	c.JSON(201, contracts.APIResponse{Data: gin.H{"id": note.String(), "kind": body.Kind, "body": body.Body, "riskLevel": body.RiskLevel, "actorId": currentAdmin(c).ID, "createdAt": created}})
}
