package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	shareddb "github.com/luxipha/heyGo_backend/shared/db"
)

func TestPartnerQueueExcludesDeletedAccounts(t *testing.T) {
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_DATABASE_URL is not configured")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	pool, err := shareddb.NewPostgresPool(ctx, shareddb.Config{URL: databaseURL, MaxConns: 4})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := shareddb.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	api := &adminAPI{pool: pool}
	call := func(path string, handler gin.HandlerFunc) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodGet, path, nil)
		c.Set("admin", adminIdentity{Role: "super_admin"})
		handler(c)
		return rec
	}
	summary := func() map[string]int {
		t.Helper()
		rec := call("/admin/drivers/summary", api.partnerSummary)
		var body struct {
			Data map[string]int `json:"data"`
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("summary: %d %s", rec.Code, rec.Body)
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return body.Data
	}
	before := summary()
	prefix := "Deletion regression " + uuid.NewString()
	activeID := uuid.NewString()
	fixtures := []struct {
		id     string
		active bool
		roles  []string
	}{
		{activeID, true, []string{"driver"}},
		{uuid.NewString(), false, []string{}}, // Supported account deletion clears roles.
		{uuid.NewString(), false, []string{"driver"}},
		{uuid.NewString(), true, []string{"rider"}},
	}
	defer func() {
		cleanupCtx, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		for _, f := range fixtures {
			if _, err := pool.Exec(cleanupCtx, `DELETE FROM users WHERE id=$1::uuid`, f.id); err != nil {
				t.Errorf("cleanup fixture: %v", err)
			}
		}
	}()
	for _, f := range fixtures {
		if _, err := pool.Exec(ctx, `INSERT INTO users(id,casper_id_user_id,human_id,roles,active) VALUES($1::uuid,$2,$2,$3,$4)`, f.id, "deleted-queue-test:"+f.id, f.roles, f.active); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO driver_profiles(driver_id,display_name,admin_status,packages_status) VALUES($1::uuid,$2,'pending','pending')`, f.id, prefix); err != nil {
			t.Fatal(err)
		}
	}
	for _, filter := range []string{"all", "awaiting_review"} {
		for _, progress := range []string{"0", "1"} {
			// Exact ID queries must also obey account visibility.
			for _, f := range fixtures {
				rec := call("/admin/drivers?status="+filter+"&progress="+progress+"&q="+f.id, api.listDrivers)
				var body struct {
					Data []struct {
						DriverID  string `json:"driverId"`
						Completed *int   `json:"requirementsCompleted"`
					} `json:"data"`
				}
				if rec.Code != http.StatusOK {
					t.Fatalf("queue status=%s progress=%s active=%v roles=%v: %d %s", filter, progress, f.active, f.roles, rec.Code, rec.Body)
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
					t.Fatal(err)
				}
				if f.id == activeID {
					if len(body.Data) != 1 || body.Data[0].DriverID != activeID {
						t.Fatalf("active driver missing: %s", rec.Body)
					}
					if progress == "1" && body.Data[0].Completed == nil {
						t.Fatalf("verification progress missing: %s", rec.Body)
					}
				} else if len(body.Data) != 0 {
					t.Fatalf("deleted/non-driver account visible: %s", rec.Body)
				}
			}
		}
	}
	after := summary()
	for _, key := range []string{"total", "pending", "awaitingReview"} {
		if after[key] != before[key]+1 {
			t.Errorf("summary %s=%d, want %d; deleted accounts must not count", key, after[key], before[key]+1)
		}
	}
}
