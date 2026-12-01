package handler

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/luxipha/heyGo_backend/shared/observe/logs"
)

// POST /heroes/devices: register this browser's web push token for the signed-in session.
// A token belongs to one Hero at a time; registering it again moves it to the new session.
func (a *heroesAPI) registerDevice(c *gin.Context) {
	var body struct {
		ID        string `json:"id"`
		PushToken string `json:"pushToken"`
	}
	if c.ShouldBindJSON(&body) != nil {
		driverError(c, 400, "invalid_device", "Device ID and push token are required")
		return
	}
	token := strings.TrimSpace(body.PushToken)
	id, err := uuid.Parse(body.ID)
	if err != nil || token == "" || len(token) > 4096 {
		driverError(c, 400, "invalid_device", "Device ID and push token are required")
		return
	}
	ctx := c.Request.Context()
	tx, err := a.pool.Begin(ctx)
	if err != nil {
		heroFailure(c)
		return
	}
	defer tx.Rollback(ctx)
	// Serialize registrations of one token (two tabs, or a tap racing the start-up refresh).
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, token); err != nil {
		heroFailure(c)
		return
	}
	// The same device ID or token used by another Hero (a shared phone) moves to this one.
	if _, err = tx.Exec(ctx, `DELETE FROM hero_devices WHERE (push_token=$1 OR id=$2) AND NOT (id=$2 AND hero_id=$3::uuid)`, token, id, heroID(c)); err != nil {
		heroFailure(c)
		return
	}
	if _, err = tx.Exec(ctx, `INSERT INTO hero_devices(id,hero_id,session_hash,push_token)VALUES($1,$2::uuid,$3,$4)
 ON CONFLICT(id) DO UPDATE SET session_hash=EXCLUDED.session_hash,push_token=EXCLUDED.push_token,updated_at=now()`, id, heroID(c), c.GetString("hero-session"), token); err != nil || tx.Commit(ctx) != nil {
		heroFailure(c)
		return
	}
	heroData(c, gin.H{"id": id.String(), "platform": "web"})
}

// DELETE /heroes/devices/:deviceID: stop push to this browser (the Hero turned it off).
func (a *heroesAPI) removeDevice(c *gin.Context) {
	id, err := uuid.Parse(c.Param("deviceID"))
	if err != nil {
		driverError(c, 400, "invalid_device", "Device ID is invalid")
		return
	}
	if _, err = a.pool.Exec(c.Request.Context(), `DELETE FROM hero_devices WHERE id=$1 AND hero_id=$2::uuid`, id, heroID(c)); err != nil {
		heroFailure(c)
		return
	}
	c.Status(204)
}

func claimHeroPushDelivery(ctx context.Context, pool *pgxpool.Pool) (*pendingPushDelivery, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	var j pendingPushDelivery
	err = tx.QueryRow(ctx, `WITH candidate AS (
 SELECT id FROM hero_notification_push_deliveries
 WHERE (status='pending' AND next_attempt_at<=now()) OR (status='processing' AND lease_until<now())
 ORDER BY id LIMIT 1 FOR UPDATE SKIP LOCKED
), claimed AS (
 UPDATE hero_notification_push_deliveries p SET status='processing',attempts=p.attempts+1,lease_until=now()+interval '1 minute'
 FROM candidate c WHERE p.id=c.id RETURNING p.id,p.notification_id,p.device_id,p.attempts
)
SELECT c.id,c.notification_id::text,c.device_id::text,d.push_token,n.title,n.message,n.type,jsonb_build_object('link',n.link),c.attempts
FROM claimed c JOIN hero_devices d ON d.id=c.device_id JOIN hero_notifications n ON n.id=c.notification_id`).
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
	j.Audience = "hero"
	return &j, nil
}

// heroPushStillAllowed re-checks at send time: still signed in, same token, setting still on,
// and a goal reminder is not sent once the day is won or over.
func heroPushStillAllowed(ctx context.Context, pool *pgxpool.Pool, j pendingPushDelivery) bool {
	var ok bool
	err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM hero_notification_push_deliveries p
 JOIN hero_devices d ON d.id=p.device_id JOIN heroes_sessions s ON s.token_hash=d.session_hash
 JOIN hero_notifications n ON n.id=p.notification_id
 WHERE p.id=$1 AND p.status='processing' AND p.attempts=$2 AND d.push_token=$3 AND d.hero_id=n.hero_id AND s.expires_at>now()
 AND hero_notification_allowed(n.hero_id,n.type)
 AND (n.type<>'goal_reminder' OR ((n.created_at AT TIME ZONE 'Africa/Lagos')::date=(now() AT TIME ZONE 'Africa/Lagos')::date
  AND NOT EXISTS(SELECT 1 FROM hero_days_won w WHERE w.hero_id=n.hero_id AND w.day=(now() AT TIME ZONE 'Africa/Lagos')::date))))`,
		j.ID, j.Attempts, j.Token).Scan(&ok)
	return err == nil && ok
}

func sendHeroPush(ctx context.Context, pool *pgxpool.Pool, s *fcmSender, j pendingPushDelivery) error {
	if !heroPushStillAllowed(ctx, pool, j) {
		_, err := pool.Exec(ctx, `UPDATE hero_notification_push_deliveries SET status='dead',lease_until=NULL,last_error='delivery_disabled' WHERE id=$1 AND attempts=$2 AND status='processing'`, j.ID, j.Attempts)
		return err
	}
	var extra struct {
		Link string `json:"link"`
	}
	_ = json.Unmarshal(j.Data, &extra)
	ttl := 24 * time.Hour
	if j.Type == "goal_reminder" {
		ttl = 4 * time.Hour
	}
	return s.sendWebData(ctx, j.Token, map[string]string{
		"audience": "hero", "schema_version": "1", "notification_id": j.NotificationID, "type": j.Type,
		"title": j.Title, "body": j.Body, "link": extra.Link,
	}, ttl)
}

func finishHeroPushDelivery(ctx context.Context, pool *pgxpool.Pool, j pendingPushDelivery, sendErr error) {
	if sendErr == nil {
		_, _ = pool.Exec(ctx, `UPDATE hero_notification_push_deliveries SET status='sent',sent_at=now(),lease_until=NULL,last_error='' WHERE id=$1 AND attempts=$2 AND status='processing'`, j.ID, j.Attempts)
		return
	}
	unregistered := errors.Is(sendErr, errFCMUnregistered)
	if unregistered {
		// Only the token that failed is removed; a newer token for the device is kept.
		_, _ = pool.Exec(ctx, `DELETE FROM hero_devices WHERE id=$1::uuid AND push_token=$2`, j.DeviceID, j.Token)
	}
	reason := "provider_delivery_failed"
	if unregistered {
		reason = "unregistered_device"
	}
	delay := time.Second * time.Duration(1<<min(j.Attempts, 10))
	_, _ = pool.Exec(ctx, `UPDATE hero_notification_push_deliveries SET status=CASE WHEN $3 THEN 'dead' ELSE 'pending' END,lease_until=NULL,next_attempt_at=now()+$4::interval,last_error=$5 WHERE id=$1 AND attempts=$2 AND status='processing'`,
		j.ID, j.Attempts, unregistered || j.Attempts >= 8, delay.String(), reason)
}

// StartHeroGameJobs keeps XP and days won current for Heroes who don't open the app,
// and queues the daily goal reminder at each Hero's chosen time.
func StartHeroGameJobs(ctx context.Context, pool *pgxpool.Pool) {
	go func() {
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for {
			if err := RunHeroGameJobsOnce(ctx, pool); err != nil {
				logs.L().Warnw("Heroes game maintenance failed", "error", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

// heroGoalReminderSQL queues one reminder per Hero per Lagos day, after their reminder time
// and before 10 pm, only while today's goal is not yet won and a device can receive it.
const heroGoalReminderSQL = `
WITH now_lagos AS (SELECT ($1::timestamptz AT TIME ZONE 'Africa/Lagos')::date AS today, ($1::timestamptz AT TIME ZONE 'Africa/Lagos')::time AS t),
due AS (
 SELECT p.hero_id, n.today,
  COALESCE((s.goal_xp->>CASE WHEN p.goal_from>n.today AND p.previous_goal IS NOT NULL THEN p.previous_goal ELSE p.goal END)::int,0) AS goal,
  COALESCE((SELECT sum(points) FROM hero_xp_ledger l WHERE l.hero_id=p.hero_id AND (l.occurred_at AT TIME ZONE 'Africa/Lagos')::date=n.today),0)::int AS xp
 FROM hero_game_prefs p CROSS JOIN now_lagos n CROSS JOIN heroes_settings s
 WHERE s.id=1 AND p.onboarded AND hero_notification_allowed(p.hero_id,'goal_reminder')
  -- No reminder while Admin hasn't set any XP value: the goal could not be reached.
  AND EXISTS(SELECT 1 FROM jsonb_each_text(s.xp_values) x WHERE x.value::int>0)
  AND n.t>=CASE p.reminder_time WHEN '12 pm' THEN time '12:00' WHEN '4 pm' THEN time '16:00' ELSE time '18:00' END
  AND n.t<time '22:00'
  AND NOT EXISTS(SELECT 1 FROM hero_days_won w WHERE w.hero_id=p.hero_id AND w.day=n.today)
  AND EXISTS(SELECT 1 FROM hero_devices d JOIN heroes_sessions x ON x.token_hash=d.session_hash WHERE d.hero_id=p.hero_id AND x.expires_at>now())
)
INSERT INTO hero_notifications(hero_id,type,dedupe_key,title,message,link)
SELECT hero_id,'goal_reminder','goal:'||hero_id||':'||today,'Win your day',
 CASE WHEN xp=0 THEN 'Your goal today is '||goal||' XP. List a venue or bring a driver before midnight.'
  ELSE 'You''re '||(goal-xp)||' XP from today''s goal. Win it before midnight.' END,'/'
FROM due WHERE goal>0 AND xp<goal
ON CONFLICT(dedupe_key) DO NOTHING`

func RunHeroGameJobsOnce(ctx context.Context, pool *pgxpool.Pool) error {
	// Record XP and days won first, so a Hero who already won today gets no reminder.
	if _, err := pool.Exec(ctx, `SELECT sync_hero_xp(p.hero_id) FROM hero_game_prefs p JOIN heroes_accounts h ON h.id=p.hero_id WHERE h.active AND p.onboarded`); err != nil {
		return err
	}
	return queueHeroGoalReminders(ctx, pool, time.Now())
}

func queueHeroGoalReminders(ctx context.Context, pool *pgxpool.Pool, at time.Time) error {
	_, err := pool.Exec(ctx, heroGoalReminderSQL, at)
	return err
}
