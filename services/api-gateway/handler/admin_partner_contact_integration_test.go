package handler

import (
	"context"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestPartnerContactPermissionsAndAudit(t *testing.T) {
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
	schema := "partner_contact_" + uuid.NewString()[:8]
	if _, e = pool.Exec(ctx, "CREATE SCHEMA "+schema); e != nil {
		t.Fatal(e)
	}
	defer pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
	cfg, e := pgxpool.ParseConfig(url)
	if e != nil {
		t.Fatal(e)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	p, e := pgxpool.NewWithConfig(ctx, cfg)
	if e != nil {
		t.Fatal(e)
	}
	defer p.Close()
	_, e = p.Exec(ctx, `CREATE TABLE users(id UUID PRIMARY KEY,roles TEXT[],phone_e164 TEXT,email TEXT);
 CREATE TABLE admin_users(id UUID PRIMARY KEY,username TEXT);
 CREATE TABLE admin_audit(id UUID,admin_id UUID,action TEXT,target_driver_id UUID,target_type TEXT,target_id TEXT,details JSONB,before_state JSONB,after_state JSONB,reason TEXT);
 CREATE TABLE rider_staff_notes(id UUID PRIMARY KEY,rider_id UUID,actor_id UUID,kind TEXT,body TEXT,risk_level TEXT,created_at TIMESTAMPTZ DEFAULT NOW());`)
	if e != nil {
		t.Fatal(e)
	}

	driver, rider, actor := uuid.NewString(), uuid.NewString(), uuid.NewString()
	_, e = p.Exec(ctx, `INSERT INTO users VALUES($1,ARRAY['driver'],'+2348000000001','qa@example.invalid'),($2,ARRAY['rider'],NULL,NULL)`, driver, rider)
	if e != nil {
		t.Fatal(e)
	}
	api := &adminAPI{pool: p}
	gin.SetMode(gin.TestMode)
	call := func(id, role string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest("GET", "/contact", nil)
		c.Params = gin.Params{{Key: "driverID", Value: id}}
		c.Set("admin", adminIdentity{ID: actor, Role: role})
		api.staffPartnerContact(c)
		return w
	}
	if w := call(driver, "operations"); w.Code != 403 {
		t.Fatalf("denied: %d %s", w.Code, w.Body)
	}
	if w := call("bad-id", "super_admin"); w.Code != 400 {
		t.Fatalf("invalid ID: %d", w.Code)
	}
	if w := call(rider, "super_admin"); w.Code != 404 {
		t.Fatalf("non-driver: %d", w.Code)
	}
	w := call(driver, "super_admin")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "+2348000000001") || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("contact: %d %s", w.Code, w.Body)
	}
	var count int
	var payload string
	e = p.QueryRow(ctx, `SELECT COUNT(*),COALESCE(string_agg(details::TEXT,' '),'') FROM admin_audit WHERE action='driver.contact_viewed' AND target_id=$1 AND target_driver_id=$1::UUID`, driver).Scan(&count, &payload)
	if e != nil || count != 1 || strings.Contains(payload, "2348000000001") {
		t.Fatalf("audit: %d %s %v", count, payload, e)
	}
	if _, e = p.Exec(ctx, `DROP TABLE admin_audit`); e != nil {
		t.Fatal(e)
	}
	w = call(driver, "super_admin")
	if w.Code != 503 || strings.Contains(w.Body.String(), "2348000000001") {
		t.Fatalf("audit failure leaked contact: %d %s", w.Code, w.Body)
	}
}
