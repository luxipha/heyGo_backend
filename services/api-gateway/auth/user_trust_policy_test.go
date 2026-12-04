package auth

import (
	"context"
	"github.com/google/uuid"
	sharedauth "github.com/luxipha/heyGo_backend/shared/auth"
	shareddb "github.com/luxipha/heyGo_backend/shared/db"
	"os"
	"testing"
	"time"
)

func TestQATrustSupportedIdentityAndRestart(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not configured")
	}
	ctx := context.Background()
	pool, e := shareddb.NewPostgresPool(ctx, shareddb.Config{URL: os.Getenv("TEST_DATABASE_URL"), MaxConns: 3})
	if e != nil {
		t.Fatal(e)
	}
	defer pool.Close()
	if e = shareddb.Migrate(ctx, pool); e != nil {
		t.Fatal(e)
	}
	s := NewPostgresUserStore(pool)
	ident := sharedauth.Identity{Subject: "qa-trust:" + uuid.NewString(), HumanID: "qa-human:" + uuid.NewString()}
	defer pool.Exec(ctx, "DELETE FROM users WHERE human_id=$1", ident.HumanID)
	u, e := s.UpsertIdentity(ctx, ident)
	if e != nil {
		t.Fatal(e)
	}
	if u.ConsumerTrust != nil {
		t.Fatal("missing trust fabricated")
	}
	ident.TrustCapacity = &sharedauth.TrustCapacity{CalculatedAt: time.Date(2026, 12, 4, 1, 0, 0, 0, time.UTC), Consumer: &sharedauth.TrustCapacityRole{Score: 610, Status: "limited", PolicyVersion: "consumer-v2"}}
	u, e = s.UpsertIdentity(ctx, ident)
	if e != nil {
		t.Fatal(e)
	}
	if u.ConsumerTrust.Score != 610 || u.ConsumerTrust.PolicyVersion != "consumer-v2" {
		t.Fatalf("consumer mismatch %+v", u.ConsumerTrust)
	}
	_, e = s.UpsertIdentity(ctx, ident)
	if e != nil {
		t.Fatal(e)
	}
	var n int
	pool.QueryRow(ctx, "SELECT count(*) FROM consumer_trust_snapshots WHERE user_id=$1", u.ID).Scan(&n)
	if n != 1 {
		t.Fatalf("retry snapshots %d", n)
	}
	restart := NewPostgresUserStore(pool)
	r, e := restart.ByID(ctx, u.ID)
	if e != nil || r.ConsumerTrust.Score != 610 {
		t.Fatalf("restart mismatch %+v %v", r, e)
	}
	t.Log("missing score, supported consumer update, identical retry deduplication, recreated-store read all passed")
}
func TestQATrustRolePolicyIsolation(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not configured")
	}
	ctx := context.Background()
	pool, e := shareddb.NewPostgresPool(ctx, shareddb.Config{URL: os.Getenv("TEST_DATABASE_URL"), MaxConns: 3})
	if e != nil {
		t.Fatal(e)
	}
	defer pool.Close()
	if e = shareddb.Migrate(ctx, pool); e != nil {
		t.Fatal(e)
	}
	ident := sharedauth.Identity{Subject: "qa-trust:" + uuid.NewString(), HumanID: "qa-human:" + uuid.NewString(), TrustCapacity: &sharedauth.TrustCapacity{CalculatedAt: time.Now().UTC(), Provider: &sharedauth.TrustCapacityRole{Score: 720, Status: "active", PolicyVersion: "provider-v1"}, Consumer: &sharedauth.TrustCapacityRole{Score: 610, Status: "limited", PolicyVersion: "consumer-v2"}}}
	defer pool.Exec(ctx, "DELETE FROM users WHERE human_id=$1", ident.HumanID)
	u, e := NewPostgresUserStore(pool).UpsertIdentity(ctx, ident)
	if e != nil {
		t.Fatal(e)
	}
	if u.ConsumerTrust.Score != 610 {
		t.Fatal("provider score leaked")
	}
	if u.ConsumerTrust.PolicyVersion != "consumer-v2" {
		t.Fatalf("consumer policy was %q; expected consumer-v2; provider policy leaked", u.ConsumerTrust.PolicyVersion)
	}
	if u.ProviderTrust.PolicyVersion != "provider-v1" {
		t.Fatal("consumer policy leaked to provider")
	}
	var policy string
	if e = pool.QueryRow(ctx, "SELECT policy_version FROM consumer_trust_snapshots WHERE user_id=$1 ORDER BY id DESC LIMIT 1", u.ID).Scan(&policy); e != nil || policy != "consumer-v2" {
		t.Fatalf("history policy %q: %v", policy, e)
	}
	// A consumer-only refresh must not replace the stored provider policy.
	ident.TrustCapacity.Provider = nil
	ident.TrustCapacity.Consumer.PolicyVersion = "consumer-v3"
	u, e = NewPostgresUserStore(pool).UpsertIdentity(ctx, ident)
	if e != nil || u.ConsumerTrust.PolicyVersion != "consumer-v3" || u.ProviderTrust.PolicyVersion != "provider-v1" {
		t.Fatalf("partial role update: %+v %v", u, e)
	}
	u, e = NewPostgresUserStore(pool).ByID(ctx, u.ID)
	if e != nil || u.ConsumerTrust.PolicyVersion != "consumer-v3" || u.ProviderTrust.PolicyVersion != "provider-v1" {
		t.Fatalf("recreated store: %+v %v", u, e)
	}
}
