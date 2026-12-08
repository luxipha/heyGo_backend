package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	shareddb "github.com/luxipha/heyGo_backend/shared/db"
	"golang.org/x/oauth2"
)

// Run only against a disposable database: the immutable financial fixtures are retained.
func TestWebNotificationEventsAndAccess(t *testing.T) {
	dsn := os.Getenv("WEB_NOTIFICATIONS_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("Disposable notification database required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool, e := shareddb.NewPostgresPool(ctx, shareddb.Config{URL: dsn, MaxConns: 4})
	if e != nil {
		t.Fatal(e)
	}
	defer pool.Close()
	if e = shareddb.Migrate(ctx, pool); e != nil {
		t.Fatal(e)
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
	hero, other, driver, staff, support := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	exec(`INSERT INTO heroes_accounts(id,email,name,referral_code)VALUES($1::uuid,$1||'@example.test','Hero',$1),($2::uuid,$2||'@example.test','Other',$2)`, hero, other)
	exec(`INSERT INTO users(id,casper_id_user_id,human_id,roles)VALUES($1::uuid,$1,$1,ARRAY['driver'])`, driver)
	exec(`INSERT INTO admin_users(id,username,password_hash,role)VALUES($1::uuid,$1,'unused','finance'),($2::uuid,$2,'unused','support')`, staff, support)
	heroToken, otherToken := strings.Repeat("a", 64)+hero, strings.Repeat("b", 64)+other
	adminToken, supportToken := strings.Repeat("c", 64)+staff, strings.Repeat("d", 64)+support
	exec(`INSERT INTO heroes_sessions(token_hash,hero_id,expires_at)VALUES($1,$2::uuid,now()+interval '1 day'),($3,$4::uuid,now()+interval '1 day')`, heroesHash(heroToken), hero, heroesHash(otherToken), other)
	exec(`INSERT INTO admin_sessions(token_hash,admin_id,expires_at)VALUES($1,$2::uuid,now()+interval '1 day'),($3,$4::uuid,now()+interval '1 day')`, adminTokenHash(adminToken), staff, adminTokenHash(supportToken), support)
	r := gin.New()
	registerHeroesRoutes(r, pool)
	registerAdminRoutes(r, pool, nil)
	call := func(method, path, token, body string, csrf bool) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if strings.HasPrefix(path, "/heroes") {
			req.Header.Set("Authorization", "Bearer "+token)
		} else {
			req.AddCookie(&http.Cookie{Name: adminCookieName, Value: token})
			if csrf {
				req.Header.Set("X-CSRF-Token", adminCSRF(token))
			}
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
	want := func(w *httptest.ResponseRecorder, status int) {
		t.Helper()
		if w.Code != status {
			t.Fatalf("got %d want %d: %s", w.Code, status, w.Body.String())
		}
	}
	device := uuid.NewString()
	want(call("POST", "/admin/notification-devices", adminToken, `{"id":"`+device+`","pushToken":"staff-token"}`, false), 403)
	want(call("POST", "/admin/notification-devices", adminToken, `{"id":"`+device+`","pushToken":"staff-token"}`, true), 200)
	want(call("GET", "/admin/notifications", "", "", false), 401)
	want(call("POST", "/heroes/devices", heroToken, `{"id":"`+uuid.NewString()+`","pushToken":"hero-token"}`, false), 200)
	// Exercise the real document, support and venue triggers, not synthetic inbox inserts.
	exec(`INSERT INTO driver_profiles(driver_id)VALUES($1::uuid)`, driver)
	exec(`INSERT INTO driver_documents_records(id,driver_id,type,status,storage_key)VALUES($1::uuid,$2::uuid,'driver_license','pending','test')`, uuid.NewString(), driver)
	supportCase := uuid.NewString()
	exec(`INSERT INTO support_cases(id,opened_by,audience,topic_code,subject)VALUES($1::uuid,$2::uuid,'driver','payment','Test case')`, supportCase, driver)
	exec(`INSERT INTO support_case_messages(id,case_id,sender_kind,sender_user_id,client_message_id,body)VALUES($1::uuid,$2::uuid,'user',$3::uuid,$1::uuid,'Initial message')`, uuid.NewString(), supportCase, driver)
	reply := uuid.NewString()
	exec(`INSERT INTO support_case_messages(id,case_id,sender_kind,sender_user_id,client_message_id,body)VALUES($1::uuid,$2::uuid,'user',$3::uuid,$1::uuid,'Follow up')`, reply, supportCase, driver)
	safetyCase := uuid.NewString()
	exec(`INSERT INTO support_cases(id,opened_by,audience,topic_code,subject)VALUES($1::uuid,$2::uuid,'driver','safety','Test safety')`, safetyCase, driver)
	venue := uuid.NewString()
	exec(`INSERT INTO hero_venue_submissions(id,hero_id,partner_submission_id,venue_name,stage)VALUES($1::uuid,$2::uuid,$1,'Test venue','waiting_for_owner')`, venue, hero)
	exec(`UPDATE hero_venue_submissions SET stage='owner_joined' WHERE id=$1::uuid`, venue)
	for _, key := range []string{"signup:" + driver, "case:" + supportCase, "message:" + reply} {
		if count(`SELECT count(*) FROM admin_notifications WHERE dedupe_key=$1`, key) != 1 {
			t.Fatalf("missing staff event %s", key)
		}
	}
	if count(`SELECT count(*) FROM admin_notifications WHERE dedupe_key LIKE 'incident:'||(SELECT id::text FROM safety_incidents WHERE case_id=$1::uuid)||':%'`, safetyCase) == 0 {
		t.Fatal("missing safety event")
	}
	referral, stage := uuid.NewString(), uuid.NewString()
	exec(`INSERT INTO referral_attributions(id,invitee_id,hero_id,inviter_role,invitee_role,settings_version,reward_kobo,trip_target) SELECT $1::uuid,$2::uuid,$3::uuid,'hero','driver',version,500000,10 FROM referral_settings ORDER BY version DESC LIMIT 1`, referral, driver, hero)
	exec(`INSERT INTO hero_referral_stages(id,referral_id,position,trip_target,reward_kobo,approval_mode)VALUES($1::uuid,$2::uuid,1,10,500000,'manual')`, stage, referral)
	exec(`UPDATE referral_attributions SET onboarded_at=now() WHERE id=$1::uuid`, referral)
	exec(`INSERT INTO driver_first_online(driver_id)VALUES($1::uuid) ON CONFLICT DO NOTHING`, driver)
	exec(`INSERT INTO driver_first_online(driver_id)VALUES($1::uuid) ON CONFLICT DO NOTHING`, driver)
	exec(`UPDATE hero_referral_stages SET qualified_at=now() WHERE id=$1::uuid`, stage)
	exec(`UPDATE hero_referral_stages SET qualified_at=qualified_at WHERE id=$1::uuid`, stage)
	exec(`INSERT INTO heroes_wallet_entries(id,hero_id,stage_id,amount_kobo)VALUES($1::uuid,$2::uuid,$3::uuid,500000)`, uuid.NewString(), hero, stage)
	for _, kind := range []string{"driver_approved", "driver_first_online", "reward_qualified", "reward_credited"} {
		if count(`SELECT count(*) FROM hero_notifications WHERE hero_id=$1::uuid AND type=$2`, hero, kind) != 1 {
			t.Fatalf("missing or duplicate %s", kind)
		}
	}
	bank, payment := uuid.NewString(), uuid.NewString()
	exec(`INSERT INTO heroes_bank_accounts(id,hero_id,bank_name,account_name_ciphertext,account_number_ciphertext,account_number_masked)VALUES($1::uuid,$2::uuid,'Test','x','x','****1234')`, bank, hero)
	exec(`INSERT INTO heroes_manual_payments(id,hero_id,bank_account_id,amount_kobo,reference,paid_at,recorded_by)VALUES($1::uuid,$2::uuid,$3::uuid,500000,$1,now(),$4::uuid)`, payment, hero, bank, staff)
	exec(`INSERT INTO heroes_payment_reversals(payment_id,reason,recorded_by)VALUES($1::uuid,'Test reversal',$2::uuid)`, payment, staff)
	payout := uuid.NewString()
	exec(`INSERT INTO hero_stage_payouts(id,stage_id,hero_id,bank_account_id,amount_kobo,reference,status)VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,500000,$1,'FAILED')`, payout, stage, hero, bank)
	earning := uuid.NewString()
	exec(`INSERT INTO hero_venue_earnings(id,hero_id,partner_order_id,amount_kobo)VALUES($1::uuid,$2::uuid,$1,10000)`, earning, hero)
	if count(`SELECT count(*) FROM hero_notifications WHERE hero_id=$1::uuid AND type='payout_paid'`, hero) != 1 {
		t.Fatal("payment missing")
	}
	if count(`SELECT count(*) FROM hero_notifications WHERE hero_id=$1::uuid AND type='payout_problem'`, hero) != 2 {
		t.Fatal("payout problems missing")
	}
	if count(`SELECT count(*) FROM hero_notifications WHERE hero_id=$1::uuid AND type='venue_earning'`, hero) != 1 {
		t.Fatal("venue earning missing")
	}
	w := call("GET", "/heroes/notifications", otherToken, "", false)
	want(w, 200)
	if !strings.Contains(w.Body.String(), `"items":[]`) {
		t.Fatal("other Hero saw private events")
	}
	var id string
	if e := pool.QueryRow(ctx, `SELECT id::text FROM hero_notifications WHERE hero_id=$1::uuid LIMIT 1`, hero).Scan(&id); e != nil {
		t.Fatal(e)
	}
	want(call("POST", "/heroes/notifications/"+id+"/read", otherToken, "{}", false), 204)
	if count(`SELECT count(*) FROM hero_notifications WHERE id=$1::bigint AND read_at IS NOT NULL`, id) != 0 {
		t.Fatal("other Hero marked a notification read")
	}
	want(call("POST", "/heroes/notifications/"+id+"/read", heroToken, "{}", false), 204)
	if count(`SELECT count(*) FROM hero_notifications WHERE id=$1::bigint AND read_at IS NOT NULL`, id) != 1 {
		t.Fatal("read not persisted")
	}
	want(call("POST", "/heroes/game/prefs", heroToken, `{"reminders":{"drivers":false,"earnings":false}}`, false), 200)
	if count(`SELECT hero_notification_allowed($1::uuid,'reward_credited')::int`, hero) != 0 {
		t.Fatal("Hero preference ignored")
	}
	// Staff inbox permissions and read state are enforced per current user.
	w = call("GET", "/admin/notifications", supportToken, "", false)
	want(w, 200)
	if strings.Contains(w.Body.String(), "reward milestone") {
		t.Fatal("support saw finance events")
	}
	w = call("GET", "/admin/notifications", adminToken, "", false)
	want(w, 200)
	var feed struct {
		Data struct {
			Items  []webNotification `json:"items"`
			Unread int               `json:"unreadCount"`
		} `json:"data"`
	}
	if e = json.Unmarshal(w.Body.Bytes(), &feed); e != nil || len(feed.Data.Items) == 0 {
		t.Fatal("finance inbox missing", w.Body.String())
	}
	id = feed.Data.Items[0].ID
	want(call("POST", "/admin/notifications/"+id+"/read", supportToken, "{}", true), 204)
	if count(`SELECT count(*) FROM admin_notification_reads WHERE admin_id=$1::uuid`, support) != 0 {
		t.Fatal("cross-role read allowed")
	}
	want(call("POST", "/admin/notifications/"+id+"/read", adminToken, "{}", true), 204)
	if count(`SELECT count(*) FROM admin_notification_reads WHERE admin_id=$1::uuid`, staff) != 1 {
		t.Fatal("staff read missing")
	}
	// Delivery re-checks preferences, roles and sessions after enqueueing.
	var job *pendingPushDelivery
	for i := 0; i < 100; i++ {
		job, e = claimAdminPushDelivery(ctx, pool)
		if e != nil {
			t.Fatal(e)
		}
		if job == nil {
			t.Fatal("missing admin push job")
		}
		if job.Token == "staff-token" && job.Type == "finance" && adminPushStillAllowed(ctx, pool, *job) {
			break
		}
		finishAdminPushDelivery(ctx, pool, *job, nil)
	}
	if !adminPushStillAllowed(ctx, pool, *job) {
		t.Fatal("eligible finance push blocked")
	}
	want(call("PUT", "/admin/notification-preferences", adminToken, `{"finance":false}`, true), 200)
	if adminPushStillAllowed(ctx, pool, *job) {
		t.Fatal("disabled category still delivers")
	}
	want(call("PUT", "/admin/notification-preferences", adminToken, `{"finance":true}`, true), 200)
	exec(`UPDATE admin_users SET role='support' WHERE id=$1::uuid`, staff)
	if adminPushStillAllowed(ctx, pool, *job) {
		t.Fatal("revoked permission still delivers")
	}
	exec(`UPDATE admin_users SET role='finance' WHERE id=$1::uuid`, staff)
	// The real FCM serializer sends data-only Admin messages with a same-site link.
	var payload struct {
		Message struct {
			Token        string            `json:"token"`
			Data         map[string]string `json:"data"`
			Notification any               `json:"notification"`
		} `json:"message"`
	}
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if e := json.Unmarshal(raw, &payload); e != nil {
			t.Error(e)
		}
		_, _ = w.Write([]byte(`{"name":"accepted"}`))
	}))
	defer provider.Close()
	sender := &fcmSender{projectID: "test", tokenSource: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test"}), apiBaseURL: provider.URL, client: provider.Client()}
	if e = sendClaimedPush(ctx, pool, sender, *job); e != nil {
		t.Fatal(e)
	}
	if payload.Message.Token != "staff-token" || payload.Message.Data["audience"] != "admin" || payload.Message.Data["link"] == "" || payload.Message.Notification != nil {
		t.Fatalf("wrong Admin push: %+v", payload)
	}
	finishPushDelivery(ctx, pool, *job, errors.New("temporary provider failure"))
	if count(`SELECT count(*) FROM admin_notification_push_deliveries WHERE id=$1 AND status='pending' AND next_attempt_at>now()`, job.ID) != 1 {
		t.Fatal("provider failure was not scheduled for retry")
	}
	exec(`UPDATE admin_notification_push_deliveries SET next_attempt_at=now() WHERE id=$1`, job.ID)
	// Reclaim the same leased job, then ensure a rotated token is not deleted by an old response.
	var retry *pendingPushDelivery
	for i := 0; i < 100; i++ {
		retry, e = claimAdminPushDelivery(ctx, pool)
		if e != nil || retry == nil {
			t.Fatal("retry missing", e)
		}
		if retry.ID == job.ID {
			break
		}
		finishAdminPushDelivery(ctx, pool, *retry, nil)
	}
	if retry.ID != job.ID || retry.Attempts != job.Attempts+1 {
		t.Fatal("retry attempt did not advance")
	}
	exec(`UPDATE admin_devices SET push_token='rotated-token' WHERE id=$1::uuid`, device)
	finishPushDelivery(ctx, pool, *retry, errFCMUnregistered)
	if count(`SELECT count(*) FROM admin_devices WHERE id=$1::uuid AND push_token='rotated-token'`, device) != 1 {
		t.Fatal("old response removed rotated token")
	}
	exec(`UPDATE admin_devices SET push_token='staff-token' WHERE id=$1::uuid`, device)
	exec(`SELECT admin_event_note('finance','finance.read',$1,'Test update','Review Finance','/?view=finance')`, uuid.NewString())
	for i := 0; i < 100; i++ {
		job, e = claimAdminPushDelivery(ctx, pool)
		if e != nil || job == nil {
			t.Fatal("session check job missing", e)
		}
		if job.Token == "staff-token" && adminPushStillAllowed(ctx, pool, *job) {
			break
		}
		finishAdminPushDelivery(ctx, pool, *job, nil)
	}
	if !adminPushStillAllowed(ctx, pool, *job) {
		t.Fatal("valid session unexpectedly blocked")
	}
	exec(`UPDATE admin_sessions SET revoked_at=now() WHERE admin_id=$1::uuid`, staff)
	if adminPushStillAllowed(ctx, pool, *job) {
		t.Fatal("signed out staff still receives push")
	}
	want(call("GET", "/admin/notifications?before=bad", supportToken, "", false), 400)
	exec(`INSERT INTO admin_notifications(category,permission,dedupe_key,title,message,link) SELECT 'support','support.read',$1||':'||i,'Support update','New reply','/?view=support' FROM generate_series(1,52)i`, uuid.NewString())
	w = call("GET", "/admin/notifications", supportToken, "", false)
	want(w, 200)
	var page struct {
		Data struct {
			Items   []webNotification `json:"items"`
			HasMore bool              `json:"hasMore"`
		} `json:"data"`
	}
	if e = json.Unmarshal(w.Body.Bytes(), &page); e != nil || len(page.Data.Items) != 50 || !page.Data.HasMore {
		t.Fatal("pagination missing", w.Body.String())
	}
	last := page.Data.Items[49].ID
	w = call("GET", "/admin/notifications?before="+last, supportToken, "", false)
	want(w, 200)
	if strings.Contains(w.Body.String(), `"id":"`+last+`"`) {
		t.Fatal("cursor duplicated boundary item")
	}

}
