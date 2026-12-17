package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestTripWorkspaceUnionFiltersNotesAndPermissions(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not configured")
	}
	ctx := context.Background()
	pool, e := pgxpool.New(ctx, url)
	if e != nil {
		t.Fatal(e)
	}
	defer pool.Close()
	schema := "trip_workspace_" + uuid.NewString()[:8]
	if _, e = pool.Exec(ctx, "CREATE SCHEMA "+schema); e != nil {
		t.Fatal(e)
	}
	defer pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
	cfg, _ := pgxpool.ParseConfig(url)
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	p, e := pgxpool.NewWithConfig(ctx, cfg)
	if e != nil {
		t.Fatal(e)
	}
	defer p.Close()
	_, e = p.Exec(ctx, `CREATE TABLE drivers(id UUID,name TEXT);CREATE TABLE rider_profiles(rider_id UUID,display_name TEXT);
 CREATE TABLE ride_fares(id UUID,total_fare_minor NUMERIC,pickup_metadata JSONB,destination_metadata JSONB,package_slug TEXT);
 CREATE TABLE trips(id UUID,rider_id UUID,assigned_driver_id UUID,ride_fare_id UUID,status TEXT,market_code TEXT,created_at TIMESTAMPTZ);
 CREATE TABLE trip_settlements(trip_id UUID,status TEXT);
 CREATE TABLE delivery_jobs(trip_id UUID,quote_id UUID,stage TEXT,created_at TIMESTAMPTZ,payment_method TEXT,version BIGINT,claimed_driver_id UUID);
 ALTER TABLE trips ADD COLUMN version BIGINT DEFAULT 1;
 CREATE TABLE delivery_quotes(id UUID,draft JSONB,fare_kobo BIGINT);
 CREATE TABLE delivery_payments(trip_id UUID,verified_at TIMESTAMPTZ,status TEXT);
 CREATE TABLE delivery_issues(trip_id UUID,status TEXT);
 CREATE TABLE interstate_trips(id UUID,driver_id UUID,created_at TIMESTAMPTZ,depart_at TIMESTAMPTZ,status TEXT,from_city TEXT,from_point TEXT,to_city TEXT,to_point TEXT,price_naira INT,seats INT,requests_open BOOLEAN);
 CREATE TABLE interstate_bookings(trip_id UUID,seats INT,status TEXT);
 CREATE TABLE admin_users(id UUID,username TEXT);
 CREATE TABLE admin_audit(id UUID,admin_id UUID,action TEXT,target_type TEXT,target_id TEXT,details JSONB,before_state JSONB,after_state JSONB,created_at TIMESTAMPTZ DEFAULT NOW());`)
	if e != nil {
		t.Fatal(e)
	}
	ride, pack, inter, rider, driver, fare, quote, actor := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO drivers VALUES($1,'Emeka Okafor');`, []any{driver}},
		{`INSERT INTO rider_profiles VALUES($1,'Tolu Bankole')`, []any{rider}},
		{`INSERT INTO ride_fares VALUES($1,480000,'{"address":"Lekki"}','{"address":"Yaba"}','standard')`, []any{fare}},
		{`INSERT INTO trips(id,rider_id,assigned_driver_id,ride_fare_id,status,market_code,created_at) VALUES($1,$2,$3,$4,'completed','LAGOS',now()-interval '2 hours'),($5,$2,NULL,$4,'pending','LAGOS',now()-interval '1 hour')`, []any{ride, rider, driver, fare, pack}},
		{`INSERT INTO trip_settlements VALUES($1,'disputed')`, []any{ride}},
		{`INSERT INTO delivery_quotes VALUES($1,'{"senderName":"Ada","pickup":{"address":"Surulere"},"dropoff":{"address":"Ikeja"},"size":"small"}',390000)`, []any{quote}},
		{`INSERT INTO delivery_jobs VALUES($1,$2,'searching',now()-interval '1 hour','prepaid',1,NULL)`, []any{pack, quote}},
		{`INSERT INTO interstate_trips VALUES($1,$2,now(),now()+interval '1 day','open','Lagos','Ojota','Ibadan','Challenge',25000,6,TRUE)`, []any{inter, driver}},
		{`INSERT INTO interstate_bookings VALUES($1,3,'confirmed'),($1,2,'requested')`, []any{inter}},
		{`INSERT INTO admin_users VALUES($1,'QA staff')`, []any{actor}},
	} {
		if _, e = p.Exec(ctx, q.sql, q.args...); e != nil {
			t.Fatal(e)
		}
	}
	api := &adminAPI{pool: p}
	gin.SetMode(gin.TestMode)
	call := func(path, role, method, body, id string, h gin.HandlerFunc) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(method, path, bytes.NewBufferString(body))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Set("admin", adminIdentity{ID: actor, Role: role})
		c.Params = gin.Params{{Key: "tripID", Value: id}}
		h(c)
		return w
	}
	get := func(path, role string) map[string]any {
		w := call(path, role, "GET", "", "", api.tripWorkspace)
		if w.Code != 200 {
			t.Fatalf("workspace %d %s", w.Code, w.Body)
		}
		var r map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &r)
		return r
	}
	r := get("/?limit=1", "super_admin")
	d := r["data"].(map[string]any)
	if d["summary"].(map[string]any)["total"] != float64(3) || d["summary"].(map[string]any)["fareKobo"] != float64(8370000) {
		t.Fatalf("summary %+v", d)
	}
	if len(d["items"].([]any)) != 1 {
		t.Fatal("page limit")
	}
	cursor := r["meta"].(map[string]any)["nextCursor"].(string)
	next := get("/?limit=1&cursor="+cursor, "super_admin")
	if next["data"].(map[string]any)["items"].([]any)[0].(map[string]any)["id"] == d["items"].([]any)[0].(map[string]any)["id"] {
		t.Fatal("cursor repeated")
	}
	if got := get("/?kind=package", "super_admin")["data"].(map[string]any)["summary"].(map[string]any)["total"]; got != float64(1) {
		t.Fatalf("package duplicate %v", got)
	}
	if got := get("/?view=attention", "super_admin")["data"].(map[string]any)["matched"]; got != float64(2) {
		t.Fatalf("attention %v", got)
	}
	if got := get("/?q=Yaba", "super_admin")["data"].(map[string]any)["matched"]; got != float64(1) {
		t.Fatalf("search %v", got)
	}

	for _, filter := range []string{"kind=interstate&period=week", "kind=interstate&period=today"} {
		if get("/?"+filter, "super_admin")["data"].(map[string]any)["matched"] != float64(0) {
			t.Fatal("future interstate included in current period")
		}
	}
	if get("/?market=LAGOS", "super_admin")["data"].(map[string]any)["matched"] != float64(2) {
		t.Fatal("market filter")
	}
	if get("/?payment=prepaid", "super_admin")["data"].(map[string]any)["matched"] != float64(1) {
		t.Fatal("payment filter")
	}
	restricted := get("/", "operations")
	raw, _ := json.Marshal(restricted)
	if strings.Contains(string(raw), "Emeka Okafor") {
		t.Fatal("identity permission leak")
	}
	if w := call("/?kind=bogus", "super_admin", "GET", "", "", api.tripWorkspace); w.Code != 400 {
		t.Fatal("invalid kind")
	}
	if w := call("/", "onboarding", "GET", "", "", api.tripWorkspace); w.Code != 403 {
		t.Fatal("read permission")
	}
	if w := call("/?kind=ride", "operations", "POST", `{"body":"note"}`, ride, api.addTripStaffNote); w.Code != 403 {
		t.Fatal("write permission")
	}
	w := call("/?kind=ride", "super_admin", "POST", `{"body":"Reviewed synthetic trip."}`, ride, api.addTripStaffNote)
	if w.Code != 201 {
		t.Fatalf("save note %d %s", w.Code, w.Body)
	}
	w = call("/?kind=ride", "super_admin", "GET", "", ride, api.tripStaffNotes)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Reviewed synthetic trip.") || !strings.Contains(w.Body.String(), "QA staff") {
		t.Fatalf("notes %d %s", w.Code, w.Body)
	}
	if w = call("/?kind=package", "super_admin", "POST", `{"body":"Wrong product"}`, ride, api.addTripStaffNote); w.Code != 404 {
		t.Fatal("product ownership")
	}

	_, e = p.Exec(ctx, `ALTER TABLE interstate_trips ADD COLUMN vehicle_id UUID,ADD COLUMN from_area TEXT DEFAULT '',ADD COLUMN to_area TEXT DEFAULT '',ADD COLUMN share_code TEXT DEFAULT 'ABC123',ADD COLUMN return_of_trip_id UUID,ADD COLUMN revision BIGINT DEFAULT 1,ADD COLUMN started_at TIMESTAMPTZ,ADD COLUMN completed_at TIMESTAMPTZ,ADD COLUMN cancelled_at TIMESTAMPTZ;
 CREATE TABLE driver_vehicle_records(id UUID,passenger_seats INT);CREATE TABLE interstate_trip_feedback(trip_id UUID,rating INT);
 ALTER TABLE interstate_bookings ADD COLUMN id UUID DEFAULT gen_random_uuid(),ADD COLUMN name TEXT DEFAULT 'Ifeoma',ADD COLUMN phone_e164 TEXT DEFAULT '+2348030001120',ADD COLUMN note TEXT DEFAULT '',ADD COLUMN source TEXT DEFAULT 'driver',ADD COLUMN boarded_at TIMESTAMPTZ,ADD COLUMN created_at TIMESTAMPTZ DEFAULT NOW();`)
	if e != nil {
		t.Fatal(e)
	}
	w = call("/", "super_admin", "GET", "", inter, api.staffInterstateTrip)
	if w.Code != 200 || strings.Contains(w.Body.String(), "+2348030001120") || !strings.Contains(w.Body.String(), "Ifeoma") {
		t.Fatalf("interstate read %d %s", w.Code, w.Body)
	}
	var interstateResponse map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &interstateResponse)
	tripData := interstateResponse["data"].(map[string]any)["trip"].(map[string]any)
	if tripData["seatsBooked"] != float64(3) || tripData["seatsLeft"] != float64(3) {
		t.Fatalf("seat inventory %+v", tripData)
	}
	if _, e = p.Exec(ctx, `DROP TABLE interstate_trips`); e != nil {
		t.Fatal(e)
	}
	d = get("/", "super_admin")["data"].(map[string]any)
	if d["summary"].(map[string]any)["total"] != float64(2) || len(d["unavailableProducts"].([]any)) != 1 {
		t.Fatal("missing interstate availability")
	}
}

func TestTripWorkspaceRoutePermissions(t *testing.T) {
	for _, path := range []string{"/admin/trip-workspace", "/admin/trip-workspace/:tripID/interstate", "/admin/trip-workspace/:tripID/notes"} {
		if got := adminRoutePermission("GET", path); got != permissionTripRead {
			t.Fatalf("read %s: %s", path, got)
		}
	}
	if got := adminRoutePermission("POST", "/admin/trip-workspace/:tripID/notes"); got != permissionSupportWrite {
		t.Fatalf("note permission: %s", got)
	}
}
