package handler

import (
	"context"
	"errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/luxipha/heyGo_backend/services/payment-service/service"
	"github.com/luxipha/heyGo_backend/shared/delivery"
	"strings"
	"time"
)

type deliveryRefundProvider interface {
	InitiateRefund(context.Context, string, string, int64, string, string, string) (*service.RefundResult, error)
	RefundStatus(context.Context, string) (*service.RefundResult, error)
}

// A processing request is only queried by the same durable reference on retry.
// An ambiguous HTTP failure never permits another money movement request.
func ReconcileDeliveryRefundsOnce(ctx context.Context, pool *pgxpool.Pool, provider deliveryRefundProvider, key []byte) error {
	if provider == nil || len(key) != 32 {
		return nil
	}
	rows, e := pool.Query(ctx, `SELECT trip_id::text FROM delivery_refunds WHERE status IN('pending','processing') AND destination_verified_at IS NOT NULL AND updated_at<now()-INTERVAL '30 seconds' ORDER BY updated_at LIMIT 20`)
	if e != nil {
		return e
	}
	ids := []string{}
	for rows.Next() {
		var id string
		if e = rows.Scan(&id); e != nil {
			rows.Close()
			return e
		}
		ids = append(ids, id)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return e
	}
	for _, id := range ids {
		if e = reconcileDeliveryRefund(ctx, pool, provider, key, id); e != nil {
			return e
		}
	}
	return nil
}
func reconcileDeliveryRefund(ctx context.Context, pool *pgxpool.Pool, provider deliveryRefundProvider, key []byte, id string) error {
	tx, e := pool.Begin(ctx)
	if e != nil {
		return e
	}
	defer tx.Rollback(ctx)
	var ref, txn, status, bank string
	var amount int64
	var ciphertext []byte
	var submitted, lease *time.Time
	token := uuid.NewString()
	e = tx.QueryRow(ctx, `SELECT r.refund_reference,p.transaction_reference,r.amount_kobo,r.status,r.bank_account_ciphertext,r.bank_code,r.submitted_at,r.execution_lease_until FROM delivery_refunds r JOIN delivery_payments p ON p.trip_id=r.trip_id AND p.status='paid' WHERE r.trip_id=$1::uuid AND r.status IN('pending','processing') AND r.destination_verified_at IS NOT NULL FOR UPDATE OF r SKIP LOCKED`, id).Scan(&ref, &txn, &amount, &status, &ciphertext, &bank, &submitted, &lease)
	if errors.Is(e, pgx.ErrNoRows) {
		return nil
	}
	if e != nil {
		return e
	}
	if lease != nil && lease.After(time.Now()) {
		return nil
	}
	// The shared provider supports refunds of at least NGN100. Retain the claim
	// for finance review rather than silently writing it off or changing amount.
	if amount < 10000 {
		_, e = tx.Exec(ctx, `UPDATE delivery_refunds SET status='review',updated_at=now() WHERE trip_id=$1::uuid`, id)
		if e != nil {
			return e
		}
		return tx.Commit(ctx)
	}
	account, e := delivery.OpenRefundDestination(key, id, ciphertext)
	if e != nil {
		return e
	}
	_, e = tx.Exec(ctx, `UPDATE delivery_refunds SET status='processing',submitted_at=COALESCE(submitted_at,now()),execution_token=$2::uuid,execution_lease_until=now()+INTERVAL '1 minute',updated_at=now() WHERE trip_id=$1::uuid`, id, token)
	if e != nil {
		return e
	}
	if e = tx.Commit(ctx); e != nil {
		return e
	}
	var result *service.RefundResult
	if submitted == nil {
		result, e = provider.InitiateRefund(ctx, txn, ref, amount, "HeyGo delivery refund", account, bank)
	} else {
		result, e = provider.RefundStatus(ctx, ref)
	}
	if e != nil || result == nil {
		return nil
	}
	actual, ae := monnifyAmountKobo(result.RefundAmount.String())
	state := "processing"
	if result.RefundReference != ref || result.TransactionReference != txn || ae != nil || actual != amount {
		state = "review"
	} else {
		switch strings.ToUpper(result.RefundStatus) {
		case "COMPLETED", "SUCCESS", "SUCCESSFUL":
			state = "completed"
		case "FAILED", "REJECTED":
			state = "failed"
		}
	}
	_, e = pool.Exec(ctx, `UPDATE delivery_refunds SET status=$3,execution_token=NULL,execution_lease_until=NULL,updated_at=now() WHERE trip_id=$1::uuid AND execution_token=$2::uuid`, id, token, state)
	return e
}
