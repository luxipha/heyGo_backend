// Package commission reserves service fees against the shared Operating Balance.
package commission

import (
	"context"
	"errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

var ErrInsufficientBalance = errors.New("commission_balance_insufficient")

// Reserve must run in the same transaction as acceptance/claim. Repricing can
// call it again with a new estimate; only the difference is reserved or released.
func Reserve(ctx context.Context, tx pgx.Tx, trip, driver, policy string, amount int64) error {
	if amount < 0 {
		return errors.New("invalid commission amount")
	}
	if _, err := tx.Exec(ctx, `INSERT INTO driver_operating_accounts(driver_id)VALUES($1::uuid)ON CONFLICT DO NOTHING`, driver); err != nil {
		return err
	}
	var available int64
	if err := tx.QueryRow(ctx, `SELECT balance_kobo-refund_reserved_kobo-commission_reserved_kobo FROM driver_operating_accounts WHERE driver_id=$1::uuid FOR UPDATE`, driver).Scan(&available); err != nil {
		return err
	}
	floor, err := marketFloor(ctx, tx, trip)
	if err != nil {
		return err
	}
	var held int64
	var owner, state string
	err = tx.QueryRow(ctx, `SELECT driver_id::text,reserved_kobo,state FROM service_commission_reservations WHERE trip_id=$1::uuid FOR UPDATE`, trip).Scan(&owner, &held, &state)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if err == nil && state == "settled" {
		return nil
	}
	if err == nil && state == "held" && owner != driver {
		return errors.New("commission reservation belongs to another driver")
	}
	if state != "held" {
		held = 0
	}
	if amount-held > available+floor {
		return ErrInsufficientBalance
	}
	// Reservation row first: the account guard reads held rows for the floor.
	if _, err = tx.Exec(ctx, `INSERT INTO service_commission_reservations(trip_id,driver_id,policy_id,reserved_kobo,state)VALUES($1::uuid,$2::uuid,$3::uuid,$4,'held') ON CONFLICT(trip_id)DO UPDATE SET driver_id=excluded.driver_id,policy_id=excluded.policy_id,reserved_kobo=excluded.reserved_kobo,state='held',updated_at=now()`, trip, driver, policy, amount); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE driver_operating_accounts SET commission_reserved_kobo=commission_reserved_kobo+$2,updated_at=now() WHERE driver_id=$1::uuid`, driver, amount-held)
	return err
}

// marketFloor is the approved negative allowance of the trip's market in kobo
// (0 when the market does not allow a negative Operating Balance).
func marketFloor(ctx context.Context, tx pgx.Tx, trip string) (int64, error) {
	var floor int64
	err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT operating_negative_floor_kobo(market_code) FROM trips WHERE id=$1::uuid),0)`, trip).Scan(&floor)
	return floor, err
}

func Release(ctx context.Context, tx pgx.Tx, trip string) error {
	return closeReservation(ctx, tx, trip, nil)
}
func Settle(ctx context.Context, tx pgx.Tx, trip string, amount int64) error {
	return closeReservation(ctx, tx, trip, &amount)
}
func closeReservation(ctx context.Context, tx pgx.Tx, trip string, charge *int64) error {
	var driver string
	err := tx.QueryRow(ctx, `SELECT driver_id::text FROM service_commission_reservations WHERE trip_id=$1::uuid`, trip).Scan(&driver)
	if errors.Is(err, pgx.ErrNoRows) {
		if charge != nil && *charge > 0 {
			return errors.New("commission reservation missing")
		}
		return nil
	}
	if err != nil {
		return err
	}
	var balance, reserved, refund int64
	if err = tx.QueryRow(ctx, `SELECT balance_kobo,commission_reserved_kobo,refund_reserved_kobo FROM driver_operating_accounts WHERE driver_id=$1::uuid FOR UPDATE`, driver).Scan(&balance, &reserved, &refund); err != nil {
		return err
	}
	var held int64
	var state string
	if err = tx.QueryRow(ctx, `SELECT reserved_kobo,state FROM service_commission_reservations WHERE trip_id=$1::uuid FOR UPDATE`, trip).Scan(&held, &state); err != nil {
		return err
	}
	if state != "held" {
		return nil
	}
	amount := int64(0)
	next := "released"
	if charge != nil {
		amount = *charge
		next = "settled"
	}
	if amount < 0 {
		return errors.New("invalid commission amount")
	}
	floor, err := marketFloor(ctx, tx, trip)
	if err != nil {
		return err
	}
	if balance-amount+floor < refund+reserved-held {
		return ErrInsufficientBalance
	}
	if _, err = tx.Exec(ctx, `UPDATE driver_operating_accounts SET balance_kobo=balance_kobo-$2,commission_reserved_kobo=commission_reserved_kobo-$3,updated_at=now() WHERE driver_id=$1::uuid`, driver, amount, held); err != nil {
		return err
	}
	if amount > 0 {
		if _, err = tx.Exec(ctx, `INSERT INTO driver_operating_entries(id,driver_id,kind,delta_kobo,balance_after_kobo,source_key,details)VALUES($1::uuid,$2::uuid,'service_commission',$3,$4,$5,jsonb_build_object('tripId',$6::text,'serviceCommission',true))`, uuid.NewString(), driver, -amount, balance-amount, "service-commission:"+trip, trip); err != nil {
			return err
		}
	}
	_, err = tx.Exec(ctx, `UPDATE service_commission_reservations SET state=$2,updated_at=now() WHERE trip_id=$1::uuid`, trip, next)
	return err
}
