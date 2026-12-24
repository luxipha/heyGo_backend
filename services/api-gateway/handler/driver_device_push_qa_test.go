//go:build heygo_device_qa

package handler

// Opt-in physical-device QA. Uses the production claim/send/finish functions
// for exactly one requested local synthetic-account delivery. Never starts
// the global worker and never sends a different claimed job.
import (
	"context"
	"errors"
	"net/url"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestScopedDriverDevicePushQA(t *testing.T) {
	if os.Getenv("HEYGO_DEVICE_PUSH_QA") != "single-local-driver" {
		t.Skip("explicit local device QA required")
	}
	dsn := os.Getenv("HEYGO_DEVICE_QA_DATABASE_URL")
	u, err := url.Parse(dsn)
	if err != nil || u.Hostname() != "127.0.0.1" || u.Port() != "55439" || u.Path != "/heygo_rider_staging" {
		t.Fatal("named local database required")
	}
	for k := range u.Query() {
		if k != "sslmode" && k != "connect_timeout" {
			t.Fatal("database overrides forbidden")
		}
	}
	owner, err := uuid.Parse(os.Getenv("HEYGO_DEVICE_QA_DRIVER"))
	if err != nil {
		t.Fatal("valid synthetic Driver required")
	}
	nid, err := strconv.ParseInt(os.Getenv("HEYGO_DEVICE_QA_NOTIFICATION"), 10, 64)
	if err != nil || nid < 1 {
		t.Fatal("notification ID required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	var synthetic bool
	if err = pool.QueryRow(ctx, `SELECT email LIKE 'e2e-%@simulation.heygo.invalid' FROM users WHERE id=$1`, owner).Scan(&synthetic); err != nil || !synthetic {
		t.Fatal("synthetic Driver required")
	}
	var device string
	if err = pool.QueryRow(ctx, `SELECT d.id::text FROM driver_devices d JOIN user_sessions s ON s.id=d.session_id WHERE d.driver_id=$1 AND d.revoked_at IS NULL AND d.push_token<>'' AND s.revoked_at IS NULL AND s.refresh_expires_at>now() ORDER BY d.updated_at DESC LIMIT 1`, owner).Scan(&device); err != nil {
		t.Fatal("current synthetic device required")
	}
	var eligible bool
	if err = pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM driver_notifications n JOIN driver_notification_push_deliveries p ON p.notification_id=n.id WHERE n.id=$1 AND n.driver_id=$2 AND p.device_id=$3::uuid AND p.status='pending' AND p.next_attempt_at<=now() AND driver_notification_allowed(n.driver_id,n.type))`, nid, owner, device).Scan(&eligible); err != nil || !eligible {
		t.Fatal("requested owned queued delivery is not eligible; inspect before retrying")
	}
	// Keep this actor's retained backlog out of the bounded claim. The claim
	// itself remains owner-scoped, and the exact returned job is checked below.
	lock, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Rollback(context.Background())
	rows, err := lock.Query(ctx, `SELECT p.id FROM driver_notification_push_deliveries p JOIN driver_devices d ON d.id=p.device_id WHERE d.driver_id=$1 AND NOT (p.notification_id=$2 AND p.device_id=$3::uuid) FOR UPDATE OF p`, owner, nid, device)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		t.Fatal(err)
	}
	rows.Close()
	if os.Getenv("HEYGO_DEVICE_QA_WORKER") == "poll-one" {
		sender, err := newFCMSenderFromEnv()
		if err != nil {
			t.Fatal("explicit local FCM credentials unavailable")
		}
		workerCtx, stop := context.WithCancel(ctx)
		defer stop()
		done := make(chan struct{})
		go func() {
			defer close(done)
			runNotificationPushWorkerWithClaim(workerCtx, pool, sender, func(ctx context.Context, pool *pgxpool.Pool, _ int) (*pendingPushDelivery, error) {
				job, err := claimPushDeliveryForDriver(ctx, pool, owner.String())
				if err == nil && job != nil && (job.NotificationID != strconv.FormatInt(nid, 10) || job.DeviceID != device) {
					return nil, errors.New("unexpected scoped job; no outbound send permitted")
				}
				return job, err
			})
		}()
		defer func() { stop(); <-done }()
		for {
			var state string
			if err := pool.QueryRow(ctx, `SELECT status FROM driver_notification_push_deliveries WHERE notification_id=$1 AND device_id=$2::uuid`, nid, device).Scan(&state); err != nil {
				t.Fatal("cannot verify scoped worker outcome")
			}
			if state == "sent" {
				t.Logf("notification=%d device=%s queue=sent; real polling loop with scoped claim; global worker disabled", nid, device)
				return
			}
			select {
			case <-ctx.Done():
				t.Fatal("scoped worker did not send before deadline")
			case <-time.After(200 * time.Millisecond):
			}
		}
	}
	job, err := claimPushDeliveryForDriver(ctx, pool, owner.String())
	if err != nil || job == nil {
		t.Fatal("requested delivery was not claimed")
	}
	if job.NotificationID != strconv.FormatInt(nid, 10) || job.DeviceID != device {
		t.Fatal("unexpected job claimed; no push sent; inspect its lease before retrying")
	}
	sender, err := newFCMSenderFromEnv()
	if err != nil {
		t.Fatal("existing FCM credentials unavailable")
	}
	sendErr := sendClaimedPush(ctx, pool, sender, *job)
	finishPushDelivery(ctx, pool, *job, sendErr)
	if sendErr != nil {
		t.Fatalf("bounded provider send failed: %v", sendErr)
	}
	var state string
	if err = pool.QueryRow(ctx, `SELECT status FROM driver_notification_push_deliveries WHERE id=$1`, job.ID).Scan(&state); err != nil || state != "sent" {
		t.Fatal("queue completion not confirmed")
	}
	t.Logf("notification=%d device=%s queue=sent; scoped production functions; continuous worker not enabled", nid, device)
}
