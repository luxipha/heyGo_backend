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
	"testing"
)

func TestRiderNotesAndContactPermissionsPersistence(t *testing.T) {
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
	schema := "rider_workspace_" + uuid.NewString()[:8]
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
	rider, other, actor := uuid.NewString(), uuid.NewString(), uuid.NewString()
	_, e = p.Exec(ctx, `INSERT INTO users VALUES($1,ARRAY['rider'],'+2348000000001','qa@example.invalid'),($2,ARRAY['rider'],NULL,NULL)`, rider, other)
	if e != nil {
		t.Fatal(e)
	}
	_, e = p.Exec(ctx, `INSERT INTO admin_users VALUES($1,'QA staff')`, actor)
	if e != nil {
		t.Fatal(e)
	}
	api := &adminAPI{pool: p}
	gin.SetMode(gin.TestMode)
	call := func(id, role, method, path, body string, handler gin.HandlerFunc) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(method, path, bytes.NewBufferString(body))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Params = gin.Params{{Key: "riderID", Value: id}}
		c.Set("admin", adminIdentity{ID: actor, Role: role})
		handler(c)
		return w
	}
	denied := call(rider, "operations", "GET", "/admin/riders/"+rider+"/contact", "", api.staffRiderContact)
	if denied.Code != 403 {
		t.Fatalf("contact denied=%d", denied.Code)
	}
	contact := call(rider, "super_admin", "GET", "/admin/riders/"+rider+"/contact", "", api.staffRiderContact)
	if contact.Code != 200 || contact.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("contact status=%d", contact.Code)
	}
	var audits int
	if e = p.QueryRow(ctx, `SELECT COUNT(*) FROM admin_audit WHERE action='rider.contact_viewed' AND target_id=$1`, rider).Scan(&audits); e != nil || audits != 1 {
		t.Fatalf("contact not audited %v", e)
	}
	// Every type has owning permissions and remains isolated to its Rider.
	for _, tc := range []struct{ kind, role, risk string }{{"internal", "support", ""}, {"payment", "finance", ""}, {"risk", "safety", "high"}} {
		body := map[string]any{"kind": tc.kind, "body": "Synthetic workspace persistence test"}
		if tc.risk != "" {
			body["riskLevel"] = tc.risk
		}
		raw, _ := json.Marshal(body)
		bad := call(rider, "operations", "POST", "/notes", string(raw), api.createStaffRiderNote)
		if bad.Code != 403 {
			t.Fatalf("%s write was not denied", tc.kind)
		}
		good := call(rider, tc.role, "POST", "/notes", string(raw), api.createStaffRiderNote)
		if good.Code != 201 {
			t.Fatalf("%s write=%d %s", tc.kind, good.Code, good.Body)
		}
	}
	read := call(rider, "support", "GET", "/notes?limit=100", "", api.staffRiderNotes)
	var list struct{ Data []struct{ Kind string } }
	if e = json.Unmarshal(read.Body.Bytes(), &list); e != nil || read.Code != 200 || len(list.Data) != 1 || list.Data[0].Kind != "internal" {
		t.Fatalf("note privacy %d %s", read.Code, read.Body)
	}
	isolated := call(other, "super_admin", "GET", "/notes?limit=100", "", api.staffRiderNotes)
	if e = json.Unmarshal(isolated.Body.Bytes(), &list); e != nil || len(list.Data) != 0 {
		t.Fatal("notes crossed Rider scope")
	}
	page := call(rider, "super_admin", "GET", "/notes?limit=1", "", api.staffRiderNotes)
	var paged struct {
		Data []json.RawMessage
		Meta struct{ NextCursor *string }
	}
	if json.Unmarshal(page.Body.Bytes(), &paged) != nil || len(paged.Data) != 1 || paged.Meta.NextCursor == nil {
		t.Fatalf("notes not paginated %s", page.Body)
	}
	// If audit recording fails, contact is not disclosed and note insertion rolls back.
	if _, e = p.Exec(ctx, "DROP TABLE admin_audit"); e != nil {
		t.Fatal(e)
	}
	blocked := call(rider, "super_admin", "GET", "/contact", "", api.staffRiderContact)
	if blocked.Code != 503 {
		t.Fatal("contact disclosed without audit")
	}
	failed := call(rider, "support", "POST", "/notes", `{"kind":"internal","body":"Should roll back with the audit"}`, api.createStaffRiderNote)
	if failed.Code != 503 {
		t.Fatal("missing audit did not fail write")
	}
	var count int
	_ = p.QueryRow(ctx, `SELECT COUNT(*) FROM rider_staff_notes`).Scan(&count)
	if count != 3 {
		t.Fatalf("note not rolled back: %d", count)
	}
}
