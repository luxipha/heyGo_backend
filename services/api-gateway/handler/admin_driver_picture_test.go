package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/luxipha/heyGo_backend/shared/storage"
)

type pictureTestStore struct{ *privacyMemoryStore }

func (s *pictureTestStore) Head(ctx context.Context, key string) (storage.ObjectInfo, error) {
	return storage.ObjectInfo{Size: int64(len(s.objects[key])), ContentType: "image/png"}, nil
}
func pictureTestPNG() []byte {
	var b bytes.Buffer
	_ = png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 4, 4)))
	return b.Bytes()
}
func TestDriverPictureValidation(t *testing.T) {
	if !validDriverPicture(pictureTestPNG(), "image/png") {
		t.Fatal("PNG rejected")
	}
	if validDriverPicture(pictureTestPNG(), "image/jpeg") || validDriverPicture([]byte("not a picture"), "image/png") {
		t.Fatal("invalid picture accepted")
	}
	if adminRoutePermission("PUT", "/admin/drivers/:driverID/picture") != permissionDriverWrite {
		t.Fatal("replacement must require driver review")
	}
}
func TestReplaceDriverPicturePreservesApproval(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not configured")
	}
	ctx := context.Background()
	base, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer base.Close()
	schema := "picture_" + uuid.NewString()[:8]
	if _, err = base.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	defer base.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	_, err = pool.Exec(ctx, `CREATE TABLE driver_profiles(driver_id UUID PRIMARY KEY,manual_verification_status TEXT,admin_status TEXT,updated_at TIMESTAMPTZ DEFAULT NOW());
 CREATE TABLE driver_documents(id UUID PRIMARY KEY,driver_id UUID,type TEXT,status TEXT,storage_key TEXT,metadata JSONB,submitted_at TIMESTAMPTZ DEFAULT NOW(),reviewed_at TIMESTAMPTZ);
 CREATE TABLE admin_document_uploads(id UUID PRIMARY KEY,admin_id UUID,driver_id UUID,type TEXT,side TEXT,storage_key TEXT,content_type TEXT,size_bytes BIGINT,expires_at TIMESTAMPTZ,consumed_at TIMESTAMPTZ);
 CREATE TABLE admin_audit(id UUID,admin_id UUID,action TEXT,target_driver_id UUID,target_type TEXT,target_id TEXT,details JSONB,before_state JSONB,after_state JSONB,reason TEXT);
 CREATE TABLE users(id UUID PRIMARY KEY,roles TEXT[]);
 CREATE TABLE driver_notifications(id BIGSERIAL PRIMARY KEY,driver_id UUID,source_event_id TEXT,type TEXT,title TEXT,message TEXT,data JSONB,UNIQUE(driver_id,source_event_id));
 CREATE TABLE driver_devices(id UUID PRIMARY KEY,driver_id UUID);
 CREATE TABLE driver_notification_push_deliveries(notification_id BIGINT,device_id UUID,UNIQUE(notification_id,device_id));
 CREATE FUNCTION driver_notification_allowed(UUID,TEXT) RETURNS BOOLEAN LANGUAGE SQL AS 'SELECT TRUE';
 CREATE TABLE user_events(id BIGSERIAL PRIMARY KEY,recipient_id UUID,source_event_id TEXT,type TEXT,data JSONB,occurred_at TIMESTAMPTZ DEFAULT NOW(),UNIQUE(recipient_id,source_event_id,type));`)
	if err != nil {
		t.Fatal(err)
	}
	driver, actor, old := uuid.NewString(), uuid.NewString(), uuid.NewString()
	if _, err = pool.Exec(ctx, `INSERT INTO users VALUES($1,ARRAY['driver'])`, driver); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO driver_profiles(driver_id,manual_verification_status,admin_status) VALUES($1,'approved','approved')`, driver); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO driver_documents VALUES($1,$2,'driver_picture','approved','old','{}',NOW()-interval '1 day',NOW())`, old, driver); err != nil {
		t.Fatal(err)
	}
	store := &pictureTestStore{newPrivacyMemoryStore()}
	api := &adminAPI{pool: pool, files: store}
	reserve := func(owner, target, kind string) string {
		t.Helper()
		id := uuid.NewString()
		store.objects[id] = pictureTestPNG()
		_, e := pool.Exec(ctx, `INSERT INTO admin_document_uploads VALUES($1::uuid,$2::uuid,$3::uuid,$4,'document',$1::text,'image/png',$5,NOW()+interval '10 minutes',NULL)`, id, owner, target, kind, len(store.objects[id]))
		if e != nil {
			t.Fatal(e)
		}
		return id
	}
	call := func(role, upload, expected string) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(map[string]string{"uploadId": upload, "expectedDocumentId": expected})
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest("PUT", "/picture", bytes.NewReader(raw))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Params = gin.Params{{Key: "driverID", Value: driver}}
		c.Set("admin", adminIdentity{ID: actor, Role: role})
		api.replaceDriverPicture(c)
		return w
	}
	upload := reserve(actor, driver, "driver_picture")
	for _, role := range []string{"onboarding", "support"} {
		if w := call(role, upload, old); w.Code != 403 {
			t.Fatalf("role %s: %d %s", role, w.Code, w.Body)
		}
	}
	for _, bad := range []string{reserve(uuid.NewString(), driver, "driver_picture"), reserve(actor, uuid.NewString(), "driver_picture"), reserve(actor, driver, "id_document")} {
		if w := call("super_admin", bad, old); w.Code != 400 {
			t.Fatalf("foreign upload: %d %s", w.Code, w.Body)
		}
	}
	if w := call("super_admin", upload, uuid.NewString()); w.Code != 409 {
		t.Fatalf("stale: %d %s", w.Code, w.Body)
	}
	expired := reserve(actor, driver, "driver_picture")
	if _, err = pool.Exec(ctx, `UPDATE admin_document_uploads SET expires_at=NOW()-interval '1 minute' WHERE id=$1`, expired); err != nil {
		t.Fatal(err)
	}
	if w := call("super_admin", expired, old); w.Code != 400 {
		t.Fatalf("expired upload: %d %s", w.Code, w.Body)
	}
	broken := reserve(actor, driver, "driver_picture")
	store.objects[broken] = bytes.Repeat([]byte("x"), len(store.objects[broken]))
	if w := call("super_admin", broken, old); w.Code != 400 {
		t.Fatalf("broken image: %d %s", w.Code, w.Body)
	}
	w := call("super_admin", upload, old)
	if w.Code != 200 {
		t.Fatalf("replace: %d %s", w.Code, w.Body)
	}
	var identity, approval string
	_ = pool.QueryRow(ctx, `SELECT manual_verification_status,admin_status FROM driver_profiles WHERE driver_id=$1`, driver).Scan(&identity, &approval)
	if identity != "approved" || approval != "approved" {
		t.Fatal("approval changed")
	}
	var id, key, status string
	err = pool.QueryRow(ctx, `SELECT id::text,storage_key,status FROM driver_documents WHERE id<>$1`, old).Scan(&id, &key, &status)
	if err != nil || status != "approved" || key == upload || !bytes.Equal(store.objects[key], pictureTestPNG()) {
		t.Fatalf("portrait: %s %s %v", key, status, err)
	}
	if w = call("super_admin", upload, id); w.Code != 400 {
		t.Fatalf("reused upload: %d %s", w.Code, w.Body)
	}
	var count int
	_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM admin_audit WHERE action='driver.picture.replaced' AND admin_id=$1`, actor).Scan(&count)
	if count != 1 {
		t.Fatal("audit missing")
	}
	// An unapproved identity stays unapproved and its replacement awaits review.
	_, _ = pool.Exec(ctx, `UPDATE driver_profiles SET manual_verification_status='rejected',admin_status='pending' WHERE driver_id=$1`, driver)
	if w = call("super_admin", reserve(actor, driver, "driver_picture"), id); w.Code != 200 {
		t.Fatalf("pending replacement: %d %s", w.Code, w.Body)
	}
	_ = pool.QueryRow(ctx, `SELECT status FROM driver_documents ORDER BY submitted_at DESC LIMIT 1`).Scan(&status)
	if status != "under_review" {
		t.Fatal("replacement approved unverified identity")
	}
}
