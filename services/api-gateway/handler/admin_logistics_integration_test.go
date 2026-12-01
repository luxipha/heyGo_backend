package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	shareddb "github.com/luxipha/heyGo_backend/shared/db"
)

func TestLogisticsPolicyAndReviewHandlers(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("isolated TEST_DATABASE_URL required")
	}
	ctx := context.Background()
	pool, err := shareddb.NewPostgresPool(ctx, shareddb.Config{URL: dsn, MaxConns: 3})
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
	staff, approver, owner := uuid.NewString(), uuid.NewString(), uuid.NewString()
	market := "LOG_API_" + uuid.NewString()
	for _, id := range []string{staff, approver} {
		exec(`INSERT INTO admin_users(id,username,password_hash) VALUES($1::uuid,$1,'test')`, id)
	}
	exec(`INSERT INTO users(id,casper_id_user_id,human_id,roles) VALUES($1::uuid,$1,$1,ARRAY['driver'])`, owner)
	exec(`INSERT INTO driver_profiles(driver_id) VALUES($1::uuid)`, owner)
	exec(`INSERT INTO logistics_partner_profiles(driver_id,wheel_type,purpose,carrier,max_weight_grams,package_slots,sizes) VALUES($1::uuid,'bicycle','packages','box',10000,1,ARRAY['small'])`, owner)
	a := &adminAPI{pool: pool}
	gin.SetMode(gin.TestMode)
	call := func(body string, review bool, want int) []byte {
		t.Helper()
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest("PUT", "/admin/driver-requirements/logistics/policies", strings.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Set("admin", adminIdentity{ID: staff, Username: "test", Role: "super_admin"})
		if review {
			c.Params = gin.Params{{Key: "driverID", Value: owner}}
			a.reviewLogisticsPartner(c)
		} else {
			a.saveLogisticsPolicy(c)
		}
		if w.Code != want {
			t.Fatalf("got %d want %d: %s", w.Code, want, w.Body.String())
		}
		return w.Body.Bytes()
	}
	policyBody := fmt.Sprintf(`{"marketCode":%q,"wheelType":"bicycle","purpose":"packages","enabled":true,"version":0}`, market)
	call(policyBody, false, 409) // Cannot enable outside an approved market.
	exec(`INSERT INTO trip_geofences(id,kind,code,name,version,boundary,status,effective_from,created_by,approved_by,approved_at) VALUES($1::uuid,'market',$2,$2,1,ST_GeomFromText('MULTIPOLYGON(((125 15,126 15,126 16,125 16,125 15)))',4326),'approved',NOW()-INTERVAL '1 day',$3::uuid,$4::uuid,NOW())`, uuid.NewString(), market, staff, approver)
	var result struct {
		Data logisticsPolicy `json:"data"`
	}
	if err = json.Unmarshal(call(policyBody, false, 200), &result); err != nil {
		t.Fatal(err)
	}
	policy := result.Data.Version
	call(policyBody, false, 409)
	review := fmt.Sprintf(`{"policyVersion":%d,"profileVersion":1,"version":0,"status":"approved","reason":"Reviewed synthetic partner"}`, policy)
	call(review, true, 409) // Incomplete identity cannot be approved.
	var count int
	if err = pool.QueryRow(ctx, `SELECT COUNT(*) FROM logistics_partner_reviews WHERE driver_id=$1::uuid`, owner).Scan(&count); err != nil || count != 0 {
		t.Fatalf("failed review persisted: %d %v", count, err)
	}
	exec(`UPDATE users SET phone_e164=$2,phone_verified_at=NOW() WHERE id=$1::uuid`, owner, fmt.Sprintf("+23480%07d", time.Now().UnixNano()%10000000))
	exec(`UPDATE driver_profiles SET manual_verification_status='approved' WHERE driver_id=$1::uuid`, owner)
	call(review, true, 200)
	call(review, true, 409)
	ready := func(want bool) {
		t.Helper()
		var got bool
		if err = pool.QueryRow(ctx, `SELECT logistics_partner_ready($1::uuid,$2)`, owner, market).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("ready=%v want %v", got, want)
		}
	}
	ready(true)
	// Staff read-back exposes the same profile and review tokens used above.
	read := httptest.NewRecorder()
	readContext, _ := gin.CreateTestContext(read)
	readContext.Request = httptest.NewRequest("GET", "/admin/drivers/"+owner+"/logistics-profile", nil)
	readContext.Params = gin.Params{{Key: "driverID", Value: owner}}
	a.logisticsPartner(readContext)
	if read.Code != 200 || !json.Valid(read.Body.Bytes()) || !strings.Contains(read.Body.String(), `"profileVersion":1`) {
		t.Fatalf("staff read-back failed: %d %s", read.Code, read.Body.String())
	}
	exec(`UPDATE logistics_partner_profiles SET version=2,max_weight_grams=15000 WHERE driver_id=$1::uuid`, owner)
	ready(false)
	call(strings.Replace(review, `"version":0`, `"version":1`, 1), true, 409) // Old profile revision cannot be reviewed.
	updated := strings.Replace(strings.Replace(review, `"profileVersion":1`, `"profileVersion":2`, 1), `"version":0`, `"version":1`, 1)
	call(updated, true, 200)
	ready(true)
	disable := fmt.Sprintf(`{"marketCode":%q,"wheelType":"bicycle","purpose":"packages","enabled":false,"version":%d}`, market, policy)
	call(disable, false, 200)
	ready(false)
	var audits int
	if err = pool.QueryRow(ctx, `SELECT COUNT(*) FROM admin_audit WHERE admin_id=$1::uuid AND action IN('driver.requirement.logistics_policy','driver.logistics.review')`, staff).Scan(&audits); err != nil || audits != 4 {
		t.Fatalf("audit count=%d err=%v", audits, err)
	}
}
