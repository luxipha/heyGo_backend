package handler

import (
	"context"
	"encoding/json"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// Uses a dedicated schema: no production fixtures, migrations or existing rows.
func TestRiderListAndSummaryUseSameFilters(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not configured")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	schema := "rider_audit_" + uuid.NewString()[:8]
	if _, err = pool.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	defer pool.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	testPool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer testPool.Close()
	_, err = testPool.Exec(ctx, `CREATE TABLE users(id UUID PRIMARY KEY,roles TEXT[],active BOOLEAN,rider_trip_restricted BOOLEAN,created_at TIMESTAMPTZ,updated_at TIMESTAMPTZ);
 CREATE TABLE rider_profiles(rider_id UUID PRIMARY KEY,display_name TEXT);
 CREATE TABLE ride_fares(id UUID PRIMARY KEY,total_fare_minor NUMERIC);
 CREATE TABLE trips(id UUID PRIMARY KEY,rider_id UUID,status TEXT,market_code TEXT,created_at TIMESTAMPTZ DEFAULT NOW(),ride_fare_id UUID);
 CREATE TABLE support_cases(id UUID PRIMARY KEY,opened_by UUID,audience TEXT,status TEXT);`)
	if err != nil {
		t.Fatal(err)
	}
	rider, other, trip, caseID := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	_, err = testPool.Exec(ctx, `INSERT INTO users VALUES($1,ARRAY['rider'],TRUE,FALSE,NOW(),NOW()),($2,ARRAY['rider'],FALSE,TRUE,NOW()-INTERVAL '20 days',NOW())`, rider, other)
	if err != nil {
		t.Fatal(err)
	}
	_, err = testPool.Exec(ctx, `INSERT INTO trips(id,rider_id,status,market_code) VALUES($1,$2,'completed','LAGOS')`, trip, rider)
	if err != nil {
		t.Fatal(err)
	}
	_, err = testPool.Exec(ctx, `INSERT INTO support_cases VALUES($1,$2,'rider','open')`, caseID, rider)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = testPool.Exec(ctx, `INSERT INTO rider_profiles VALUES($1,'Ada Okafor')`, rider); err != nil {
		t.Fatal(err)
	}
	fare := uuid.NewString()
	if _, err = testPool.Exec(ctx, `INSERT INTO ride_fares VALUES($1,480000)`, fare); err != nil {
		t.Fatal(err)
	}
	if _, err = testPool.Exec(ctx, `UPDATE trips SET ride_fare_id=$1 WHERE id=$2`, fare, trip); err != nil {
		t.Fatal(err)
	}
	api := &adminAPI{pool: testPool}
	gin.SetMode(gin.TestMode)
	call := func(path, role string, summary bool) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest("GET", path, nil)
		c.Set("admin", adminIdentity{Role: role})
		if summary {
			api.staffRiderSummary(c)
		} else {
			api.listStaffRiders(c)
		}
		return w
	}
	for _, q := range []string{"status=active", "marketCode=LAGOS&minTrips=1&maxTrips=2", "openSupport=true", "createdSince=" + time.Now().Add(-24*time.Hour).UTC().Format(time.RFC3339), "q=" + trip, "q=" + caseID} {
		list := call("/admin/riders?"+q, "super_admin", false)
		summary := call("/admin/riders/summary?"+q, "super_admin", true)
		if list.Code != 200 || summary.Code != 200 {
			t.Fatalf("%s list=%d %s summary=%d %s", q, list.Code, list.Body, summary.Code, summary.Body)
		}
		var l struct{ Data []staffRider }
		var s struct {
			Data struct {
				Total          int
				CompletedTrips int
			}
		}
		if json.Unmarshal(list.Body.Bytes(), &l) != nil || json.Unmarshal(summary.Body.Bytes(), &s) != nil {
			t.Fatal("decode")
		}
		if len(l.Data) != 1 || l.Data[0].ID != rider || l.Data[0].DisplayName == nil || *l.Data[0].DisplayName != "Ada Okafor" || s.Data.Total != 1 || s.Data.CompletedTrips != 1 {
			t.Fatalf("filter %s mismatch list=%s summary=%s", q, list.Body, summary.Body)
		}
	}
	missing := call("/admin/riders?q="+other, "super_admin", false)
	var unnamed struct{ Data []staffRider }
	if json.Unmarshal(missing.Body.Bytes(), &unnamed) != nil || len(unnamed.Data) != 1 || unnamed.Data[0].DisplayName != nil {
		t.Fatalf("missing name must stay null: %s", missing.Body)
	}

	for _, role := range []string{"super_admin", "onboarding"} {
		response := call("/admin/riders?status=unnamed", role, false)
		var result struct{ Data []staffRider }
		if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &result) != nil || len(result.Data) != 1 || result.Data[0].ID != other {
			t.Fatalf("unnamed filter: %d %s", response.Code, response.Body)
		}
		if role == "onboarding" && (result.Data[0].TripCount != nil || result.Data[0].CancelledTrips != nil || result.Data[0].LastTripAt != nil || result.Data[0].CompletedFareKobo != nil) {
			t.Fatal("trip metrics exposed without permission")
		}
	}
	response := call("/admin/riders?q="+rider, "super_admin", false)
	var metrics struct{ Data []staffRider }
	if json.Unmarshal(response.Body.Bytes(), &metrics) != nil || len(metrics.Data) != 1 || metrics.Data[0].TripCount == nil || *metrics.Data[0].TripCount != 1 || metrics.Data[0].LastTripAt == nil || metrics.Data[0].CompletedFareKobo == nil || *metrics.Data[0].CompletedFareKobo != 480000 {
		t.Fatalf("trip metrics: %s", response.Body)
	}

	// Ratings received from the assigned Partner, excluding Rider-to-Partner and unrelated actors.
	driver, second := uuid.NewString(), uuid.NewString()
	_, err = testPool.Exec(ctx, `ALTER TABLE trips ADD COLUMN assigned_driver_id UUID;
 CREATE TABLE trip_ratings(trip_id UUID,actor_id UUID,subject_id UUID,rating SMALLINT);`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = testPool.Exec(ctx, `WITH updated AS (UPDATE trips SET assigned_driver_id=$1), added AS (INSERT INTO trips(id,rider_id,status,assigned_driver_id) VALUES($2,$3,'completed',$1)) INSERT INTO trip_ratings VALUES($4,$1,$3,5),($2,$1,$3,4),($4,$3,$1,1),($2,$5,$3,1)`, driver, second, rider, trip, other)
	if err != nil {
		t.Fatal(err)
	}
	average, count, err := api.staffRiderRating(ctx, uuid.MustParse(rider))
	if err != nil || average == nil || *average != 4.5 || count != 2 {
		t.Fatalf("rating average=%v count=%d err=%v", average, count, err)
	}
	average, count, err = api.staffRiderRating(ctx, uuid.MustParse(other))
	if err != nil || average != nil || count != 0 {
		t.Fatalf("unrated average=%v count=%d err=%v", average, count, err)
	}
	// Provider collections must be scoped before pagination, never filtered in the browser.
	_, err = testPool.Exec(ctx, `CREATE TABLE admin_monnify_settings(version BIGINT,environment TEXT);
 CREATE TABLE rider_trip_payments(trip_id UUID,rider_id UUID,driver_id UUID,amount_kobo BIGINT,status TEXT,payment_reference TEXT,transaction_reference TEXT,monnify_config_version BIGINT,created_at TIMESTAMPTZ,verified_at TIMESTAMPTZ);
 INSERT INTO admin_monnify_settings VALUES(1,'sandbox');`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = testPool.Exec(ctx, `INSERT INTO rider_trip_payments VALUES($1,$2,$2,10000,'success','owned',NULL,1,NOW(),NOW()),($3,$4,$4,20000,'success','other-rider',NULL,1,NOW(),NOW())`, trip, rider, uuid.NewString(), other)
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("GET", "/admin/finance/trip-collections?riderId="+rider, nil)
	api.monnifyCollections(c)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "owned") || strings.Contains(w.Body.String(), "other-rider") {
		t.Fatalf("collection scope: %d %s", w.Code, w.Body)
	}

	// The read-only projection does not expose trip aggregates without trip permission.
	read := call("/admin/riders/summary", "onboarding", true)
	var data struct{ Data map[string]any }
	json.Unmarshal(read.Body.Bytes(), &data)
	if _, ok := data.Data["completedTrips"]; ok {
		t.Fatal("trip aggregates leaked")
	}
}
