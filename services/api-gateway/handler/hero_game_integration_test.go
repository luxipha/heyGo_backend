package handler

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	shareddb "github.com/luxipha/heyGo_backend/shared/db"
)

func TestHeroesGameSettingsValidation(t *testing.T) {
	goals := map[string]int{"Easy": 20, "Steady": 50, "Hustle": 100}
	if !validHeroGameSettings(map[string]int{"venue_live": 100}, goals) {
		t.Fatal("valid XP rejected")
	}
	for _, xp := range []map[string]int{{"nudge": 5}, {"venue_live": -1}, {"venue_live": 1001}} {
		if validHeroGameSettings(xp, goals) {
			t.Fatalf("invalid XP accepted: %v", xp)
		}
	}
	for _, g := range []map[string]int{{"Easy": 20, "Steady": 50}, {"Easy": 0, "Steady": 50, "Hustle": 100}, {"Easy": 20, "Steady": 50, "Hustle": 100, "Max": 5}} {
		if validHeroGameSettings(nil, g) {
			t.Fatalf("invalid goals accepted: %v", g)
		}
	}
}

func TestHeroesGameXPLedgerAndDayWon(t *testing.T) {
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
	// heroes_settings is a shared row: put it back for the other tests.
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `UPDATE heroes_settings SET xp_values=DEFAULT,goal_xp=DEFAULT WHERE id=1`)
	})

	hero, other, driver, staff := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	exec(`INSERT INTO heroes_accounts(id,email,name,referral_code)VALUES($1::uuid,$1||'@example.test','Game Hero',$1),($2::uuid,$2||'@example.test','Other Hero',$2)`, hero, other)
	exec(`INSERT INTO users(id,roles)VALUES($1::uuid,ARRAY['driver'])`, driver)
	exec(`INSERT INTO admin_users(id,username,password_hash)VALUES($1::uuid,$1,'test')`, staff)

	gin.SetMode(gin.TestMode)
	r := gin.New()
	registerHeroesRoutes(r, pool)
	admin := &adminAPI{pool: pool}
	r.PUT("/admin/heroes/settings", func(c *gin.Context) {
		c.Set("admin", adminIdentity{ID: staff, Role: "super_admin"})
		admin.saveHeroesSettings(c)
	})
	token, otherToken := uuid.NewString(), uuid.NewString()
	exec(`INSERT INTO heroes_sessions(token_hash,hero_id,expires_at)VALUES($1,$2::uuid,now()+interval '1 hour'),($3,$4::uuid,now()+interval '1 hour')`, heroesHash(token), hero, heroesHash(otherToken), other)
	call := func(method, path, tok string, body any) (int, map[string]any) {
		t.Helper()
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(method, path, strings.NewReader(string(raw)))
		req.Header.Set("Content-Type", "application/json")
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		var out map[string]any
		if json.Unmarshal(w.Body.Bytes(), &out) != nil {
			t.Fatalf("invalid response %d %s", w.Code, w.Body.String())
		}
		return w.Code, out
	}
	game := func(tok string) map[string]any {
		t.Helper()
		code, out := call("GET", "/heroes/game", tok, nil)
		if code != 200 {
			t.Fatalf("game: %d %v", code, out)
		}
		return out["data"].(map[string]any)
	}
	num := func(v any) int { return int(v.(float64)) }

	// The Game needs a session.
	if code, _ := call("GET", "/heroes/game", "", nil); code != 401 {
		t.Fatalf("unauthenticated game: %d", code)
	}

	// Starting values ship with the migration, so the Game works before Admin tunes them.
	var shipped map[string]int
	if err = pool.QueryRow(ctx, `UPDATE heroes_settings SET xp_values=DEFAULT WHERE id=1 RETURNING xp_values`).Scan(&shipped); err != nil {
		t.Fatal(err)
	}
	if len(shipped) != 6 || shipped["venue_live"] != 100 || shipped["driver_first_online"] != 50 || !validHeroGameSettings(shipped, map[string]int{"Easy": 20, "Steady": 50, "Hustle": 100}) {
		t.Fatalf("shipped XP values: %v", shipped)
	}
	// An event while every value is unset is recorded at 0 and never back-paid later.
	exec(`UPDATE heroes_settings SET xp_values='{}' WHERE id=1`)
	early := uuid.NewString()
	exec(`INSERT INTO hero_venue_submissions(id,hero_id,partner_submission_id,venue_name)VALUES($1::uuid,$2::uuid,$1,'Early Kitchen')`, early, hero)
	g := game(token)
	if num(g["xpToday"]) != 0 || len(g["history"].([]any)) != 0 || g["dayWon"].(bool) || g["prefsSaved"].(bool) {
		t.Fatalf("zero-value event should not show: %v", g)
	}

	// Admin settings: unknown events and out-of-range values are refused.
	if code, _ := call("PUT", "/admin/heroes/settings", "", map[string]any{"xpValues": map[string]int{"nudge": 5}}); code != 400 {
		t.Fatalf("unknown XP event accepted: %d", code)
	}
	if code, _ := call("PUT", "/admin/heroes/settings", "", map[string]any{"goalXp": map[string]int{"Easy": 0, "Steady": 50, "Hustle": 100}}); code != 400 {
		t.Fatalf("zero goal accepted: %d", code)
	}
	xp := map[string]int{"venue_listed": 10, "owner_claimed": 20, "venue_live": 100, "venue_orders": 150, "driver_signed_up": 20}
	if code, out := call("PUT", "/admin/heroes/settings", "", map[string]any{"xpValues": xp}); code != 200 {
		t.Fatalf("save XP values: %d %v", code, out)
	}
	if num(game(token)["xpToday"]) != 0 {
		t.Fatal("an event recorded at 0 was back-paid after Admin set values")
	}

	// A venue listed, claimed, live and at 10 orders, plus a driver who signed up.
	venue := uuid.NewString()
	exec(`INSERT INTO hero_venue_submissions(id,hero_id,partner_submission_id,venue_name)VALUES($1::uuid,$2::uuid,$1,'Mama Tee')`, venue, hero)
	exec(`UPDATE hero_venue_submissions SET stage='owner_joined',claimed_at=now() WHERE id=$1::uuid`, venue)
	exec(`UPDATE hero_venue_submissions SET stage='live',live_at=now() WHERE id=$1::uuid`, venue)
	for i := range 9 {
		exec(`INSERT INTO hero_venue_earnings(id,hero_id,partner_order_id,venue_name,amount_kobo,venue_ref,delivered_at)VALUES($1::uuid,$2::uuid,$1,'Mama Tee',1000,$3,now()-make_interval(mins=>$4))`, uuid.NewString(), hero, venue, 20-i)
	}
	if num(game(token)["xpToday"]) != 130 {
		t.Fatal("9 orders should not award the 10-order XP")
	}
	exec(`INSERT INTO hero_venue_earnings(id,hero_id,partner_order_id,venue_name,amount_kobo,venue_ref,delivered_at)VALUES($1::uuid,$2::uuid,$1,'Mama Tee',1000,$3,now())`, uuid.NewString(), hero, venue)
	exec(`INSERT INTO referral_attributions(id,hero_id,invitee_id,inviter_role,invitee_role,settings_version,reward_kobo,trip_target,linked_at,onboarded_at)SELECT $1::uuid,$2::uuid,$3::uuid,'hero','driver',version,700000,10,now()-interval '1 hour',now() FROM referral_settings ORDER BY version DESC LIMIT 1`, uuid.NewString(), hero, driver)

	g = game(token)
	if num(g["xpToday"]) != 300 || num(g["xp90"]) != 300 {
		t.Fatalf("expected 300 XP today, got %v", g)
	}
	if !g["dayWon"].(bool) || len(g["daysWon"].([]any)) != 1 {
		t.Fatalf("Steady goal (50) should be won: %v", g)
	}
	history := g["history"].([]any)
	if len(history) != 5 {
		t.Fatalf("expected 5 history entries, got %v", history)
	}
	kinds := map[string]int{}
	for _, h := range history {
		kinds[h.(map[string]any)["kind"].(string)]++
	}
	if kinds["Venues"] != 4 || kinds["Drivers"] != 1 {
		t.Fatalf("history kinds: %v", kinds)
	}
	// Retries never double-count.
	if again := game(token); num(again["xpToday"]) != 300 || len(again["history"].([]any)) != 5 {
		t.Fatalf("second read changed totals: %v", again)
	}
	// Other Heroes see none of it.
	if o := game(otherToken); num(o["xpToday"]) != 0 || len(o["history"].([]any)) != 0 {
		t.Fatalf("other Hero sees XP: %v", o)
	}

	// Streaks: today alone is 1. Adding yesterday and the day before makes 3; an older
	// 5-day run outside the 90-day list still counts as the best.
	if num(g["streak"]) != 1 || num(g["bestStreak"]) != 1 {
		t.Fatalf("streak after first win: %v", g)
	}
	for _, back := range []int{1, 2, 120, 121, 122, 123, 124} {
		exec(`INSERT INTO hero_days_won(hero_id,day,goal,goal_xp,xp)VALUES($1::uuid,(now() AT TIME ZONE 'Africa/Lagos')::date-$2::int,'Steady',50,60)`, hero, back)
	}
	if s := game(token); num(s["streak"]) != 3 || num(s["bestStreak"]) != 5 || len(s["daysWon"].([]any)) != 3 {
		t.Fatalf("streaks: %v %v %v", s["streak"], s["bestStreak"], s["daysWon"])
	}
	if o := game(otherToken); num(o["streak"]) != 0 || num(o["bestStreak"]) != 0 {
		t.Fatalf("other Hero has a streak: %v", o)
	}

	// Venue stage history: listed, owner joined, live.
	var stages int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM hero_venue_stage_history WHERE submission_id=$1::uuid`, venue).Scan(&stages); err != nil || stages != 3 {
		t.Fatalf("stage history rows: %d %v", stages, err)
	}
	// Ledger, days won and stage history are permanent.
	for _, q := range []string{
		`UPDATE hero_xp_ledger SET points=999 WHERE hero_id=$1::uuid`,
		`DELETE FROM hero_days_won WHERE hero_id=$1::uuid`,
		`DELETE FROM hero_venue_stage_history WHERE submission_id IN (SELECT id FROM hero_venue_submissions WHERE hero_id=$1::uuid)`,
	} {
		if _, e := pool.Exec(ctx, q, hero); e == nil {
			t.Fatalf("permanent record changed: %s", q)
		}
	}

	// Preferences: validated, partial, and the goal drives the day's target.
	if code, _ := call("POST", "/heroes/game/prefs", token, map[string]any{"goal": "Max"}); code != 400 {
		t.Fatalf("invalid goal accepted: %d", code)
	}
	if code, _ := call("POST", "/heroes/game/prefs", token, map[string]any{"reminders": map[string]bool{"spam": true}}); code != 400 {
		t.Fatalf("unknown reminder accepted: %d", code)
	}
	// Zones are the approved driver regions; a Hero's area must be one of them.
	approver, zone := uuid.NewString(), "HERO_GAME_"+strings.ToUpper(uuid.NewString()[:8])
	exec(`INSERT INTO admin_users(id,username,password_hash)VALUES($1::uuid,$1,'test')`, approver)
	exec(`INSERT INTO trip_geofences(id,kind,code,name,version,boundary,status,effective_from,created_by,approved_by,approved_at) VALUES($1::uuid,'region',$2,'Game Test Region',1,ST_GeomFromText('MULTIPOLYGON(((100 20,101 20,101 21,100 21,100 20)))',4326),'approved',NOW()-INTERVAL '1 day',$3::uuid,$4::uuid,NOW()),($5::uuid,'region',$2||'_DRAFT','Draft Region',1,ST_GeomFromText('MULTIPOLYGON(((100 20,101 20,101 21,100 21,100 20)))',4326),'draft',NOW()-INTERVAL '1 day',$3::uuid,NULL,NULL)`, uuid.NewString(), zone, staff, approver, uuid.NewString())
	code, out := call("GET", "/heroes/zones", token, nil)
	if code != 200 {
		t.Fatalf("zones: %d %v", code, out)
	}
	listed := map[string]string{}
	for _, z := range out["data"].([]any) {
		m := z.(map[string]any)
		listed[m["code"].(string)] = m["name"].(string)
	}
	if listed[zone] != "Game Test Region" || listed[zone+"_DRAFT"] != "" {
		t.Fatalf("zones should list approved regions only: %v", listed)
	}
	for _, bad := range []string{"Yaba", zone + "_DRAFT"} {
		if code, _ := call("POST", "/heroes/game/prefs", token, map[string]any{"area": bad}); code != 400 {
			t.Fatalf("unknown zone %q accepted: %d", bad, code)
		}
	}
	// Onboarding saves area first, then goal, then onboarded: the goal still applies today.
	for _, body := range []map[string]any{{"area": zone}, {"goal": "Hustle", "reminders": map[string]bool{"tips": true}}, {"onboarded": true}} {
		if code, out := call("POST", "/heroes/game/prefs", token, body); code != 200 {
			t.Fatalf("save prefs: %d %v", code, out)
		}
	}
	g = game(token)
	if !g["prefsSaved"].(bool) {
		t.Fatal("prefs should be marked saved")
	}
	prefs := g["prefs"].(map[string]any)
	if prefs["area"] != zone || prefs["goal"] != "Hustle" || prefs["reminderTime"] != "6 pm" || !prefs["reminders"].(map[string]any)["tips"].(bool) || !prefs["reminders"].(map[string]any)["streak"].(bool) {
		t.Fatalf("prefs: %v", prefs)
	}
	if num(g["goal"].(map[string]any)["xp"]) != 100 {
		t.Fatalf("goal: %v", g["goal"])
	}
	// Later goal changes start tomorrow: today is still judged on Hustle.
	for _, goal := range []string{"Easy", "Steady"} {
		if code, out := call("POST", "/heroes/game/prefs", token, map[string]any{"goal": goal}); code != 200 {
			t.Fatalf("change goal: %d %v", code, out)
		}
		g = game(token)
		if g["prefs"].(map[string]any)["goal"] != goal || g["goal"].(map[string]any)["name"] != "Hustle" || num(g["goal"].(map[string]any)["xp"]) != 100 {
			t.Fatalf("goal change applied today: %v %v", g["prefs"], g["goal"])
		}
	}
	var from string
	if err = pool.QueryRow(ctx, `SELECT to_char(goal_from,'YYYY-MM-DD') FROM hero_game_prefs WHERE hero_id=$1::uuid`, hero).Scan(&from); err != nil || from != time.Now().In(lagosTZ(t)).AddDate(0, 0, 1).Format("2006-01-02") {
		t.Fatalf("goal_from: %s %v", from, err)
	}
}

func lagosTZ(t *testing.T) *time.Location {
	t.Helper()
	l, err := time.LoadLocation("Africa/Lagos")
	if err != nil {
		t.Fatal(err)
	}
	return l
}
