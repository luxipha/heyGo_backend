package repo

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	triptypes "github.com/luxipha/heyGo_backend/services/trip-service/types"
	sharedtypes "github.com/luxipha/heyGo_backend/shared/types"
)

func TestClassificationUsesMarketsNotRegions(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL is not configured")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	creator, approver := uuid.NewString(), uuid.NewString()
	for _, id := range []string{creator, approver} {
		if _, err := tx.Exec(ctx, `INSERT INTO admin_users(id,username,password_hash) VALUES($1::uuid,$1,'test-only')`, id); err != nil {
			t.Fatal(err)
		}
	}
	suffix := uuid.NewString()
	for _, fence := range []struct{ kind, code, polygon string }{
		{"market", "LAGOS", "100 10,101 10,101 11,100 11,100 10"},
		{"market", "OGUN", "101 10,102 10,102 11,101 11,101 10"},
		{"region", "IKEJA", "100 10,100.5 10,100.5 11,100 11,100 10"},
		{"region", "OSHODI", "100.5 10,103 10,103 11,100.5 11,100.5 10"},
		{"airport", "AIRPORT", "100.1 10.1,100.3 10.1,100.3 10.3,100.1 10.3,100.1 10.1"},
	} {
		_, err = tx.Exec(ctx, `INSERT INTO trip_geofences(id,kind,code,name,version,boundary,status,effective_from,created_by,approved_by,approved_at) VALUES($1::uuid,$2,$3,$3,1,ST_GeomFromText($4,4326),'approved',NOW()-INTERVAL '1 hour',$5::uuid,$6::uuid,NOW())`, uuid.NewString(), fence.kind, fence.code+suffix, "MULTIPOLYGON((("+fence.polygon+")))", creator, approver)
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name        string
		lng         float64
		tag, region string
		unavailable bool
	}{
		{"same region and market", 100.4, "LOCAL", "IKEJA", false},
		{"different regions within Lagos market", 100.7, "LOCAL", "OSHODI", false},
		{"different markets", 101.2, "INTERSTATE", "OSHODI", false},
		{"destination region without approved market", 102.2, "", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := classifyTrip(ctx, tx, &triptypes.RideFareModel{Pickup: &sharedtypes.Coordinate{Latitude: 10.2, Longitude: 100.2}, Destination: &sharedtypes.Coordinate{Latitude: 10.5, Longitude: tc.lng}}, time.Now())
			if tc.unavailable {
				if !errors.Is(err, ErrTripClassificationUnavailable) {
					t.Fatalf("expected unavailable market, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(result.Tags, []string{tc.tag, "AIRPORT_PICKUP"}) {
				t.Fatalf("tags: %v", result.Tags)
			}
			if result.OriginRegionCode != "IKEJA"+suffix || result.DestinationRegionCode != tc.region+suffix {
				t.Fatal("region codes were not retained")
			}
			var snapshot map[string]geofenceMatch
			if err := json.Unmarshal(result.Geofences, &snapshot); err != nil {
				t.Fatal(err)
			}
			expectedMarket := "LAGOS"
			if tc.tag == "INTERSTATE" {
				expectedMarket = "OGUN"
			}
			if snapshot["destinationMarket"].Code != expectedMarket+suffix || snapshot["market"].Code != "LAGOS"+suffix {
				t.Fatalf("market snapshot: %s", result.Geofences)
			}
		})
	}
}
