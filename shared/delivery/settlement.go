package delivery

import (
	"context"
	"encoding/json"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/luxipha/heyGo_backend/shared/commission"
	"github.com/luxipha/heyGo_backend/shared/statutory"
	"math"
)

// Accrual is not payout. Prepaid funds become an Operating Balance credit only
// after custody ends. Direct collection is a driver assertion, not bank proof.
func settle(ctx context.Context, tx pgx.Tx, id string) error {
	var driver, method, stage string
	var gross, fee, earnings int64
	if e := tx.QueryRow(ctx, `SELECT e.driver_id::text,j.payment_method,j.stage,e.fare_kobo,e.commission_kobo,e.earnings_kobo FROM driver_trip_earnings e JOIN delivery_jobs j ON j.trip_id=e.trip_id WHERE e.trip_id=$1::uuid`, id).Scan(&driver, &method, &stage, &gross, &fee, &earnings); e != nil {
		return e
	}
	delta := -fee
	kind := "delivery_commission"
	if method == "prepaid" {
		delta = earnings
		kind = "delivery_collection"
	}
	var policy *string
	if e := tx.QueryRow(ctx, `SELECT q.commission_policy_id::text FROM delivery_jobs j JOIN delivery_quotes q ON q.id=j.quote_id WHERE j.trip_id=$1::uuid`, id).Scan(&policy); e != nil {
		return e
	}
	if policy != nil && method != "prepaid" {
		if e := commission.Settle(ctx, tx, id, fee); e != nil {
			return e
		}
		delta = 0
	}
	if delta != 0 {
		if _, e := tx.Exec(ctx, `INSERT INTO driver_operating_accounts(driver_id)VALUES($1::uuid)ON CONFLICT DO NOTHING`, driver); e != nil {
			return e
		}
		var balance int64
		if e := tx.QueryRow(ctx, `SELECT balance_kobo FROM driver_operating_accounts WHERE driver_id=$1::uuid FOR UPDATE`, driver).Scan(&balance); e != nil {
			return e
		}
		var posted bool
		if e := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM driver_operating_entries WHERE source_key=$1)`, "delivery-settlement:"+id).Scan(&posted); e != nil {
			return e
		}
		if !posted {
			if delta > 0 && balance > math.MaxInt64-delta || delta < 0 && balance < math.MinInt64-delta {
				return ErrUnavailable
			}
			balance += delta
			details, _ := json.Marshal(map[string]any{"deliveryId": id, "bankPayout": false, "stage": stage, "providerVerified": method == "prepaid"})
			if _, e := tx.Exec(ctx, `INSERT INTO driver_operating_entries(id,driver_id,kind,delta_kobo,balance_after_kobo,source_key,details)VALUES($1::uuid,$2::uuid,$3,$4,$5,$6,$7::jsonb)`, uuid.NewString(), driver, kind, delta, balance, "delivery-settlement:"+id, details); e != nil {
				return e
			}
			if _, e := tx.Exec(ctx, `UPDATE driver_operating_accounts SET balance_kobo=$2,updated_at=now() WHERE driver_id=$1::uuid`, driver, balance); e != nil {
				return e
			}
			if delta > 0 {
				if e := statutory.RepayArrears(ctx, tx, driver, "delivery_collection", &balance); e != nil {
					return e
				}
			}
		}
	}
	if _, e := tx.Exec(ctx, `SELECT refresh_driver_operating_market($1::uuid)`, driver); e != nil {
		return e
	}
	if stage == "delivered" {
		_, e := tx.Exec(ctx, `INSERT INTO trip_settlements(trip_id,driver_id,rider_id,expected_amount_kobo,fare_amount_kobo,status,resolved_at,collection_method) SELECT t.id,t.assigned_driver_id,t.rider_id,$2,$2,'confirmed',now(),$3 FROM trips t WHERE t.id=$1::uuid ON CONFLICT DO NOTHING`, id, gross, map[bool]string{true: "monnify", false: "direct"}[method == "prepaid"])
		return e
	}
	return nil
}
