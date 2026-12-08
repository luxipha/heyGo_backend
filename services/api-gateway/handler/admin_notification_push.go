package handler

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func claimAdminPushDelivery(ctx context.Context, pool *pgxpool.Pool) (*pendingPushDelivery, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	var j pendingPushDelivery
	err = tx.QueryRow(ctx, `WITH candidate AS (
 SELECT id FROM admin_notification_push_deliveries
 WHERE (status='pending' AND next_attempt_at<=now()) OR (status='processing' AND lease_until<now())
 ORDER BY id LIMIT 1 FOR UPDATE SKIP LOCKED
), claimed AS (
 UPDATE admin_notification_push_deliveries p SET status='processing',attempts=p.attempts+1,lease_until=now()+interval '1 minute'
 FROM candidate c WHERE p.id=c.id RETURNING p.id,p.notification_id,p.device_id,p.attempts
)
SELECT c.id,c.notification_id::text,c.device_id::text,d.push_token,n.title,n.message,n.category,jsonb_build_object('link',n.link),c.attempts
FROM claimed c JOIN admin_devices d ON d.id=c.device_id JOIN admin_notifications n ON n.id=c.notification_id`).
		Scan(&j.ID, &j.NotificationID, &j.DeviceID, &j.Token, &j.Title, &j.Body, &j.Type, &j.Data, &j.Attempts)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, tx.Commit(ctx)
	}
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, err
	}
	j.Audience = "admin"
	return &j, nil
}

// Re-check the live session, effective staff permissions and preference at send time.
func adminPushStillAllowed(ctx context.Context, pool *pgxpool.Pool, j pendingPushDelivery) bool {
	allowed, _ := adminPushPermission(ctx, pool, j)
	return allowed
}

func adminPushPermission(ctx context.Context, pool *pgxpool.Pool, j pendingPushDelivery) (bool, error) {
	var identity adminIdentity
	var permission string
	var enabled bool
	err := pool.QueryRow(ctx, `SELECT u.id::text,u.username,COALESCE(u.role,''),
 ARRAY(SELECT r.role FROM admin_user_roles r WHERE r.admin_id=u.id ORDER BY r.role),n.permission,
 COALESCE((prefs.categories->>n.category)::boolean,true)
 FROM admin_notification_push_deliveries p JOIN admin_devices d ON d.id=p.device_id
 JOIN admin_sessions s ON s.token_hash=d.session_hash JOIN admin_users u ON u.id=d.admin_id
 JOIN admin_notifications n ON n.id=p.notification_id LEFT JOIN admin_notification_preferences prefs ON prefs.admin_id=u.id
 WHERE p.id=$1 AND p.status='processing' AND p.attempts=$2 AND d.push_token=$3
 AND s.admin_id=d.admin_id AND s.revoked_at IS NULL AND s.expires_at>now() AND u.active`, j.ID, j.Attempts, j.Token).
		Scan(&identity.ID, &identity.Username, &identity.Role, &identity.Roles, &permission, &enabled)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !enabled {
		return false, nil
	}
	for _, granted := range permissionsForRoles(identity.effectiveRoles()) {
		if granted == permission {
			return true, nil
		}
	}
	return false, nil
}

func sendAdminPush(ctx context.Context, pool *pgxpool.Pool, s *fcmSender, j pendingPushDelivery) error {
	allowed, err := adminPushPermission(ctx, pool, j)
	if err != nil {
		return err
	}
	if !allowed {
		_, err := pool.Exec(ctx, `UPDATE admin_notification_push_deliveries SET status='dead',lease_until=NULL,last_error='delivery_disabled' WHERE id=$1 AND attempts=$2 AND status='processing'`, j.ID, j.Attempts)
		return err
	}
	var extra struct {
		Link string `json:"link"`
	}
	_ = json.Unmarshal(j.Data, &extra)
	ttl := 24 * time.Hour
	if j.Type == "safety" {
		ttl = time.Hour
	}
	return s.sendWebData(ctx, j.Token, map[string]string{
		"audience": "admin", "schema_version": "1", "notification_id": j.NotificationID, "type": j.Type,
		"title": j.Title, "body": j.Body, "link": extra.Link,
	}, ttl)
}

func finishAdminPushDelivery(ctx context.Context, pool *pgxpool.Pool, j pendingPushDelivery, sendErr error) {
	if sendErr == nil {
		_, _ = pool.Exec(ctx, `UPDATE admin_notification_push_deliveries SET status='sent',sent_at=now(),lease_until=NULL,last_error='' WHERE id=$1 AND attempts=$2 AND status='processing'`, j.ID, j.Attempts)
		return
	}
	unregistered := errors.Is(sendErr, errFCMUnregistered)
	if unregistered {
		// Only the token that failed is removed; a newer token for the device is kept.
		_, _ = pool.Exec(ctx, `DELETE FROM admin_devices WHERE id=$1::uuid AND push_token=$2`, j.DeviceID, j.Token)
	}
	reason := "provider_delivery_failed"
	if unregistered {
		reason = "unregistered_device"
	}
	delay := time.Second * time.Duration(1<<min(j.Attempts, 10))
	_, _ = pool.Exec(ctx, `UPDATE admin_notification_push_deliveries SET status=CASE WHEN $3 THEN 'dead' ELSE 'pending' END,lease_until=NULL,next_attempt_at=now()+$4::interval,last_error=$5 WHERE id=$1 AND attempts=$2 AND status='processing'`,
		j.ID, j.Attempts, unregistered || j.Attempts >= 8, delay.String(), reason)
}
