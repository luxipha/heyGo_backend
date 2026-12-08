package handler

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	shareddb "github.com/luxipha/heyGo_backend/shared/db"
	"golang.org/x/oauth2"
)

func TestHeroesPushDevicesAndDelivery(t *testing.T) {
	dsn := os.Getenv("HEROES_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("Disposable database required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool, err := shareddb.NewPostgresPool(ctx, shareddb.Config{URL: dsn, MaxConns: 3})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err = shareddb.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, e := pool.Exec(ctx, q, args...); e != nil {
			t.Fatal(e)
		}
	}
	count := func(q string, args ...any) int {
		t.Helper()
		var n int
		if e := pool.QueryRow(ctx, q, args...).Scan(&n); e != nil {
			t.Fatal(e)
		}
		return n
	}
	hero, other := uuid.NewString(), uuid.NewString()
	exec(`INSERT INTO heroes_accounts(id,email,name,referral_code)VALUES($1::uuid,$1||'@example.test','Push Hero',$1),($2::uuid,$2||'@example.test','Other Hero',$2)`, hero, other)
	token, otherToken := uuid.NewString(), uuid.NewString()
	exec(`INSERT INTO heroes_sessions(token_hash,hero_id,expires_at)VALUES($1,$2::uuid,now()+interval '1 hour'),($3,$4::uuid,now()+interval '1 hour')`, heroesHash(token), hero, heroesHash(otherToken), other)

	gin.SetMode(gin.TestMode)
	r := gin.New()
	registerHeroesRoutes(r, pool)
	call := func(method, path, tok string, body any) int {
		t.Helper()
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(method, path, strings.NewReader(string(raw)))
		req.Header.Set("Content-Type", "application/json")
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code
	}
	devices := func(h string) int { return count(`SELECT count(*) FROM hero_devices WHERE hero_id=$1::uuid`, h) }

	// Registration needs a session and a valid ID and token.
	device := uuid.NewString()
	if code := call("POST", "/heroes/devices", "", map[string]string{"id": device, "pushToken": "tok-1"}); code != 401 {
		t.Fatalf("unauthenticated register: %d", code)
	}
	if code := call("POST", "/heroes/devices", token, map[string]string{"id": "nope", "pushToken": "tok-1"}); code != 400 {
		t.Fatalf("bad device ID: %d", code)
	}
	if code := call("POST", "/heroes/devices", token, map[string]string{"id": device, "pushToken": " "}); code != 400 {
		t.Fatalf("empty token: %d", code)
	}
	// A shared phone: the token moves to whoever registered it last.
	if code := call("POST", "/heroes/devices", otherToken, map[string]string{"id": uuid.NewString(), "pushToken": "tok-1"}); code != 200 {
		t.Fatalf("register other: %d", code)
	}
	if code := call("POST", "/heroes/devices", token, map[string]string{"id": device, "pushToken": "tok-1"}); code != 200 {
		t.Fatalf("register: %d", code)
	}
	// A refreshed token replaces the old one on the same device.
	if code := call("POST", "/heroes/devices", token, map[string]string{"id": device, "pushToken": "tok-2"}); code != 200 {
		t.Fatalf("refresh: %d", code)
	}
	// Two registrations of one token at once (start-up refresh racing a tap) both succeed, one device remains.
	codes := make(chan int, 2)
	for range 2 {
		go func() {
			codes <- call("POST", "/heroes/devices", token, map[string]string{"id": uuid.NewString(), "pushToken": "tok-race"})
		}()
	}
	if a, b := <-codes, <-codes; a != 200 || b != 200 || count(`SELECT count(*) FROM hero_devices WHERE push_token='tok-race'`) != 1 {
		t.Fatalf("concurrent registration: %d %d", a, b)
	}
	exec(`DELETE FROM hero_devices WHERE push_token='tok-race'`)
	if code := call("POST", "/heroes/devices", token, map[string]string{"id": device, "pushToken": "tok-2"}); code != 200 {
		t.Fatalf("re-register: %d", code)
	}
	if devices(hero) != 1 || devices(other) != 0 || count(`SELECT count(*) FROM hero_devices WHERE push_token='tok-2' AND id=$1::uuid`, device) != 1 {
		t.Fatalf("devices after moves: hero %d other %d", devices(hero), devices(other))
	}

	// Venue updates: claimed and live notify; a fresh listing does not.
	venue := uuid.NewString()
	exec(`INSERT INTO hero_venue_submissions(id,hero_id,partner_submission_id,venue_name)VALUES($1::uuid,$2::uuid,$1,'Mama Tee')`, venue, hero)
	notes := func(kind string) int {
		return count(`SELECT count(*) FROM hero_notifications WHERE hero_id=$1::uuid AND type=$2`, hero, kind)
	}
	if notes("venue_update") != 0 {
		t.Fatal("listing a venue should not notify")
	}
	exec(`UPDATE hero_venue_submissions SET stage='owner_joined',claimed_at=now() WHERE id=$1::uuid`, venue)
	if notes("venue_update") != 1 || count(`SELECT count(*) FROM hero_notification_push_deliveries p JOIN hero_notifications n ON n.id=p.notification_id WHERE n.hero_id=$1::uuid AND p.status='pending'`, hero) != 1 {
		t.Fatal("owner joined should queue one push")
	}
	// Venue push off: retain the inbox event without queueing a delivery.
	exec(`INSERT INTO hero_game_prefs(hero_id,onboarded,reminders)VALUES($1::uuid,TRUE,'{"streak":true,"venue":false}')`, hero)
	exec(`UPDATE hero_venue_submissions SET stage='in_review' WHERE id=$1::uuid`, venue)
	exec(`UPDATE hero_venue_submissions SET stage='live',live_at=now() WHERE id=$1::uuid`, venue)
	if notes("venue_update") != 2 || count(`SELECT count(*) FROM hero_notification_push_deliveries p JOIN hero_notifications n ON n.id=p.notification_id WHERE n.hero_id=$1::uuid AND n.type='venue_update'`, hero) != 1 {
		t.Fatal("disabled venue push must stay in the inbox without another delivery")
	}
	exec(`UPDATE hero_game_prefs SET reminders='{"streak":true,"venue":true}' WHERE hero_id=$1::uuid`, hero)

	// The shared worker sends Hero pushes as data-only web push with a TTL.
	var mu sync.Mutex
	var sent []map[string]any
	status := 200
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		raw, _ := io.ReadAll(req.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		sent = append(sent, body["message"].(map[string]any))
		code := status
		mu.Unlock()
		if code == 404 {
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"error":{"status":"NOT_FOUND","details":[{"errorCode":"UNREGISTERED"}]}}`))
			return
		}
		_, _ = w.Write([]byte(`{"name":"ok"}`))
	}))
	defer server.Close()
	sender := &fcmSender{projectID: "p", tokenSource: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "t"}), apiBaseURL: server.URL, client: server.Client()}
	deliver := func() bool {
		t.Helper()
		job, e := claimHeroPushDelivery(ctx, pool)
		if e != nil {
			t.Fatal(e)
		}
		if job == nil {
			return false
		}
		finishPushDelivery(ctx, pool, *job, sendClaimedPush(ctx, pool, sender, *job))
		return true
	}
	if !deliver() {
		t.Fatal("no delivery claimed")
	}
	msg := sent[0]
	data := msg["data"].(map[string]any)
	if msg["token"] != "tok-2" || msg["notification"] != nil || data["audience"] != "hero" || data["title"] != "Mama Tee: owner joined" || data["link"] == "" {
		t.Fatalf("payload: %v", msg)
	}
	if ttl := msg["webpush"].(map[string]any)["headers"].(map[string]any)["TTL"]; ttl != "86400" {
		t.Fatalf("venue TTL: %v", ttl)
	}
	if count(`SELECT count(*) FROM hero_notification_push_deliveries WHERE status='sent' AND device_id=$1::uuid`, device) != 1 {
		t.Fatal("delivery not marked sent")
	}

	// Daily goal reminder: not before the Hero's time (6 pm), once after it, never twice a day.
	lagos, _ := time.LoadLocation("Africa/Lagos")
	now := time.Now().In(lagos)
	at := func(h int) time.Time { return time.Date(now.Year(), now.Month(), now.Day(), h, 0, 0, 0, lagos) }
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `UPDATE heroes_settings SET xp_values=DEFAULT WHERE id=1`)
	})
	exec(`UPDATE heroes_settings SET xp_values='{}' WHERE id=1`)
	if err = queueHeroGoalReminders(ctx, pool, at(19)); err != nil || notes("goal_reminder") != 0 {
		t.Fatalf("reminder sent with no XP values set: %v %d", err, notes("goal_reminder"))
	}
	exec(`UPDATE heroes_settings SET xp_values='{"venue_listed":10}' WHERE id=1`)
	if err = queueHeroGoalReminders(ctx, pool, at(17)); err != nil || notes("goal_reminder") != 0 {
		t.Fatalf("reminder before 6 pm: %v %d", err, notes("goal_reminder"))
	}
	for range 2 {
		if err = queueHeroGoalReminders(ctx, pool, at(19)); err != nil {
			t.Fatal(err)
		}
	}
	if notes("goal_reminder") != 1 {
		t.Fatalf("goal reminders: %d", notes("goal_reminder"))
	}
	if !deliver() || sent[1]["data"].(map[string]any)["title"] != "Win your day" || sent[1]["webpush"].(map[string]any)["headers"].(map[string]any)["TTL"] != "14400" {
		t.Fatalf("goal reminder payload: %v", sent[len(sent)-1])
	}
	// Goal reminders off: none queued (the other Hero isn't onboarded, so gets none either).
	exec(`UPDATE hero_game_prefs SET reminders='{"streak":false,"venue":true}' WHERE hero_id=$1::uuid`, hero)
	exec(`DELETE FROM hero_notifications WHERE type='goal_reminder' AND hero_id=$1::uuid`, hero)
	if err = queueHeroGoalReminders(ctx, pool, at(19)); err != nil || notes("goal_reminder") != 0 {
		t.Fatalf("reminder with setting off: %v", err)
	}
	if count(`SELECT count(*) FROM hero_notifications WHERE hero_id=$1::uuid`, other) != 0 {
		t.Fatal("other Hero got notifications")
	}

	// An unregistered token is removed and the push is not retried.
	mu.Lock()
	status = 404
	mu.Unlock()
	exec(`UPDATE hero_venue_submissions SET stage='needs_changes' WHERE id=$1::uuid`, venue)
	if !deliver() || devices(hero) != 0 {
		t.Fatalf("unregistered token kept: %d", devices(hero))
	}
	if deliver() {
		t.Fatal("dead delivery retried")
	}

	// Signing out removes the device; removing it directly works too.
	if code := call("POST", "/heroes/devices", token, map[string]string{"id": device, "pushToken": "tok-3"}); code != 200 || devices(hero) != 1 {
		t.Fatalf("re-register: %d", code)
	}
	if code := call("DELETE", "/heroes/devices/"+device, otherToken, nil); code != 204 || devices(hero) != 1 {
		t.Fatal("another Hero removed this device")
	}
	if code := call("POST", "/heroes/auth/logout", token, nil); code != 200 || devices(hero) != 0 {
		t.Fatalf("logout kept device: %d %d", code, devices(hero))
	}
}
