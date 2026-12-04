package handler

import (
	"context"
	"errors"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	paymenttypes "github.com/luxipha/heyGo_backend/services/payment-service/types"
	"github.com/luxipha/heyGo_backend/shared/delivery"
	"github.com/luxipha/heyGo_backend/shared/monnifysettings"
	"net/mail"
	"strings"
	"time"
)

func (h *WebhookHandler) createDeliveryCheckout(c *gin.Context) {
	if !h.paymentAuthorized(c) {
		return
	}
	if h.topups.TripInitializer == nil {
		c.JSON(503, gin.H{"code": "payment_unavailable"})
		return
	}
	var b struct {
		TripID  string `json:"tripId"`
		RiderID string `json:"riderId"`
	}
	if c.ShouldBindJSON(&b) != nil || uuid.Validate(b.TripID) != nil || uuid.Validate(b.RiderID) != nil {
		c.JSON(400, gin.H{"code": "invalid_delivery_payment"})
		return
	}
	ctx := c.Request.Context()
	tx, e := h.topups.Pool.Begin(ctx)
	if e != nil {
		c.JSON(503, gin.H{"code": "payment_unavailable"})
		return
	}
	defer tx.Rollback(ctx)
	var email, stage, method string
	var amount int64
	e = tx.QueryRow(ctx, `SELECT u.email,j.stage,j.payment_method,q.fare_kobo FROM trips t JOIN users u ON u.id=t.rider_id JOIN delivery_jobs j ON j.trip_id=t.id JOIN delivery_quotes q ON q.id=j.quote_id WHERE t.id=$1::uuid AND t.rider_id=$2::uuid AND u.active AND u.email_verified FOR UPDATE OF t,j`, b.TripID, b.RiderID).Scan(&email, &stage, &method, &amount)
	if e != nil {
		c.JSON(409, gin.H{"code": "verified_email_or_delivery_required"})
		return
	}
	if _, e = mail.ParseAddress(email); e != nil {
		c.JSON(409, gin.H{"code": "verified_email_required"})
		return
	}
	if stage != "awaiting_payment" || method != "prepaid" {
		c.JSON(409, gin.H{"code": "delivery_payment_not_due"})
		return
	}
	var ref, status string
	var url, txn *string
	var lease *time.Time
	initialization := uuid.NewString()
	fresh := false
	e = tx.QueryRow(ctx, `SELECT payment_reference,status,checkout_url,transaction_reference,initialization_lease_until FROM delivery_payments WHERE trip_id=$1::uuid FOR UPDATE`, b.TripID).Scan(&ref, &status, &url, &txn, &lease)
	if errors.Is(e, pgx.ErrNoRows) {
		p, err := monnifysettings.Read(ctx, h.topups.Pool, 0)
		if err != nil || !p.Enabled || !p.TripPaymentsEnabled || !p.Configured() {
			c.JSON(409, gin.H{"code": "delivery_collection_disabled"})
			return
		}
		ref = "heygo-delivery-" + b.TripID
		_, e = tx.Exec(ctx, `INSERT INTO delivery_payments(trip_id,payment_reference,amount_kobo,monnify_config_version,initialization_token,initialization_lease_until)VALUES($1::uuid,$2,$3,$4,$5::uuid,now()+INTERVAL '1 minute')`, b.TripID, ref, amount, p.Version, initialization)
		fresh = true
	} else if e == nil {
		if status != "pending" {
			c.JSON(409, gin.H{"code": "payment_requires_review"})
			return
		}
		if url != nil && *url != "" {
			c.JSON(200, gin.H{"data": gin.H{"checkoutUrl": *url, "paymentReference": ref, "amountKobo": amount, "status": status}})
			return
		}
		if lease != nil && lease.After(time.Now()) {
			c.JSON(409, gin.H{"code": "payment_initializing"})
			return
		}
		_, e = tx.Exec(ctx, `UPDATE delivery_payments SET initialization_token=$2::uuid,initialization_lease_until=now()+INTERVAL '1 minute' WHERE trip_id=$1::uuid`, b.TripID, initialization)
	}
	if e != nil || tx.Commit(ctx) != nil {
		c.JSON(503, gin.H{"code": "payment_unavailable"})
		return
	}
	// Recovery is attempted first for an expired initialization lease. A lost
	// response must never create a second provider payment reference.
	var sessionErr error
	var session *paymenttypes.ProviderSession
	if !fresh {
		session, sessionErr = h.topups.TripInitializer.RecoverPaymentSession(ctx, ref, amount, "NGN")
	}
	if fresh {
		session, sessionErr = h.topups.TripInitializer.CreatePaymentSession(ctx, ref, amount, "NGN", map[string]string{"tripID": b.TripID, "riderID": b.RiderID, "customerEmail": email})
		if sessionErr != nil {
			session, sessionErr = h.topups.TripInitializer.RecoverPaymentSession(ctx, ref, amount, "NGN")
		}
	}
	if sessionErr != nil || session == nil || session.PaymentReference != ref || session.TransactionReference == "" || session.CheckoutURL == "" {
		c.JSON(503, gin.H{"code": "checkout_initialization_uncertain"})
		return
	}
	tag, e := h.topups.Pool.Exec(ctx, `UPDATE delivery_payments SET checkout_url=$3,transaction_reference=$4,initialization_token=NULL,initialization_lease_until=NULL,updated_at=now() WHERE trip_id=$1::uuid AND initialization_token=$2::uuid AND (transaction_reference IS NULL OR transaction_reference=$4)`, b.TripID, initialization, session.CheckoutURL, session.TransactionReference)
	if e != nil || tag.RowsAffected() != 1 {
		c.JSON(503, gin.H{"code": "checkout_persistence_uncertain"})
		return
	}
	c.JSON(200, gin.H{"data": gin.H{"checkoutUrl": session.CheckoutURL, "paymentReference": ref, "amountKobo": amount, "currency": "NGN", "status": "pending"}})
}
func (h *WebhookHandler) refreshDeliveryPayment(c *gin.Context) {
	if !h.paymentAuthorized(c) {
		return
	}
	var b struct {
		TripID  string `json:"tripId"`
		RiderID string `json:"riderId"`
	}
	if c.ShouldBindJSON(&b) != nil || uuid.Validate(b.TripID) != nil || uuid.Validate(b.RiderID) != nil {
		c.JSON(400, gin.H{"code": "invalid_delivery_payment"})
		return
	}
	var ref string
	if h.topups.Pool.QueryRow(c.Request.Context(), `SELECT p.payment_reference FROM delivery_payments p JOIN trips t ON t.id=p.trip_id WHERE t.id=$1::uuid AND t.rider_id=$2::uuid`, b.TripID, b.RiderID).Scan(&ref) != nil {
		c.JSON(404, gin.H{"code": "payment_not_found"})
		return
	}
	h.verifyDeliveryPayment(c, ref)
}
func (h *WebhookHandler) verifyDeliveryPayment(c *gin.Context, ref string) {
	if e := recoverDeliveryPaymentSession(c.Request.Context(), h.topups.Pool, h.topups.TripInitializer, ref); e != nil {
		c.JSON(503, gin.H{"code": "payment_session_recovery_pending"})
		return
	}
	v, p := verifyPersistedDeliveryPayment(c.Request.Context(), h.topups.Pool, h.topups.Verifier, ref)
	if p != nil {
		c.JSON(p.status, gin.H{"code": p.code})
		return
	}
	c.JSON(200, gin.H{"data": v})
}
func verifyPersistedDeliveryPayment(ctx context.Context, pool *pgxpool.Pool, verifier tripVerifier, ref string) (gin.H, *verificationProblem) {
	if verifier == nil {
		return nil, &verificationProblem{503, "payment_verification_unavailable"}
	}
	var id, status string
	var txn *string
	var expected int64
	if e := pool.QueryRow(ctx, `SELECT trip_id::text,status,transaction_reference,amount_kobo FROM delivery_payments WHERE payment_reference=$1`, ref).Scan(&id, &status, &txn, &expected); e != nil {
		return nil, &verificationProblem{404, "payment_not_found"}
	}
	if status == "paid" {
		return gin.H{"status": "paid", "providerVerified": true}, nil
	}
	if txn == nil {
		return nil, &verificationProblem{409, "payment_initializing"}
	}
	v, e := verifier.VerifyTransaction(ctx, *txn)
	if e != nil || v == nil {
		return nil, &verificationProblem{503, "provider_verification_unavailable"}
	}
	total, te := monnifyAmountKobo(v.TotalPayable.String())
	paid, pe := monnifyAmountKobo(v.AmountPaid.String())
	if v.PaymentReference != ref || v.TransactionReference != *txn || v.CurrencyCode != "NGN" || te != nil || total != expected {
		return nil, &verificationProblem{409, "payment_verification_mismatch"}
	}
	if strings.ToUpper(v.PaymentStatus) != "PAID" {
		switch strings.ToUpper(v.PaymentStatus) {
		case "FAILED", "CANCELLED", "EXPIRED":
			// Keep reconciliation eligible: a later verified payment must
			// still be accounted for, including after booking cancellation.
			if _, err := pool.Exec(ctx, `UPDATE delivery_payments SET status='failed',updated_at=now() WHERE trip_id=$1::uuid AND status IN('pending','failed')`, id); err != nil {
				return nil, &verificationProblem{503, "payment_unavailable"}
			}
			return gin.H{"status": "failed", "providerVerified": false}, nil
		}
		return gin.H{"status": "pending", "providerVerified": false}, nil
	}
	if pe != nil || paid != expected {
		return nil, &verificationProblem{409, "payment_amount_mismatch"}
	}
	tx, e := pool.Begin(ctx)
	if e != nil {
		return nil, &verificationProblem{503, "payment_unavailable"}
	}
	defer tx.Rollback(ctx)
	// Use the custody lock order, including for callbacks racing cancellation.
	var locked string
	if e = tx.QueryRow(ctx, `SELECT t.id::text FROM trips t JOIN delivery_jobs j ON j.trip_id=t.id WHERE t.id=$1::uuid FOR UPDATE OF t,j`, id).Scan(&locked); e != nil {
		return nil, &verificationProblem{503, "payment_unavailable"}
	}
	if _, e = tx.Exec(ctx, `UPDATE delivery_payments SET status='paid',verified_at=now(),updated_at=now() WHERE trip_id=$1::uuid AND status<>'paid'`, id); e == nil {
		e = delivery.MarkPaid(ctx, tx, id)
	}
	if e != nil || tx.Commit(ctx) != nil {
		return nil, &verificationProblem{503, "payment_posting_unavailable"}
	}
	return gin.H{"status": "paid", "providerVerified": true}, nil
}
func ReconcileDeliveryPaymentsOnce(ctx context.Context, pool *pgxpool.Pool, verifier tripVerifier) error {
	rows, e := pool.Query(ctx, `SELECT payment_reference FROM delivery_payments WHERE status IN('pending','failed') AND updated_at<now()-INTERVAL '30 seconds' ORDER BY updated_at LIMIT 20`)
	if e != nil {
		return e
	}
	refs := []string{}
	for rows.Next() {
		var ref string
		if e = rows.Scan(&ref); e != nil {
			rows.Close()
			return e
		}
		refs = append(refs, ref)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return e
	}
	for _, ref := range refs {
		if recoverer, ok := verifier.(deliverySessionRecoverer); ok {
			_ = recoverDeliveryPaymentSession(ctx, pool, recoverer, ref)
		}
		_, _ = verifyPersistedDeliveryPayment(ctx, pool, verifier, ref)
		if _, e = pool.Exec(ctx, `UPDATE delivery_payments SET updated_at=now() WHERE payment_reference=$1 AND status='pending'`, ref); e != nil {
			return e
		}
	}
	return nil
}

type deliverySessionRecoverer interface {
	RecoverPaymentSession(context.Context, string, int64, string) (*paymenttypes.ProviderSession, error)
}

func recoverDeliveryPaymentSession(ctx context.Context, pool *pgxpool.Pool, recoverer deliverySessionRecoverer, ref string) error {
	var txn *string
	var amount int64
	var status string
	if e := pool.QueryRow(ctx, `SELECT transaction_reference,amount_kobo,status FROM delivery_payments WHERE payment_reference=$1`, ref).Scan(&txn, &amount, &status); e != nil {
		return e
	}
	if txn != nil || status != "pending" {
		return nil
	}
	if recoverer == nil {
		return errors.New("session recovery unavailable")
	}
	session, e := recoverer.RecoverPaymentSession(ctx, ref, amount, "NGN")
	if e != nil {
		return e
	}
	if session == nil || session.PaymentReference != ref || session.TransactionReference == "" {
		return errors.New("session recovery mismatch")
	}
	_, e = pool.Exec(ctx, `UPDATE delivery_payments SET transaction_reference=$2,checkout_url=COALESCE(checkout_url,NULLIF($3,'')),updated_at=now() WHERE payment_reference=$1 AND status='pending' AND transaction_reference IS NULL`, ref, session.TransactionReference, session.CheckoutURL)
	return e
}
