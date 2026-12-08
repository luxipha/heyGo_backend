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

func TestHeroesDriverDetail(t *testing.T) {
	dsn := os.Getenv("HEROES_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("Disposable database required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	pool, err := shareddb.NewPostgresPool(ctx, shareddb.Config{URL: dsn, MaxConns: 5})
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
	hero, other, driver, fresh := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	token, otherToken := uuid.NewString(), uuid.NewString()
	for id, session := range map[string]string{hero: token, other: otherToken} {
		exec(`INSERT INTO heroes_accounts(id,email,name,referral_code)VALUES($1::uuid,$1||'@example.test','Hero','D-'||upper(substr($1::text,1,12)))`, id)
		exec(`INSERT INTO heroes_sessions(token_hash,hero_id,expires_at)VALUES($1,$2::uuid,now()+interval '1 day')`, heroesHash(session), id)
	}
	phone := "+23481" + driver[:8]
	exec(`INSERT INTO users(id,roles,phone_e164,phone_verified_at)VALUES($1::uuid,ARRAY['driver'],$2,now())`, driver, phone)
	exec(`INSERT INTO users(id,roles)VALUES($1::uuid,'{}')`, fresh)
	exec(`INSERT INTO driver_profiles(driver_id,display_name,manual_verification_status)VALUES($1::uuid,'Detail Driver','approved')`, driver)
	exec(`INSERT INTO driver_vehicles(driver_id,package_slug,review_status,approval_status,make,model)VALUES($1::uuid,'sedan','pending','pending','Kia','Rio')`, driver)
	exec(`INSERT INTO driver_documents(id,driver_id,type,status,storage_key,rejection_reason)VALUES(gen_random_uuid(),$1::uuid,'driver_license','under_review','secret-key',''),(gen_random_uuid(),$1::uuid,'vehicle_license','rejected','secret-key','photo blurry')`, driver)
	referral, freshReferral := uuid.NewString(), uuid.NewString()
	for id, invitee := range map[string]string{referral: driver, freshReferral: fresh} {
		exec(`INSERT INTO referral_attributions(id,hero_id,invitee_id,inviter_role,invitee_role,settings_version,reward_kobo,trip_target)VALUES($1::uuid,$2::uuid,$3::uuid,'hero','driver',1,700000,10)`, id, hero, invitee)
	}
	exec(`INSERT INTO hero_referral_stages(id,referral_id,position,trip_target,reward_kobo,approval_mode)VALUES(gen_random_uuid(),$1::uuid,0,0,200000,'manual'),(gen_random_uuid(),$1::uuid,1,10,700000,'manual')`, referral)

	var previous string
	if err = pool.QueryRow(ctx, `SELECT mode FROM driver_requirement_config WHERE type='vehicle_inspection' AND vehicle_type='car'`).Scan(&previous); err != nil {
		t.Fatal(err)
	}
	defer exec(`UPDATE driver_requirement_config SET mode=$1 WHERE type='vehicle_inspection' AND vehicle_type='car'`, previous)

	gin.SetMode(gin.TestMode)
	r := gin.New()
	registerHeroesRoutes(r, pool)
	get := func(path, session string) (int, string, map[string]any) {
		t.Helper()
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("Authorization", "Bearer "+session)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		var out struct {
			Data map[string]any `json:"data"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, w.Body.String(), out.Data
	}
	requirement := func(data map[string]any, kind string) map[string]any {
		list, _ := data["requirements"].([]any)
		for _, item := range list {
			if m := item.(map[string]any); m["type"] == kind {
				return m
			}
		}
		return nil
	}

	exec(`UPDATE driver_requirement_config SET mode='optional' WHERE type='vehicle_inspection' AND vehicle_type='car'`)
	code, body, data := get("/heroes/drivers/"+referral, token)
	if code != 200 {
		t.Fatal(code, body)
	}
	for kind, status := range map[string]string{"identity": "approved", "driver_license": "in_review", "vehicle_license": "rejected", "vehicle_inspection": "missing"} {
		if item := requirement(data, kind); item == nil || item["status"] != status {
			t.Fatalf("%s: want %s: %s", kind, status, body)
		}
	}
	if requirement(data, "vehicle_inspection")["optional"] != true || requirement(data, "vehicle_license")["reason"] != "photo blurry" {
		t.Fatal(body)
	}
	for _, private := range []string{phone, "secret-key", driver} {
		if strings.Contains(body, private) {
			t.Fatal("private data exposed: " + body)
		}
	}
	activation := data["activation"].(map[string]any)
	stages := data["stages"].([]any)
	if data["vehicle"] != "Kia Rio" || activation["status"] != "waiting" || activation["rewardKobo"] != 200000.0 || len(stages) != 1 || stages[0].(map[string]any)["rewardKobo"] != 500000.0 {
		t.Fatal(body)
	}
	code, body, data = get("/heroes/stages?split=true", token)
	if code != 200 {
		t.Fatal(code, body)
	}
	amounts := map[string]float64{}
	for _, raw := range data["items"].([]any) {
		item := raw.(map[string]any)
		if item["referralId"] == referral {
			amounts[item["kind"].(string)] = item["rewardKobo"].(float64)
		}
		for _, key := range []string{"driverId", "driverPhone", "driverNameSource", "heroId", "approvedBy"} {
			if v := item[key]; v != nil && v != "" {
				t.Fatalf("split exposes %s: %s", key, body)
			}
		}
	}
	if amounts["activation"] != 200000 || amounts["trips"] != 500000 {
		t.Fatal(body)
	}
	code, body, data = get("/heroes/stages", token)
	if code != 200 {
		t.Fatal(code, body)
	}
	for _, raw := range data["items"].([]any) {
		item := raw.(map[string]any)
		if item["kind"] == "activation" {
			t.Fatal("combined response exposes activation", body)
		}
		if item["referralId"] == referral && item["rewardKobo"] != 700000.0 {
			t.Fatal(body)
		}
	}
	exec(`UPDATE hero_referral_stages SET qualified_at=now() WHERE referral_id=$1::uuid AND position=0`, referral)
	if _, body, data = get("/heroes/drivers/"+referral, token); data["activation"].(map[string]any)["status"] != "qualified" {
		t.Fatal(body)
	}

	exec(`UPDATE driver_requirement_config SET mode='off' WHERE type='vehicle_inspection' AND vehicle_type='car'`)
	if _, body, data = get("/heroes/drivers/"+referral, token); requirement(data, "vehicle_inspection") != nil {
		t.Fatal("off requirement listed: " + body)
	}
	if code, body, _ = get("/heroes/drivers/"+referral, otherToken); code != 404 {
		t.Fatal("another Hero's driver", code, body)
	}
	if code, body, data = get("/heroes/drivers/"+freshReferral, token); code != 200 || data["requirements"] != nil {
		t.Fatal("driver without role", code, body)
	}
	if code, body, _ = get("/heroes/drivers", token); code != 200 || !strings.Contains(body, `"requirements"`) || strings.Contains(body, phone) {
		t.Fatal(code, body)
	}
}
