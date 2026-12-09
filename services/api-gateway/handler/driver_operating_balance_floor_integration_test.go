package handler

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	shareddb "github.com/luxipha/heyGo_backend/shared/db"
)

// The balance API the Driver app reads near the -₦2,000 allowance: partners
// keep working (lowBalance warns) until the floor, where jobs pause. It must
// agree with the offer rule (driver_balance_eligible) at every balance.
func TestOperatingBalanceNegativeFloorAPI(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL is not configured")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool, e := shareddb.NewPostgresPool(ctx, shareddb.Config{URL: url, MaxConns: 4})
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
	admin, approver, driver := uuid.NewString(), uuid.NewString(), uuid.NewString()
	market := "FLOOR_" + uuid.NewString()[:8]
	exec(`INSERT INTO admin_users(id,username,password_hash)VALUES($1::uuid,$1,'test'),($2::uuid,$2,'test')`, admin, approver)
	// A synthetic market far from every other fixture.
	exec(`INSERT INTO trip_geofences(id,kind,code,name,version,boundary,status,effective_from,created_by,approved_by,approved_at)VALUES($1::uuid,'market',$2,$2,1,ST_GeomFromText('MULTIPOLYGON(((-150 -60,-149 -60,-149 -59,-150 -59,-150 -60)))',4326),'approved',now()-INTERVAL '1 day',$3::uuid,$4::uuid,now())`, uuid.NewString(), market, admin, approver)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `UPDATE trip_geofences SET effective_until=now() WHERE code=$1 AND effective_until IS NULL`, market)
	})
	exec(`INSERT INTO operating_balance_policies(id,market_code,version,minimum_kobo,warning_kobo,allow_negative,maximum_negative_kobo,status,effective_from,created_by,approved_by,approved_at)VALUES($1::uuid,$2,1,0,0,true,200000,'approved',now()-INTERVAL '1 hour',$3::uuid,$4::uuid,now())`, uuid.NewString(), market, admin, approver)
	exec(`INSERT INTO users(id,roles)VALUES($1::uuid,ARRAY['driver'])`, driver)
	exec(`INSERT INTO driver_live_locations(driver_id,location)VALUES($1::uuid,ST_SetSRID(ST_MakePoint(-149.5,-59.5),4326)::geography)`, driver)
	exec(`INSERT INTO driver_operating_accounts(driver_id,balance_kobo)VALUES($1::uuid,0)`, driver)

	for _, c := range []struct {
		name                          string
		balance                       int64
		low, paused, online, eligible bool
	}{
		{"at zero", 0, false, false, true, true},
		{"near the floor", -190000, true, false, true, true},
		{"one kobo above the floor", -199999, true, false, true, true},
		{"at the floor", -200000, true, true, false, false},
	} {
		exec(`UPDATE driver_operating_accounts SET balance_kobo=$2 WHERE driver_id=$1::uuid`, driver, c.balance)
		got, e := readDriverOperatingBalance(ctx, pool, driver)
		if e != nil {
			t.Fatal(c.name, e)
		}
		if got["marketCode"] == nil || *(got["marketCode"].(*string)) != market {
			t.Fatalf("%s: market %v", c.name, got["marketCode"])
		}
		if got["negativeFloorKobo"] != int64(200000) || got["lowBalance"] != c.low || got["jobsPaused"] != c.paused || got["canGoOnline"] != c.online {
			t.Fatalf("%s: floor=%v low=%v paused=%v online=%v", c.name, got["negativeFloorKobo"], got["lowBalance"], got["jobsPaused"], got["canGoOnline"])
		}
		var eligible bool
		if e = pool.QueryRow(ctx, `SELECT driver_balance_eligible($1::uuid,$2)`, driver, market).Scan(&eligible); e != nil {
			t.Fatal(e)
		}
		if eligible != c.eligible {
			t.Fatalf("%s: offer eligibility %v disagrees with the API", c.name, eligible)
		}
	}
}
