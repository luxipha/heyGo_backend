package handler

import (
	"context"
	"encoding/json"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestAmendmentClassificationUsesMarkets(t *testing.T) {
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
	// A transaction-local table exercises the production UPDATE without changing trip records.
	_, err = tx.Exec(ctx, `CREATE TEMP TABLE trips(id uuid,market_code text,destination_region_code text,regulatory_tags text[],classification_geofences jsonb,classified_at timestamptz) ON COMMIT DROP`)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, market, tag string
		airport           bool
	}{
		{"across Lagos regions", "LAGOS", "LOCAL", false},
		{"across markets", "OGUN", "INTERSTATE", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			trip := uuid.NewString()
			_, err := tx.Exec(ctx, `INSERT INTO trips VALUES($1::uuid,'LAGOS','IKEJA',ARRAY['INTERSTATE','AIRPORT_PICKUP','AIRPORT_DROPOFF'],'{"market":{"code":"LAGOS"}}',NOW())`, trip)
			if err != nil {
				t.Fatal(err)
			}
			var airport map[string]any
			if tc.airport {
				airport = map[string]any{"code": "AIRPORT"}
			}
			err = persistAmendmentClassification(ctx, tx, trip, map[string]any{"code": "OSHODI"}, airport, map[string]any{"code": tc.market})
			if err != nil {
				t.Fatal(err)
			}
			var tags []string
			var region string
			var raw []byte
			err = tx.QueryRow(ctx, `SELECT regulatory_tags,destination_region_code,classification_geofences FROM trips WHERE id=$1::uuid`, trip).Scan(&tags, &region, &raw)
			if err != nil {
				t.Fatal(err)
			}
			expected := []string{tc.tag, "AIRPORT_PICKUP"}
			if tc.airport {
				expected = append(expected, "AIRPORT_DROPOFF")
			}
			if !reflect.DeepEqual(tags, expected) || region != "OSHODI" {
				t.Fatalf("tags=%v region=%s", tags, region)
			}
			var snapshot map[string]json.RawMessage
			if err = json.Unmarshal(raw, &snapshot); err != nil {
				t.Fatal(err)
			}
			var destinationMarket map[string]any
			if err = json.Unmarshal(snapshot["destinationMarket"], &destinationMarket); err != nil {
				t.Fatal(err)
			}
			if destinationMarket["code"] != tc.market || string(snapshot["market"]) != `{"code": "LAGOS"}` {
				t.Fatalf("snapshot=%s", raw)
			}
		})
	}
}
