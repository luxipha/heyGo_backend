package handler

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

type webNotification struct {
	ID        string     `json:"id"`
	Type      string     `json:"type"`
	Title     string     `json:"title"`
	Message   string     `json:"message"`
	Link      string     `json:"link"`
	CreatedAt time.Time  `json:"createdAt"`
	ReadAt    *time.Time `json:"readAt"`
}

func notificationCursor(c *gin.Context) (int64, bool) {
	if c.Query("before") == "" {
		return 0, true
	}
	id, e := strconv.ParseInt(c.Query("before"), 10, 64)
	if e != nil || id <= 0 {
		driverError(c, 400, "invalid_cursor", "Notification cursor is invalid")
		return 0, false
	}
	return id, true
}

func notificationFailure(c *gin.Context) {
	driverError(c, 503, "notifications_unavailable", "Notifications are unavailable. Try again.")
}

func listWebNotifications(c *gin.Context, pool *pgxpool.Pool, admin bool) {
	c.Header("Cache-Control", "no-store")
	before, ok := notificationCursor(c)
	if !ok {
		return
	}
	owner := heroID(c)
	permissions := []string{}
	query := `SELECT id::text,type,title,message,link,created_at,read_at FROM hero_notifications WHERE hero_id=$1::uuid AND ($2::bigint=0 OR id<$2) ORDER BY id DESC LIMIT 51`
	args := []any{owner, before}
	countQuery := `SELECT count(*) FROM hero_notifications WHERE hero_id=$1::uuid AND read_at IS NULL`
	countArgs := []any{owner}
	if admin {
		owner = currentAdmin(c).ID
		permissions = permissionsForRoles(currentAdmin(c).effectiveRoles())
		query = `SELECT n.id::text,n.category,n.title,n.message,n.link,n.created_at,r.read_at FROM admin_notifications n LEFT JOIN admin_notification_reads r ON r.notification_id=n.id AND r.admin_id=$1::uuid WHERE n.permission=ANY($3::text[]) AND ($2::bigint=0 OR n.id<$2) ORDER BY n.id DESC LIMIT 51`
		args = []any{owner, before, permissions}
		countQuery = `SELECT count(*) FROM admin_notifications n WHERE n.permission=ANY($2::text[]) AND NOT EXISTS(SELECT 1 FROM admin_notification_reads r WHERE r.notification_id=n.id AND r.admin_id=$1::uuid)`
		countArgs = []any{owner, permissions}
	}
	rows, e := pool.Query(c.Request.Context(), query, args...)
	if e != nil {
		notificationFailure(c)
		return
	}
	items := []webNotification{}
	for rows.Next() {
		var n webNotification
		if e = rows.Scan(&n.ID, &n.Type, &n.Title, &n.Message, &n.Link, &n.CreatedAt, &n.ReadAt); e != nil {
			break
		}
		items = append(items, n)
	}
	if e == nil {
		e = rows.Err()
	}
	rows.Close()
	if e != nil {
		notificationFailure(c)
		return
	}
	var unread int
	if e = pool.QueryRow(c.Request.Context(), countQuery, countArgs...).Scan(&unread); e != nil {
		notificationFailure(c)
		return
	}
	more := len(items) > 50
	if more {
		items = items[:50]
	}
	heroData(c, gin.H{"items": items, "unreadCount": unread, "hasMore": more})
}
func (a *heroesAPI) notifications(c *gin.Context) { listWebNotifications(c, a.pool, false) }
func (a *adminAPI) notifications(c *gin.Context)  { listWebNotifications(c, a.pool, true) }

func readWebNotification(c *gin.Context, pool *pgxpool.Pool, admin bool) {
	id, e := strconv.ParseInt(c.Param("notificationID"), 10, 64)
	if e != nil || id <= 0 {
		driverError(c, 400, "invalid_notification", "Notification ID is invalid")
		return
	}
	if admin {
		_, e = pool.Exec(c.Request.Context(), `INSERT INTO admin_notification_reads(admin_id,notification_id) SELECT $1::uuid,id FROM admin_notifications WHERE id=$2 AND permission=ANY($3::text[]) ON CONFLICT DO NOTHING`, currentAdmin(c).ID, id, permissionsForRoles(currentAdmin(c).effectiveRoles()))
	} else {
		_, e = pool.Exec(c.Request.Context(), `UPDATE hero_notifications SET read_at=COALESCE(read_at,now()) WHERE id=$1 AND hero_id=$2::uuid`, id, heroID(c))
	}
	if e != nil {
		notificationFailure(c)
		return
	}
	c.Status(204)
}
func (a *heroesAPI) readNotification(c *gin.Context) { readWebNotification(c, a.pool, false) }
func (a *adminAPI) readNotification(c *gin.Context)  { readWebNotification(c, a.pool, true) }

func (a *adminAPI) notificationPreferences(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	var data []byte
	e := a.pool.QueryRow(c.Request.Context(), `SELECT COALESCE((SELECT categories FROM admin_notification_preferences WHERE admin_id=$1::uuid),'{}'::jsonb)`, currentAdmin(c).ID).Scan(&data)
	if e != nil {
		notificationFailure(c)
		return
	}
	heroData(c, json.RawMessage(data))
}
func (a *adminAPI) saveNotificationPreferences(c *gin.Context) {
	var prefs map[string]bool
	if c.ShouldBindJSON(&prefs) != nil || prefs == nil {
		driverError(c, 400, "invalid_preferences", "Choose notification categories")
		return
	}
	for k := range prefs {
		if k != "drivers" && k != "support" && k != "safety" && k != "finance" && k != "venues" {
			driverError(c, 400, "invalid_preferences", "Unknown notification category")
			return
		}
	}
	data, _ := json.Marshal(prefs)
	_, e := a.pool.Exec(c.Request.Context(), `INSERT INTO admin_notification_preferences(admin_id,categories)VALUES($1::uuid,$2) ON CONFLICT(admin_id)DO UPDATE SET categories=admin_notification_preferences.categories||EXCLUDED.categories`, currentAdmin(c).ID, data)
	if e != nil {
		notificationFailure(c)
		return
	}
	a.notificationPreferences(c)
}
func (a *adminAPI) registerNotificationDevice(c *gin.Context) {
	var b struct {
		ID        string `json:"id"`
		PushToken string `json:"pushToken"`
	}
	if c.ShouldBindJSON(&b) != nil {
		driverError(c, 400, "invalid_device", "Device ID and push token are required")
		return
	}
	id, e := uuid.Parse(b.ID)
	token := strings.TrimSpace(b.PushToken)
	if e != nil || token == "" || len(token) > 4096 {
		driverError(c, 400, "invalid_device", "Device ID and push token are required")
		return
	}
	ctx := c.Request.Context()
	tx, e := a.pool.Begin(ctx)
	if e != nil {
		notificationFailure(c)
		return
	}
	defer tx.Rollback(ctx)
	if _, e = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, token); e != nil {
		notificationFailure(c)
		return
	}
	owner := currentAdmin(c).ID
	if _, e = tx.Exec(ctx, `DELETE FROM admin_devices WHERE (push_token=$1 OR id=$2) AND NOT(id=$2 AND admin_id=$3::uuid)`, token, id, owner); e != nil {
		notificationFailure(c)
		return
	}
	if _, e = tx.Exec(ctx, `INSERT INTO admin_devices(id,admin_id,session_hash,push_token)VALUES($1,$2::uuid,$3,$4) ON CONFLICT(id)DO UPDATE SET session_hash=EXCLUDED.session_hash,push_token=EXCLUDED.push_token,updated_at=now()`, id, owner, adminTokenHash(c.GetString("admin-session-token")), token); e != nil {
		notificationFailure(c)
		return
	}
	if e = tx.Commit(ctx); e != nil {
		notificationFailure(c)
		return
	}
	heroData(c, gin.H{"id": id})
}
func (a *adminAPI) removeNotificationDevice(c *gin.Context) {
	id, e := uuid.Parse(c.Param("deviceID"))
	if e != nil {
		driverError(c, 400, "invalid_device", "Device ID is invalid")
		return
	}
	if _, e = a.pool.Exec(c.Request.Context(), `DELETE FROM admin_devices WHERE id=$1 AND admin_id=$2::uuid`, id, currentAdmin(c).ID); e != nil {
		notificationFailure(c)
		return
	}
	c.Status(204)
}
