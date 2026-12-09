package referrals

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	shareddb "github.com/luxipha/heyGo_backend/shared/db"
)

// A driver who invites another driver earns the driver_driver reward only
// after the invitee completes the trip target (30) as an approved driver. The
// reward repays the inviter's negative operating balance first.
func TestDriverDriverRewardAfterThirtyTrips(t *testing.T) {
	url := os.Getenv("REFERRAL_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("Disposable referral database required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, e := pgxpool.New(ctx, url)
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
	const reward, target = 2000000, 30
	staff, inviter, invitee := uuid.NewString(), uuid.NewString(), uuid.NewString()
	exec(`INSERT INTO admin_users(id,username,password_hash)VALUES($1::uuid,$1,'test')`, staff)
	exec(`INSERT INTO users(id,roles)VALUES($1::uuid,ARRAY['driver']),($2::uuid,'{}')`, inviter, invitee)

	s, e := Read(ctx, pool)
	if e != nil {
		t.Fatal(e)
	}
	s.Enabled = true
	rule := s.Rules["driver_driver"]
	rule.RewardKobo, rule.TripTarget, rule.DeadlineDays, rule.Stages = reward, target, nil, nil
	s.Rules["driver_driver"] = rule
	tx, e := pool.Begin(ctx)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = Save(ctx, tx, s, staff); e != nil {
		tx.Rollback(ctx)
		t.Fatal(e)
	}
	if e = tx.Commit(ctx); e != nil {
		t.Fatal(e)
	}

	code, e := OwnCode(ctx, pool, inviter, "driver")
	if e != nil {
		t.Fatal(e)
	}
	tx, e = pool.Begin(ctx)
	if e != nil {
		t.Fatal(e)
	}
	if e = Claim(ctx, tx, invitee, code, "driver"); e != nil {
		tx.Rollback(ctx)
		t.Fatal(e)
	}
	if e = tx.Commit(ctx); e != nil {
		t.Fatal(e)
	}
	var id string
	var captured int64
	var trips int
	if e = pool.QueryRow(ctx, `SELECT id::text,reward_kobo,trip_target FROM referral_attributions WHERE invitee_id=$1::uuid`, invitee).Scan(&id, &captured, &trips); e != nil {
		t.Fatal(e)
	}
	if captured != reward || trips != target {
		t.Fatalf("captured rule: reward=%d target=%d", captured, trips)
	}

	// The invitee becomes an approved car driver (fixture as in the fleet test).
	exec(`UPDATE users SET roles=ARRAY['driver'],referral_signup_open=FALSE,phone_e164='+999'||lpad((floor(random()*999999999999)::bigint)::text,12,'0'),phone_verified_at=NOW() WHERE id=$1::uuid`, invitee)
	exec(`INSERT INTO driver_profiles(driver_id,admin_status,manual_verification_status,admin_reviewed_at)VALUES($1::uuid,'approved','approved',NOW()+INTERVAL '1 minute')`, invitee)
	exec(`INSERT INTO drivers(id,name,car_plate,package_slug,status,online_requested)VALUES($1::uuid,'Referral QA','REF-1','sedan','offline',FALSE)`, invitee)
	car := uuid.NewString()
	exec(`INSERT INTO driver_vehicle_records(id,driver_id,make,model,plate,package_slug,review_status,approval_status,approved_at)VALUES($1::uuid,$2::uuid,'Toyota','Corolla','REF-1','sedan','approved','approved',NOW()+INTERVAL '1 minute')`, car, invitee)
	tx, e = pool.Begin(ctx)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = tx.Exec(ctx, `SELECT set_config('heygo.vehicle_id',$1,TRUE)`, car); e != nil {
		tx.Rollback(ctx)
		t.Fatal(e)
	}
	for _, kind := range []string{"vehicle_license", "roadworthiness", "auto_insurance", "hackney_permit"} {
		if _, e = tx.Exec(ctx, `INSERT INTO driver_documents(id,driver_id,type,status,storage_key)VALUES(gen_random_uuid(),$1::uuid,$2,'approved','synthetic')`, invitee, kind); e != nil {
			tx.Rollback(ctx)
			t.Fatal(e)
		}
	}
	if _, e = tx.Exec(ctx, `INSERT INTO driver_inspections(id,driver_id,status,report_storage_key,vehicle_revision)VALUES(gen_random_uuid(),$1::uuid,'completed','synthetic',0)`, invitee); e != nil {
		tx.Rollback(ctx)
		t.Fatal(e)
	}
	if e = tx.Commit(ctx); e != nil {
		t.Fatal(e)
	}
	exec(`INSERT INTO driver_documents(id,driver_id,type,status,storage_key)VALUES(gen_random_uuid(),$1::uuid,'driver_license','approved','synthetic')`, invitee)
	var eligible bool
	if e = pool.QueryRow(ctx, `SELECT eligible_to_drive FROM driver_eligibility WHERE driver_id=$1::uuid`, invitee).Scan(&eligible); e != nil || !eligible {
		t.Fatalf("invitee not an approved driver: %v %v", eligible, e)
	}

	trip := func(rider string) {
		t.Helper()
		fare, trip := uuid.NewString(), uuid.NewString()
		exec(`INSERT INTO ride_fares(id,rider_id,package_slug,total_fare_minor,route)VALUES($1::uuid,$2::uuid,'sedan',1000,'{}')`, fare, rider)
		exec(`INSERT INTO trips(id,rider_id,assigned_driver_id,ride_fare_id,status,completed_at)VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,'completed',now())`, trip, rider, invitee, fare)
	}
	rider := func() string {
		t.Helper()
		r := uuid.NewString()
		exec(`INSERT INTO users(id,roles)VALUES($1::uuid,ARRAY['rider'])`, r)
		return r
	}
	qualified := func() bool {
		t.Helper()
		if e := ProcessRewards(ctx, pool); e != nil {
			t.Fatal(e)
		}
		var q bool
		if e := pool.QueryRow(ctx, `SELECT qualified_at IS NOT NULL FROM referral_attributions WHERE id=$1::uuid`, id).Scan(&q); e != nil {
			t.Fatal(e)
		}
		return q
	}

	// 29 real trips plus one where the invitee is their own rider: not enough.
	for i := 0; i < target-1; i++ {
		trip(rider())
	}
	trip(invitee)
	if qualified() {
		t.Fatal("qualified before the 30th counted trip")
	}
	tx, _ = pool.Begin(ctx)
	if e = Approve(ctx, tx, []string{id}, staff); e == nil {
		tx.Rollback(ctx)
		t.Fatal("unqualified driver reward approved")
	}
	tx.Rollback(ctx)

	// The 30th trip qualifies the reward.
	trip(rider())
	if !qualified() {
		t.Fatal("not qualified after 30 trips")
	}

	// The inviter is at -₦1,500 (within the -₦2,000 allowance); the approved
	// reward repays that first, then funds their work.
	exec(`INSERT INTO driver_operating_accounts(driver_id,balance_kobo)VALUES($1::uuid,-150000) ON CONFLICT(driver_id) DO UPDATE SET balance_kobo=-150000`, inviter)
	for i := 0; i < 2; i++ { // approving twice credits once
		tx, e = pool.Begin(ctx)
		if e != nil {
			t.Fatal(e)
		}
		if e = Approve(ctx, tx, []string{id}, staff); e != nil {
			tx.Rollback(ctx)
			t.Fatal(e)
		}
		if e = tx.Commit(ctx); e != nil {
			t.Fatal(e)
		}
	}
	var balance int64
	var entries int
	if e = pool.QueryRow(ctx, `SELECT balance_kobo FROM driver_operating_accounts WHERE driver_id=$1::uuid`, inviter).Scan(&balance); e != nil {
		t.Fatal(e)
	}
	if e = pool.QueryRow(ctx, `SELECT count(*) FROM driver_operating_entries WHERE source_key=$1`, "referral:"+id).Scan(&entries); e != nil {
		t.Fatal(e)
	}
	if balance != reward-150000 || entries != 1 {
		t.Fatalf("inviter balance=%d entries=%d, want %d and 1", balance, entries, reward-150000)
	}
}
