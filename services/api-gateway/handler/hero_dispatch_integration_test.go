package handler

import (
	"context"
	"encoding/json"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	driverrepo "github.com/luxipha/heyGo_backend/services/driver-service/repo"
	shareddb "github.com/luxipha/heyGo_backend/shared/db"
	driverpb "github.com/luxipha/heyGo_backend/shared/proto/driver"
	"github.com/luxipha/heyGo_backend/shared/referrals"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestHeroesDispatchPartnerReferralAndRequirements(t *testing.T) {
	dsn := os.Getenv("HEROES_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("Disposable database required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	pool, err := shareddb.NewPostgresPool(ctx, shareddb.Config{URL: dsn, MaxConns: 8})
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
	transaction := func(f func(pgx.Tx) error) {
		t.Helper()
		tx, e := pool.Begin(ctx)
		if e != nil {
			t.Fatal(e)
		}
		defer tx.Rollback(ctx)
		if e = f(tx); e != nil {
			t.Fatal(e)
		}
		if e = tx.Commit(ctx); e != nil {
			t.Fatal(e)
		}
	}
	hero, owner, rider, staff, approver := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	token, code, market := uuid.NewString(), "DISPATCH-"+strings.ToUpper(hero[:8]), "HERO_DISPATCH_"+uuid.NewString()
	for _, id := range []string{staff, approver} {
		exec(`INSERT INTO admin_users(id,username,password_hash)VALUES($1::uuid,$1,'test')`, id)
	}
	exec(`INSERT INTO heroes_accounts(id,email,name,referral_code)VALUES($1::uuid,$1||'@example.test','Dispatch Hero',$2)`, hero, code)
	exec(`INSERT INTO heroes_sessions(token_hash,hero_id,expires_at)VALUES($1,$2::uuid,now()+interval '1 day')`, heroesHash(token), hero)
	exec(`INSERT INTO users(id,roles,phone_e164,phone_verified_at)VALUES($1::uuid,'{}','+2348091234567',now()),($2::uuid,ARRAY['rider'],NULL,NULL)`, owner, rider)
	settings, err := referrals.Read(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	settings.Enabled = true
	settings.Rules["hero_driver"] = referrals.Rule{RewardKobo: 700000, TripTarget: 10, EarlyActivation: true, Stages: []referrals.Stage{{TripTarget: 10, RewardKobo: 700000, ApprovalMode: "manual", PayoutMode: "manual"}}}
	transaction(func(tx pgx.Tx) error { _, e := referrals.Save(ctx, tx, settings, staff); return e })
	transaction(func(tx pgx.Tx) error { return referrals.Claim(ctx, tx, owner, code, "driver") })
	exec(`UPDATE users SET roles=ARRAY['driver'] WHERE id=$1::uuid`, owner)
	exec(`INSERT INTO driver_profiles(driver_id,manual_verification_status)VALUES($1::uuid,'approved')`, owner)
	exec(`INSERT INTO logistics_partner_profiles(driver_id,wheel_type,purpose,carrier,max_weight_grams,package_slots,sizes)VALUES($1::uuid,'bicycle','packages','box',10000,1,ARRAY['small'])`, owner)
	// approve gives a partner the normal approval (migration 166): an approved,
	// inspected vehicle and an approved application.
	approve := func(id string) {
		t.Helper()
		exec(`WITH v AS (INSERT INTO driver_vehicle_records(id,driver_id,make,model,plate,is_active,review_status,approval_status,approved_at)VALUES(gen_random_uuid(),$1::uuid,'Test','Bicycle','',true,'approved','approved',now()+interval '1 hour') RETURNING id,inspection_revision)
 INSERT INTO driver_inspections_records(id,driver_id,vehicle_id,status,vehicle_revision) SELECT gen_random_uuid(),$1::uuid,id,'completed',inspection_revision FROM v`, id)
		exec(`UPDATE driver_profiles SET admin_status='approved',updated_at=now(),admin_reviewed_at=now() WHERE driver_id=$1::uuid`, id)
	}
	exec(`INSERT INTO trip_geofences(id,kind,code,name,version,boundary,status,effective_from,created_by,approved_by,approved_at)VALUES($1::uuid,'market',$2,$2,1,ST_GeomFromText('MULTIPOLYGON(((130 10,131 10,131 11,130 11,130 10)))',4326),'approved',now()-interval '1 day',$3::uuid,$4::uuid,now())`, uuid.NewString(), market, staff, approver)
	exec(`INSERT INTO operating_balance_policies(id,market_code,version,minimum_kobo,warning_kobo,allow_negative,maximum_negative_kobo,status,effective_from,created_by,approved_by,approved_at)VALUES($1::uuid,$2,1,0,0,false,0,'approved',now()-interval '1 day',$3::uuid,$4::uuid,now())`, uuid.NewString(), market, staff, approver)
	exec(`INSERT INTO driver_live_locations(driver_id,location)VALUES($1::uuid,ST_SetSRID(ST_MakePoint(130.5,10.5),4326)::geography)`, owner)
	exec(`INSERT INTO driver_socket_sessions(driver_id,session_id,expires_at)VALUES($1::uuid,$2::uuid,now()+interval '1 hour')`, owner, uuid.NewString())
	var referral string
	if err = pool.QueryRow(ctx, `SELECT id::text FROM referral_attributions WHERE invitee_id=$1::uuid`, owner).Scan(&referral); err != nil {
		t.Fatal(err)
	}
	router := gin.New()
	registerHeroesRoutes(router, pool)
	get := func(path string) map[string]any {
		t.Helper()
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != 200 {
			t.Fatal(w.Code, w.Body.String())
		}
		var out struct {
			Data map[string]any `json:"data"`
		}
		if e := json.Unmarshal(w.Body.Bytes(), &out); e != nil {
			t.Fatal(e)
		}
		for _, private := range []string{owner, "private-document-key", "+2348091234567"} {
			if strings.Contains(w.Body.String(), private) {
				t.Fatal("private metadata exposed")
			}
		}
		return out.Data
	}
	// A bicycle's checklist is identity and the inspection photos; the Hero sees
	// the same items as the partner and Admin, never the car's papers.
	assertChecklist := func(data map[string]any, want string) {
		t.Helper()
		if data["partnerType"] != "dispatch_rider" || data["wheelType"] != "bicycle" {
			t.Fatal(data)
		}
		items := data["requirements"].([]any)
		if len(items) != 2 || items[0].(map[string]any)["type"] != "identity" {
			t.Fatal("car requirements leaked", data)
		}
		if inspection := items[1].(map[string]any); inspection["type"] != "vehicle_inspection" || inspection["status"] != want {
			t.Fatal(data)
		}
	}
	assertChecklist(get("/heroes/drivers/"+referral), "missing")
	repo := driverrepo.NewPostgresDriverRepository(pool)
	if _, e := repo.UpsertOnline(ctx, &driverpb.Driver{Id: owner, PackageSlug: ""}); e == nil {
		t.Fatal("unreviewed delivery partner went online")
	}
	exec(`INSERT INTO driver_documents(id,driver_id,type,status,storage_key,expires_at)VALUES(gen_random_uuid(),$1::uuid,'lasrra_lag_id','approved','private-document-key',now()+interval '1 day')`, owner)
	approve(owner)
	assertChecklist(get("/heroes/drivers/"+referral), "approved")
	list := get("/heroes/drivers")
	found := false
	for _, raw := range list["items"].([]any) {
		d := raw.(map[string]any)
		if d["id"] == referral {
			assertChecklist(d, "approved")
			found = true
		}
	}
	if !found {
		t.Fatal("dispatch partner missing from Hero list")
	}
	var passengerEligible bool
	if err = pool.QueryRow(ctx, `SELECT driver_passenger_eligible($1::uuid)`, owner).Scan(&passengerEligible); err != nil || passengerEligible {
		t.Fatal("fixture must be delivery-only", err)
	}
	if _, err = repo.UpsertOnline(ctx, &driverpb.Driver{Id: owner, PackageSlug: ""}); err != nil {
		t.Fatal(err)
	}
	if err = referrals.ProcessRewards(ctx, pool); err != nil {
		t.Fatal(err)
	}
	detail := get("/heroes/drivers/" + referral)
	if detail["drivingSince"] == nil || detail["activation"].(map[string]any)["status"] != "qualified" {
		t.Fatal(detail)
	}
	// Completed delivery trips use the shared trip ledger and the snapshotted rule.
	for i := 0; i < 10; i++ {
		fare, trip := uuid.NewString(), uuid.NewString()
		exec(`INSERT INTO ride_fares(id,rider_id,package_slug,total_fare_minor,route)VALUES($1::uuid,$2::uuid,'sedan',100000,'{}')`, fare, rider)
		exec(`INSERT INTO trips(id,rider_id,assigned_driver_id,ride_fare_id,status,completed_at,market_code)VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,'completed',now(),$5)`, trip, rider, owner, fare, market)
		exec(`INSERT INTO logistics_trip_requirements(trip_id,size,weight_grams)VALUES($1::uuid,'small',1000)`, trip)
	}
	if err = referrals.ProcessRewards(ctx, pool); err != nil {
		t.Fatal(err)
	}
	detail = get("/heroes/drivers/" + referral)
	stage := detail["stages"].([]any)[0].(map[string]any)
	if stage["rewardKobo"] != 500000.0 || stage["completedTrips"] != 10.0 || stage["qualifiedAt"] == nil || stage["creditedAt"] != nil || stage["paidAt"] != nil {
		t.Fatal("manual split qualification", stage)
	}
	var onboarded bool
	if err = pool.QueryRow(ctx, `SELECT onboarded_at IS NOT NULL FROM referral_attributions WHERE id=$1::uuid`, referral).Scan(&onboarded); err != nil || !onboarded {
		t.Fatal("delivery onboarding not recorded", err)
	}
	// A changed bicycle needs a new inspection; the Hero sees it as missing.
	exec(`UPDATE driver_vehicle_records SET inspection_revision=inspection_revision+1 WHERE driver_id=$1::uuid AND is_active`, owner)
	assertChecklist(get("/heroes/drivers/"+referral), "missing")

	// A motorbike follows the motorbike checklist: the rider's card and papers.
	exec(`UPDATE logistics_partner_profiles SET wheel_type='motorcycle',version=version+1 WHERE driver_id=$1::uuid`, owner)
	motorbike := get("/heroes/drivers/" + referral)
	kinds := func(data map[string]any) []string {
		out := []string{}
		for _, raw := range data["requirements"].([]any) {
			out = append(out, raw.(map[string]any)["type"].(string))
		}
		return out
	}
	if motorbike["partnerType"] != "dispatch_rider" || motorbike["verificationNotice"] != "" || strings.Join(kinds(motorbike), ",") != "identity,driver_license,vehicle_license,roadworthiness,auto_insurance,vehicle_inspection" {
		t.Fatal(motorbike)
	}
	// A car doing both services has the one car checklist, without duplicates.
	exec(`UPDATE logistics_partner_profiles SET wheel_type='car',purpose='rides_and_packages',carrier='boot',version=version+1 WHERE driver_id=$1::uuid`, owner)
	combined := get("/heroes/drivers/" + referral)
	if combined["partnerType"] != "driver_and_dispatch" {
		t.Fatal(combined)
	}
	seen := map[string]bool{}
	for _, kind := range kinds(combined) {
		if seen[kind] {
			t.Fatal("duplicate requirement", kind)
		}
		seen[kind] = true
	}
	if !seen["identity"] || !seen["driver_license"] || !seen["vehicle_license"] {
		t.Fatal(combined)
	}

	// Delivery support is limited to Hero referrals, not driver-to-driver rewards.
	settings, err = referrals.Read(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	settings.Rules["driver_driver"] = referrals.Rule{RewardKobo: 100000, TripTarget: 1}
	transaction(func(tx pgx.Tx) error { _, e := referrals.Save(ctx, tx, settings, staff); return e })
	driverCode, err := referrals.OwnCode(ctx, pool, owner, "driver")
	if err != nil {
		t.Fatal(err)
	}
	other := uuid.NewString()
	exec(`INSERT INTO users(id,roles,phone_e164,phone_verified_at)VALUES($1::uuid,'{}','+2348091234568',now())`, other)
	transaction(func(tx pgx.Tx) error { return referrals.Claim(ctx, tx, other, driverCode, "driver") })
	exec(`UPDATE users SET roles=ARRAY['driver'] WHERE id=$1::uuid`, other)
	exec(`INSERT INTO driver_profiles(driver_id,manual_verification_status)VALUES($1::uuid,'approved')`, other)
	exec(`INSERT INTO logistics_partner_profiles(driver_id,wheel_type,purpose,carrier,max_weight_grams,package_slots,sizes)VALUES($1::uuid,'bicycle','packages','box',10000,1,ARRAY['small'])`, other)
	exec(`INSERT INTO driver_documents(id,driver_id,type,status,storage_key,expires_at)VALUES(gen_random_uuid(),$1::uuid,'lasrra_lag_id','approved','private-document-key',now()+interval '1 day')`, other)
	approve(other)
	fare, trip := uuid.NewString(), uuid.NewString()
	exec(`INSERT INTO ride_fares(id,rider_id,package_slug,total_fare_minor,route)VALUES($1::uuid,$2::uuid,'sedan',100000,'{}')`, fare, rider)
	exec(`INSERT INTO trips(id,rider_id,assigned_driver_id,ride_fare_id,status,completed_at,market_code)VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,'completed',now(),$5)`, trip, rider, other, fare, market)
	exec(`INSERT INTO logistics_trip_requirements(trip_id,size,weight_grams)VALUES($1::uuid,'small',1000)`, trip)
	var deliveryEligible bool
	if err = pool.QueryRow(ctx, `SELECT driver_delivery_approved($1::uuid)`, other).Scan(&deliveryEligible); err != nil || !deliveryEligible {
		t.Fatal("control must be delivery approved", err)
	}
	if err = referrals.ProcessRewards(ctx, pool); err != nil {
		t.Fatal(err)
	}
	var qualified bool
	if err = pool.QueryRow(ctx, `SELECT qualified_at IS NOT NULL FROM referral_attributions WHERE invitee_id=$1::uuid`, other).Scan(&qualified); err != nil || qualified {
		t.Fatal("non-Hero referral rule expanded", err)
	}
}
