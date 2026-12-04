package commission

import (
	"context"
	"errors"
	"github.com/jackc/pgx/v5"
)

// ReserveCommission keeps legacy jobs unchanged and freezes the quoted policy.
func ReserveDelivery(ctx context.Context, tx pgx.Tx, id, driver string) error {
	var policy *string
	var method string
	var amount int64
	err := tx.QueryRow(ctx, `SELECT j.payment_method,q.commission_policy_id::text,COALESCE(q.fare_kobo*p.commission_bps/10000,0) FROM delivery_jobs j JOIN delivery_quotes q ON q.id=j.quote_id LEFT JOIN service_commission_policies p ON p.id=q.commission_policy_id WHERE j.trip_id=$1::uuid`, id).Scan(&method, &policy, &amount)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if policy == nil || method == "prepaid" {
		return nil
	}
	if _, err = tx.Exec(ctx, `INSERT INTO driver_operating_accounts(driver_id)VALUES($1::uuid)ON CONFLICT DO NOTHING`, driver); err != nil {
		return err
	}
	var locked string
	if err = tx.QueryRow(ctx, `SELECT driver_id::text FROM driver_operating_accounts WHERE driver_id=$1::uuid FOR UPDATE`, driver).Scan(&locked); err != nil {
		return err
	}
	var ready bool
	if err = tx.QueryRow(ctx, `SELECT driver_balance_eligible($2::uuid,t.market_code) OR EXISTS(SELECT 1 FROM service_commission_reservations r WHERE r.trip_id=t.id AND r.driver_id=$2::uuid AND r.state='held') FROM trips t WHERE t.id=$1::uuid`, id, driver).Scan(&ready); err != nil {
		return err
	}
	if !ready {
		return ErrInsufficientBalance
	}
	return Reserve(ctx, tx, id, driver, *policy, amount)
}
