package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/luxipha/heyGo_backend/services/payment-service/service"
	"github.com/luxipha/heyGo_backend/services/payment-service/types"
	shareddb "github.com/luxipha/heyGo_backend/shared/db"
	"github.com/luxipha/heyGo_backend/shared/delivery"
	"github.com/luxipha/heyGo_backend/shared/geo"
	"github.com/luxipha/heyGo_backend/shared/monnifysettings"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

type deliveryProvider struct {
	ref, txn, currency, status string
	amount, total              int64
	calls, refundCalls         int
	refundStatus               string
	uncertain                  bool
}

func (p *deliveryProvider) CreatePaymentSession(_ context.Context, ref string, amount int64, _ string, _ map[string]string) (*types.ProviderSession, error) {
	p.calls++
	p.ref = ref
	p.txn = "MNFY-" + ref
	p.amount = amount
	p.total = amount
	v := &types.ProviderSession{PaymentReference: ref, TransactionReference: p.txn, CheckoutURL: "https://sandbox.sdk.monnify.com/delivery-test"}
	return v, nil
}
func (p *deliveryProvider) RecoverPaymentSession(context.Context, string, int64, string) (*types.ProviderSession, error) {
	if p.ref == "" {
		return nil, fmt.Errorf("not found")
	}
	return &types.ProviderSession{PaymentReference: p.ref, TransactionReference: p.txn, CheckoutURL: "https://sandbox.sdk.monnify.com/delivery-test"}, nil
}
func (p *deliveryProvider) VerifyTransaction(context.Context, string) (*service.VerifiedTransaction, error) {
	money := func(v int64) json.Number { return json.Number(fmt.Sprintf("%d.%02d", v/100, v%100)) }
	// Exercise the reported sandbox currency key through the shared decoder.
	raw, err := json.Marshal(map[string]any{"paymentReference": p.ref,
		"transactionReference": p.txn, "paymentStatus": p.status,
		"currency": p.currency, "amountPaid": money(p.amount), "totalPayable": money(p.total)})
	if err != nil {
		return nil, err
	}
	var result service.VerifiedTransaction
	if err = json.Unmarshal(raw, &result); err != nil {
		return nil, err
	}
	return &result, nil
}
func (p *deliveryProvider) InitiateRefund(_ context.Context, txn, ref string, amount int64, reason, account, bank string) (*service.RefundResult, error) {
	p.refundCalls++
	if p.uncertain {
		return nil, fmt.Errorf("response lost")
	}
	return &service.RefundResult{RefundReference: ref, TransactionReference: txn, RefundAmount: json.Number(fmt.Sprintf("%d.%02d", amount/100, amount%100)), RefundStatus: p.refundStatus}, nil
}
func (p *deliveryProvider) RefundStatus(_ context.Context, ref string) (*service.RefundResult, error) {
	return &service.RefundResult{RefundReference: ref, TransactionReference: p.txn, RefundAmount: json.Number(fmt.Sprintf("%d.%02d", p.total/100, p.total%100)), RefundStatus: p.refundStatus}, nil
}

type deliveryTestRoute struct{}

func (deliveryTestRoute) Route(_ context.Context, a, b geo.Coordinate) (*geo.RouteResponse, error) {
	return &geo.RouteResponse{Routes: []geo.Route{{Distance: 1000, Duration: 300, Geometry: geo.Geometry{Coordinates: [][]float64{{a.Longitude, a.Latitude}, {b.Longitude, b.Latitude}}}}}}, nil
}
func TestDeliveryPrepaymentLateCallbackAndRefundRecovery(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("isolated TEST_DATABASE_URL required")
	}
	ctx := context.Background()
	pool, e := pgxpool.New(ctx, dsn)
	if e != nil {
		t.Fatal(e)
	}
	defer pool.Close()
	if e = shareddb.Migrate(ctx, pool); e != nil {
		t.Fatal(e)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, e = pool.Exec(ctx, q, args...); e != nil {
			t.Fatal(e)
		}
	}
	owner, admin, approver := uuid.NewString(), uuid.NewString(), uuid.NewString()
	market := "DELIVERY_PAY_" + uuid.NewString()
	exec(`INSERT INTO users(id,roles,phone_e164,phone_verified_at,email,email_verified)VALUES($1::uuid,ARRAY['rider'],$2,now(),$3,true)`, owner, fmt.Sprintf("+2348%09d", time.Now().UnixNano()%1000000000), owner+"@example.test")
	exec(`INSERT INTO rider_profiles(rider_id,display_name)VALUES($1::uuid,'Test Rider')`, owner)
	for _, id := range []string{admin, approver} {
		exec(`INSERT INTO admin_users(id,username,password_hash)VALUES($1::uuid,$1,'test')`, id)
	}
	exec(`INSERT INTO trip_geofences(id,kind,code,name,version,boundary,status,effective_from,created_by,approved_by,approved_at)VALUES($1::uuid,'market',$2,$2,1,ST_GeomFromText('MULTIPOLYGON(((126 17,127 17,127 18,126 18,126 17)))',4326),'approved',now()-INTERVAL '1 day',$3::uuid,$4::uuid,now())`, uuid.NewString(), market, admin, approver)
	defer pool.Exec(ctx, `UPDATE trip_geofences SET effective_until=now() WHERE code=$1 AND effective_until IS NULL`, market)
	exec(`INSERT INTO service_commission_policies(id,service,market_code,enabled,commission_bps,cancellation_before_pickup_bps,return_fare_bps,reason,created_by)VALUES($1::uuid,'logistics.express',$2,true,0,0,2500,'Synthetic payment policy',$3::uuid)`, uuid.NewString(), market, admin)
	exec(`INSERT INTO delivery_rate_policies(market_code,service,size,enabled,base_kobo,per_km_kobo,max_weight_grams,max_distance_meters,minimum_advance_hours,commission_bps,return_earning_bps,payment_methods,created_by,reason)VALUES($1,'express','small',true,300000,0,10000,100000,72,0,2500,ARRAY['prepaid'],$2::uuid,'Synthetic test')`, market, admin)
	key := bytes.Repeat([]byte{15}, 32)
	seal := func(v, purpose string) []byte {
		b, e := monnifysettings.Seal(key, v, purpose)
		if e != nil {
			t.Fatal(e)
		}
		return b
	}
	exec(`INSERT INTO admin_monnify_settings(enabled,trip_payments_enabled,environment,api_key_ciphertext,secret_key_ciphertext,contract_code_ciphertext)VALUES(true,true,'sandbox',$1,$2,$3)`, seal("delivery-api", "api-key"), seal("delivery-secret", "secret-key"), seal("delivery-contract", "contract-code"))
	domain := &delivery.Service{Pool: pool, Routes: deliveryTestRoute{}, Key: key}
	draft := delivery.Draft{Pickup: delivery.Place{Coordinate: geo.Coordinate{Latitude: 17.5, Longitude: 126.5}, Address: "Pickup"}, Dropoff: delivery.Place{Coordinate: geo.Coordinate{Latitude: 17.51, Longitude: 126.51}, Address: "Dropoff"}, SenderName: "Sender", SenderPhone: "08031234567", RecipientName: "Recipient", RecipientPhone: "08039876543", Size: "small", WeightGrams: 1000, Contents: "Books", Service: "express", PaymentMethod: "prepaid", Permitted: true}
	quote, e := domain.Quote(ctx, owner, draft)
	if e != nil {
		t.Fatal(e)
	}
	id, e := domain.Book(ctx, owner, quote.ID)
	if e != nil {
		t.Fatal(e)
	}
	provider := &deliveryProvider{currency: "NGN", status: "PENDING", refundStatus: "PROCESSING"}
	router := NewHTTPHandlerWithTopups("test", nil, nil, &OperatingTopupHandler{Pool: pool, InternalToken: "delivery-internal", TripInitializer: provider, Verifier: provider, RefundExecutor: provider, MonnifyBaseURL: "https://sandbox.monnify.com"})
	call := func(path, body, token string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Internal-Service-Token", token)
		router.ServeHTTP(w, r)
		return w
	}
	body := fmt.Sprintf(`{"tripId":%q,"riderId":%q}`, id, owner)
	if w := call("/internal/delivery-payments/checkout", body, ""); w.Code != 401 {
		t.Fatal(w.Code, w.Body.String())
	}
	for i := 0; i < 2; i++ {
		if w := call("/internal/delivery-payments/checkout", body, "delivery-internal"); w.Code != 200 {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	if provider.calls != 1 {
		t.Fatal("checkout duplicated", provider.calls)
	}
	pinned := &service.ConfiguredMonnify{Pool: pool, Key: key}
	cfg, e := pinned.Config(ctx, provider.ref)
	if e != nil || cfg.APIKey != "delivery-api" {
		t.Fatal("credential pin", e)
	}
	// A forged PAID notification cannot dispatch while provider says pending.
	event := fmt.Sprintf(`{"eventType":"SUCCESSFUL_TRANSACTION","eventData":{"paymentReference":%q,"transactionReference":%q,"paymentStatus":"PAID"}}`, provider.ref, provider.txn)
	if w := call("/webhooks/moniepoint", event, ""); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	snap, e := domain.Get(ctx, owner, id)
	if e != nil || snap.Stage != "awaiting_payment" || snap.ProviderVerified {
		t.Fatalf("unverified dispatch %+v %v", snap, e)
	}
	// A provider session created before a process crash can be recovered even
	// when the transaction reference was not committed locally.
	exec(`UPDATE delivery_payments SET transaction_reference=NULL WHERE trip_id=$1::uuid`, id)
	if e = recoverDeliveryPaymentSession(ctx, pool, provider, provider.ref); e != nil {
		t.Fatal(e)
	}
	provider.status = "FAILED"
	if w := call("/internal/delivery-payments/refresh", body, "delivery-internal"); w.Code != 200 || !strings.Contains(w.Body.String(), `"status":"failed"`) {
		t.Fatal("failed payment was not disclosed", w.Code, w.Body.String())
	}
	if w := call("/internal/delivery-payments/checkout", body, "delivery-internal"); w.Code != 409 {
		t.Fatal("failed checkout was reopened", w.Code, w.Body.String())
	}
	provider.status = "PAID"
	provider.currency = "USD"
	if _, problem := verifyPersistedDeliveryPayment(ctx, pool, provider, provider.ref); problem == nil {
		t.Fatal("wrong currency accepted")
	}
	provider.currency = "NGN"
	provider.amount--
	if _, problem := verifyPersistedDeliveryPayment(ctx, pool, provider, provider.ref); problem == nil {
		t.Fatal("underpayment accepted")
	}
	provider.amount++
	// Cancellation wins; a later independently verified payment refunds rather
	// than reopening dispatch. Multiple callbacks must reserve one refund only.
	if e = domain.Act(ctx, owner, id, delivery.Action{RequestID: uuid.NewString(), ExpectedRevision: snap.Revision, Action: "cancel"}); e != nil {
		t.Fatal(e)
	}
	for i := 0; i < 2; i++ {
		if _, problem := verifyPersistedDeliveryPayment(ctx, pool, provider, provider.ref); problem != nil {
			t.Fatal(problem)
		}
	}
	snap, e = domain.Get(ctx, owner, id)
	if e != nil || snap.Stage != "cancelled" || snap.RefundStatus == nil || *snap.RefundStatus != "pending" {
		t.Fatalf("late payment %+v %v", snap, e)
	}
	if e = domain.SaveRefundDestination(ctx, owner, id, "0123456789", "058", "Synthetic account"); e != nil {
		t.Fatal(e)
	}
	provider.uncertain = true
	if e = reconcileDeliveryRefund(ctx, pool, provider, key, id); e != nil {
		t.Fatal(e)
	}
	exec(`UPDATE delivery_refunds SET execution_lease_until=now()-INTERVAL '1 second' WHERE trip_id=$1::uuid`, id)
	provider.refundStatus = "COMPLETED"
	if e = reconcileDeliveryRefund(ctx, pool, provider, key, id); e != nil {
		t.Fatal(e)
	}
	if provider.refundCalls != 1 {
		t.Fatal("uncertain refund retried money movement")
	}
	var state string
	if e = pool.QueryRow(ctx, `SELECT status FROM delivery_refunds WHERE trip_id=$1::uuid`, id).Scan(&state); e != nil || state != "completed" {
		t.Fatalf("refund %s %v", state, e)
	}
}
