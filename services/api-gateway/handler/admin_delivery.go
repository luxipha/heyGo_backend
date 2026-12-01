package handler

import (
	"encoding/json"
	"errors"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/luxipha/heyGo_backend/shared/delivery"
	"strings"
	"time"
)

func (a *adminAPI) deliveryPolicies(c *gin.Context) {
	rows, e := a.pool.Query(c.Request.Context(), `SELECT DISTINCT ON(market_code,service,size) version,market_code,service,size,enabled,base_kobo,per_km_kobo,max_weight_grams,max_distance_meters,minimum_advance_hours,commission_bps,return_earning_bps,payment_methods,reason FROM delivery_rate_policies ORDER BY market_code,service,size,version DESC`)
	if e != nil {
		deliveryResult(c, nil, e)
		return
	}
	defer rows.Close()
	items := []delivery.Policy{}
	for rows.Next() {
		var p delivery.Policy
		if e = rows.Scan(&p.Version, &p.MarketCode, &p.Service, &p.Size, &p.Enabled, &p.BaseKobo, &p.PerKmKobo, &p.MaxWeightGrams, &p.MaxDistanceMeters, &p.MinimumAdvanceHours, &p.CommissionBPS, &p.ReturnEarningBPS, &p.PaymentMethods, &p.Reason); e != nil {
			deliveryResult(c, nil, e)
			return
		}
		items = append(items, p)
	}
	deliveryResult(c, items, rows.Err())
}
func (a *adminAPI) saveDeliveryPolicy(c *gin.Context) {
	var p delivery.Policy
	if !deliveryBody(c, &p) {
		return
	}
	if e := p.Validate(); e != nil {
		deliveryResult(c, nil, e)
		return
	}
	ctx := c.Request.Context()
	tx, e := a.pool.Begin(ctx)
	if e != nil {
		deliveryResult(c, nil, e)
		return
	}
	defer tx.Rollback(ctx)
	if _, e = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "delivery-policy:"+p.MarketCode+":"+p.Service+":"+p.Size); e != nil {
		deliveryResult(c, nil, e)
		return
	}
	var current int64
	e = tx.QueryRow(ctx, `SELECT version FROM delivery_rate_policies WHERE market_code=$1 AND service=$2 AND size=$3 ORDER BY version DESC LIMIT 1`, p.MarketCode, p.Service, p.Size).Scan(&current)
	if e != nil && !errors.Is(e, pgx.ErrNoRows) {
		deliveryResult(c, nil, e)
		return
	}
	if current != p.Version {
		driverError(c, 409, "delivery_policy_changed", "Refresh before saving the policy.")
		return
	}
	var valid bool
	if e = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM trip_geofences WHERE kind='market' AND status='approved' AND code=$1 AND effective_from<=now() AND (effective_until IS NULL OR effective_until>now()))`, p.MarketCode).Scan(&valid); e != nil {
		deliveryResult(c, nil, e)
		return
	}
	if p.Enabled && !valid {
		driverError(c, 409, "delivery_market_unavailable", "An approved local market is required.")
		return
	}
	e = tx.QueryRow(ctx, `INSERT INTO delivery_rate_policies(market_code,service,size,enabled,base_kobo,per_km_kobo,max_weight_grams,max_distance_meters,minimum_advance_hours,commission_bps,return_earning_bps,payment_methods,reason,created_by)VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14::uuid)RETURNING version`, p.MarketCode, p.Service, p.Size, p.Enabled, p.BaseKobo, p.PerKmKobo, p.MaxWeightGrams, p.MaxDistanceMeters, p.MinimumAdvanceHours, p.CommissionBPS, p.ReturnEarningBPS, p.PaymentMethods, p.Reason, currentAdmin(c).ID).Scan(&p.Version)
	if e == nil {
		e = adminAudit(c, tx, "delivery.policy", "", gin.H{"version": p.Version, "market": p.MarketCode, "reason": p.Reason})
	}
	if e == nil {
		e = tx.Commit(ctx)
	}
	deliveryResult(c, p, e)
}
func (a *adminAPI) listDeliveries(c *gin.Context) {
	rows, e := a.pool.Query(c.Request.Context(), `SELECT t.id::text,j.stage,t.status,j.version+t.version,q.fare_kobo,j.payment_method,COALESCE(p.status,'not_started'),r.status,j.created_at FROM delivery_jobs j JOIN trips t ON t.id=j.trip_id JOIN delivery_quotes q ON q.id=j.quote_id LEFT JOIN delivery_payments p ON p.trip_id=t.id LEFT JOIN delivery_refunds r ON r.trip_id=t.id ORDER BY j.created_at DESC LIMIT 100`)
	if e != nil {
		deliveryResult(c, nil, e)
		return
	}
	defer rows.Close()
	items := []gin.H{}
	for rows.Next() {
		var id, stage, status, method, payment string
		var refund *string
		var rev, fare int64
		var at time.Time
		if e = rows.Scan(&id, &stage, &status, &rev, &fare, &method, &payment, &refund, &at); e != nil {
			deliveryResult(c, nil, e)
			return
		}
		items = append(items, gin.H{"id": id, "stage": stage, "tripStatus": status, "revision": rev, "fareKobo": fare, "paymentMethod": method, "paymentStatus": payment, "refundStatus": refund, "createdAt": at})
	}
	deliveryResult(c, items, rows.Err())
}
func (a *adminAPI) deliveryDetail(c *gin.Context) {
	id := c.Param("deliveryID")
	if uuid.Validate(id) != nil {
		driverError(c, 400, "invalid_delivery_id", "Supply a delivery ID.")
		return
	}
	var data []byte
	e := a.pool.QueryRow(c.Request.Context(), `SELECT jsonb_build_object('id',j.trip_id,'stage',j.stage,'tripStatus',t.status,'revision',j.version+t.version,'pickupAt',j.pickup_at,'driverId',t.assigned_driver_id,'claimedDriverId',j.claimed_driver_id,'fareKobo',q.fare_kobo,'pickup',q.draft->'pickup','dropoff',q.draft->'dropoff','senderName',q.draft->>'senderName','recipientName',q.draft->>'recipientName','package',jsonb_build_object('size',q.draft->>'size','contents',q.draft->>'contents','weightGrams',q.draft->'weightGrams','fragile',q.draft->'fragile','instructions',q.draft->>'instructions','declaredValueKobo',q.draft->'declaredValueKobo','photoId',q.draft->>'photoId'),'contacts',CASE WHEN $2::boolean THEN jsonb_build_object('senderPhone',q.draft->>'senderPhone','recipientPhone',q.draft->>'recipientPhone') ELSE NULL END,'paymentMethod',j.payment_method,'paymentStatus',p.status,'providerVerified',p.verified_at IS NOT NULL,'refundStatus',r.status,'refundAmountKobo',r.amount_kobo,'issues',COALESCE((SELECT jsonb_agg(jsonb_build_object('id',i.id,'reason',i.reason,'status',i.status,'resolution',i.resolution,'createdAt',i.created_at))FROM delivery_issues i WHERE i.trip_id=j.trip_id),'[]'::jsonb),'proofs',COALESCE((SELECT jsonb_agg(jsonb_build_object('id',u.id,'phase',u.phase,'recordedAt',u.consumed_at))FROM delivery_uploads u WHERE u.trip_id=j.trip_id AND u.consumed_at IS NOT NULL),'[]'::jsonb),'history',COALESCE((SELECT jsonb_agg(jsonb_build_object('action',h.action,'actorId',h.actor_id,'revision',h.revision,'createdAt',h.created_at))FROM delivery_actions h WHERE h.trip_id=j.trip_id),'[]'::jsonb)) FROM delivery_jobs j JOIN trips t ON t.id=j.trip_id JOIN delivery_quotes q ON q.id=j.quote_id LEFT JOIN delivery_payments p ON p.trip_id=j.trip_id LEFT JOIN delivery_refunds r ON r.trip_id=j.trip_id WHERE j.trip_id=$1::uuid`, id, adminHasPermission(c, permissionSupportContact)).Scan(&data)
	if errors.Is(e, pgx.ErrNoRows) {
		driverError(c, 404, "delivery_not_found", "Delivery was not found.")
		return
	}
	deliveryResult(c, json.RawMessage(data), e)
}
func (a *adminAPI) resolveDeliveryIssue(c *gin.Context) {
	id, issue := c.Param("deliveryID"), c.Param("issueID")
	var b struct {
		Resolution string `json:"resolution"`
	}
	if !deliveryBody(c, &b) {
		return
	}
	if uuid.Validate(id) != nil || uuid.Validate(issue) != nil || len(strings.TrimSpace(b.Resolution)) < 3 || len(b.Resolution) > 1000 {
		driverError(c, 400, "invalid_issue_resolution", "Supply an issue and resolution.")
		return
	}
	tx, e := a.pool.Begin(c.Request.Context())
	if e != nil {
		deliveryResult(c, nil, e)
		return
	}
	defer tx.Rollback(c.Request.Context())
	tag, e := tx.Exec(c.Request.Context(), `UPDATE delivery_issues SET status='resolved',resolution=$3,resolved_by=$4::uuid,resolved_at=now() WHERE trip_id=$1::uuid AND id=$2::uuid AND status='open'`, id, issue, b.Resolution, currentAdmin(c).ID)
	if e == nil && tag.RowsAffected() != 1 {
		driverError(c, 409, "delivery_issue_changed", "Refresh this issue.")
		return
	}
	if e == nil {
		e = adminAudit(c, tx, "delivery.issue.resolved", id, gin.H{"issueId": issue, "resolution": b.Resolution})
	}
	if e == nil {
		e = tx.Commit(c.Request.Context())
	}
	deliveryResult(c, gin.H{"resolved": e == nil}, e)
}
func (a *adminAPI) deliveryProof(c *gin.Context) {
	id, upload := c.Param("deliveryID"), c.Param("uploadID")
	if uuid.Validate(id) != nil || uuid.Validate(upload) != nil {
		driverError(c, 400, "invalid_delivery_proof", "Supply a proof ID.")
		return
	}
	if a.files == nil {
		deliveryResult(c, nil, delivery.ErrUnavailable)
		return
	}
	var key string
	e := a.pool.QueryRow(c.Request.Context(), `SELECT object_key FROM delivery_uploads WHERE trip_id=$1::uuid AND id=$2::uuid AND consumed_at IS NOT NULL`, id, upload).Scan(&key)
	if errors.Is(e, pgx.ErrNoRows) {
		driverError(c, 404, "delivery_proof_not_found", "Proof was not found.")
		return
	}
	if e != nil {
		deliveryResult(c, nil, e)
		return
	}
	url, e := a.files.PresignGet(c.Request.Context(), key, 2*time.Minute)
	deliveryResult(c, gin.H{"url": url, "expiresAt": time.Now().Add(2 * time.Minute)}, e)
}
func (a *adminAPI) saveDeliverySMS(c *gin.Context) {
	var b struct {
		TemplateCode string `json:"templateCode"`
	}
	if !deliveryBody(c, &b) {
		return
	}
	if len(strings.TrimSpace(b.TemplateCode)) < 1 || len(b.TemplateCode) > 100 {
		driverError(c, 400, "invalid_delivery_sms_template", "Supply a provider-approved delivery code template.")
		return
	}
	tx, e := a.pool.Begin(c.Request.Context())
	if e != nil {
		deliveryResult(c, nil, e)
		return
	}
	defer tx.Rollback(c.Request.Context())
	_, e = tx.Exec(c.Request.Context(), `INSERT INTO delivery_sms_settings(id,template_code,updated_by)VALUES(1,$1,$2::uuid)ON CONFLICT(id)DO UPDATE SET template_code=EXCLUDED.template_code,updated_by=EXCLUDED.updated_by,updated_at=now()`, b.TemplateCode, currentAdmin(c).ID)
	if e == nil {
		e = adminAudit(c, tx, "delivery.sms_template", "", gin.H{"templateCode": b.TemplateCode})
	}
	if e == nil {
		e = tx.Commit(c.Request.Context())
	}
	deliveryResult(c, gin.H{"saved": e == nil}, e)
}

func (a *adminAPI) requestDeliveryRefund(c *gin.Context) {
	id := c.Param("deliveryID")
	var b struct {
		AmountKobo int64  `json:"amountKobo"`
		Reason     string `json:"reason"`
	}
	if !deliveryBody(c, &b) {
		return
	}
	if uuid.Validate(id) != nil || b.AmountKobo < 1 || len(strings.TrimSpace(b.Reason)) < 3 || len(b.Reason) > 500 {
		driverError(c, 400, "invalid_delivery_refund", "Supply an amount and reason.")
		return
	}
	ctx := c.Request.Context()
	tx, e := a.pool.Begin(ctx)
	if e != nil {
		deliveryResult(c, nil, e)
		return
	}
	defer tx.Rollback(ctx)
	var paid int64
	var stage string
	e = tx.QueryRow(ctx, `SELECT p.amount_kobo,j.stage FROM trips t JOIN delivery_jobs j ON j.trip_id=t.id JOIN delivery_payments p ON p.trip_id=t.id AND p.status='paid' AND p.verified_at IS NOT NULL WHERE t.id=$1::uuid FOR UPDATE OF t,j,p`, id).Scan(&paid, &stage)
	if e != nil {
		driverError(c, 409, "delivery_paid_refund_unavailable", "A verified prepaid delivery is required.")
		return
	}
	if b.AmountKobo > paid || (stage != "delivered" && stage != "returned" && stage != "cancelled" && stage != "expired") {
		driverError(c, 409, "delivery_refund_unavailable", "Resolve custody before refunding a delivery.")
		return
	}
	var previous int64
	e = tx.QueryRow(ctx, `SELECT amount_kobo FROM delivery_refunds WHERE trip_id=$1::uuid`, id).Scan(&previous)
	if e == nil {
		if previous != b.AmountKobo {
			driverError(c, 409, "delivery_refund_already_reserved", "Review the existing refund.")
			return
		}
		deliveryResult(c, gin.H{"reserved": true}, nil)
		return
	}
	if !errors.Is(e, pgx.ErrNoRows) {
		deliveryResult(c, nil, e)
		return
	}
	_, e = tx.Exec(ctx, `INSERT INTO delivery_refunds(trip_id,refund_reference,amount_kobo,reason,requested_by)VALUES($1::uuid,$2,$3,$4,$5::uuid)`, id, "HGDR-"+strings.ReplaceAll(id, "-", ""), b.AmountKobo, b.Reason, currentAdmin(c).ID)
	if e == nil {
		e = adminAudit(c, tx, "delivery.refund.requested", id, gin.H{"amountKobo": b.AmountKobo, "reason": b.Reason, "driverEarningsReversed": false})
	}
	if e == nil {
		e = tx.Commit(ctx)
	}
	deliveryResult(c, gin.H{"reserved": e == nil, "destinationRequired": true}, e)
}

func (a *adminAPI) deliverySMS(c *gin.Context) {
	var template string
	e := a.pool.QueryRow(c.Request.Context(), `SELECT template_code FROM delivery_sms_settings WHERE id=1`).Scan(&template)
	if errors.Is(e, pgx.ErrNoRows) {
		e = nil
	}
	deliveryResult(c, gin.H{"templateCode": template, "configured": template != ""}, e)
}
func (a *adminAPI) deliveryPackagePhoto(c *gin.Context) {
	id := c.Param("deliveryID")
	if uuid.Validate(id) != nil {
		driverError(c, 400, "invalid_delivery_id", "Supply a delivery ID.")
		return
	}
	if a.files == nil {
		deliveryResult(c, nil, delivery.ErrUnavailable)
		return
	}
	var key string
	e := a.pool.QueryRow(c.Request.Context(), `SELECT u.object_key FROM delivery_jobs j JOIN trips t ON t.id=j.trip_id JOIN delivery_quotes q ON q.id=j.quote_id JOIN delivery_package_uploads u ON u.id::text=q.draft->>'photoId' AND u.owner_id=t.rider_id AND u.verified_at IS NOT NULL WHERE j.trip_id=$1::uuid`, id).Scan(&key)
	if errors.Is(e, pgx.ErrNoRows) {
		driverError(c, 404, "package_photo_not_found", "Package photo was not found.")
		return
	}
	if e != nil {
		deliveryResult(c, nil, e)
		return
	}
	url, e := a.files.PresignGet(c.Request.Context(), key, 2*time.Minute)
	deliveryResult(c, gin.H{"url": url, "expiresAt": time.Now().Add(2 * time.Minute)}, e)
}
