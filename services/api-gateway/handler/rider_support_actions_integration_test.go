package handler

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	gatewayauth "github.com/luxipha/heyGo_backend/services/api-gateway/auth"
	shareddb "github.com/luxipha/heyGo_backend/shared/db"
	"github.com/luxipha/heyGo_backend/shared/storage"
)

type riderPhotoTestStore struct{ storage.ObjectStore }

func (riderPhotoTestStore) Head(context.Context, string) (storage.ObjectInfo, error) {
	return storage.ObjectInfo{Size: 100, ContentType: "image/png"}, nil
}
func (riderPhotoTestStore) PresignGet(_ context.Context, key string, _ time.Duration) (string, error) {
	return "https://photos.example/" + key, nil
}

func TestRiderSupportActionsOwnershipAndPhotoPersistence(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not configured")
	}
	ctx := context.Background()
	pool, err := shareddb.NewPostgresPool(ctx, shareddb.Config{URL: url, MaxConns: 4})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err = shareddb.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	owner, other, caseID, upload := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	for _, id := range []string{owner, other} {
		if _, err = pool.Exec(ctx, `INSERT INTO users(id,roles) VALUES($1::UUID,ARRAY['rider'])`, id); err != nil {
			t.Fatal(err)
		}
	}
	defer pool.Exec(ctx, `DELETE FROM users WHERE id=ANY($1::UUID[])`, []string{owner, other})
	if _, err = pool.Exec(ctx, `INSERT INTO support_cases(id,opened_by,audience,topic_code,subject) VALUES($1::UUID,$2::UUID,'rider','account','Test request')`, caseID, owner); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO support_uploads(id,owner_id,storage_key,content_type,size_bytes,expires_at) VALUES($1::UUID,$2::UUID,$3,'image/png',100,NOW()+INTERVAL '15 minutes')`, upload, owner, "test/"+upload); err != nil {
		t.Fatal(err)
	}
	r := gin.New()
	g := r.Group("", func(c *gin.Context) {
		c.Set("authenticated-user", gatewayauth.User{ID: c.GetHeader("X-Owner"), Roles: []string{"rider"}})
	})
	registerSupportRoutes(g, pool, riderPhotoTestStore{})
	registerRiderIdentityRoutes(g, pool, PhoneAuthConfig{})
	call := func(method, path, user, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Owner", user)
		r.ServeHTTP(w, req)
		return w
	}
	if _, err = pool.Exec(ctx, `UPDATE users SET nin_verified=TRUE WHERE id=$1::UUID`, owner); err != nil {
		t.Fatal(err)
	}
	if w := call("GET", "/rider/profile", owner, ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"idVerified":true`) {
		t.Fatalf("verified identity: %d %s", w.Code, w.Body)
	}
	if w := call("GET", "/rider/profile", other, ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"idVerified":false`) {
		t.Fatalf("unverified identity: %d %s", w.Code, w.Body)
	}

	path := "/support/cases/" + caseID + "/status"
	if w := call("POST", path, other, `{"action":"close"}`); w.Code != 404 {
		t.Fatalf("foreign case: %d %s", w.Code, w.Body)
	}
	for _, action := range []string{"close", "close", "reopen"} {
		if w := call("POST", path, owner, fmt.Sprintf(`{"action":%q}`, action)); w.Code != 200 {
			t.Fatalf("status: %d %s", w.Code, w.Body)
		}
	}
	var status string
	if err = pool.QueryRow(ctx, `SELECT status FROM support_cases WHERE id=$1::UUID`, caseID).Scan(&status); err != nil || status != "open" {
		t.Fatalf("persisted status %s %v", status, err)
	}
	body := fmt.Sprintf(`{"uploadId":%q}`, upload)
	if w := call("PUT", "/rider/profile/photo", other, body); w.Code != 400 {
		t.Fatalf("foreign upload: %d %s", w.Code, w.Body)
	}
	for i := 0; i < 2; i++ {
		if w := call("PUT", "/rider/profile/photo", owner, body); w.Code != 200 || !strings.Contains(w.Body.String(), "photos.example") {
			t.Fatalf("photo save/retry: %d %s", w.Code, w.Body)
		}
	}
	if w := call("GET", "/rider/profile/photo", other, ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"photoUrl":null`) {
		t.Fatalf("foreign read: %d %s", w.Code, w.Body)
	}
	var consumed bool
	if err = pool.QueryRow(ctx, `SELECT consumed_at IS NOT NULL FROM support_uploads WHERE id=$1::UUID`, upload).Scan(&consumed); err != nil || !consumed {
		t.Fatalf("upload consumption: %v %v", consumed, err)
	}
	// Evidence-bearing replies remain idempotent after their upload is consumed.
	evidence, clientID := uuid.NewString(), uuid.NewString()
	if _, err = pool.Exec(ctx, `INSERT INTO support_uploads(id,owner_id,storage_key,content_type,size_bytes,expires_at) VALUES($1::UUID,$2::UUID,$3,'image/png',100,NOW()+INTERVAL '15 minutes')`, evidence, owner, "test/"+evidence); err != nil {
		t.Fatal(err)
	}
	messagePath := "/support/cases/" + caseID + "/messages"
	message := fmt.Sprintf(`{"body":"Photo attached","clientMessageId":%q,"uploadIds":[%q]}`, clientID, evidence)
	for i := 0; i < 2; i++ {
		if w := call("POST", messagePath, owner, message); w.Code != 201 {
			t.Fatalf("photo replay: %d %s", w.Code, w.Body)
		}
	}
	changed := fmt.Sprintf(`{"body":"Photo attached","clientMessageId":%q,"uploadIds":[]}`, clientID)
	if w := call("POST", messagePath, owner, changed); w.Code < 400 {
		t.Fatalf("changed evidence accepted: %d %s", w.Code, w.Body)
	}
	if w := call("POST", path, owner, `{"action":"close"}`); w.Code != 200 {
		t.Fatalf("close: %d %s", w.Code, w.Body)
	}
	if w := call("POST", messagePath, owner, message); w.Code != 201 {
		t.Fatalf("closed-case replay: %d %s", w.Code, w.Body)
	}
	var messages int
	if err = pool.QueryRow(ctx, `SELECT COUNT(*) FROM support_case_messages WHERE case_id=$1::UUID AND client_message_id=$2::UUID`, caseID, clientID).Scan(&messages); err != nil || messages != 1 {
		t.Fatalf("duplicate evidence reply: %d %v", messages, err)
	}

}
