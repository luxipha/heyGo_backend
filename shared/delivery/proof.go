package delivery

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	_ "image/jpeg"
	_ "image/png"
	"time"
)

type UploadRequest struct {
	Phase       string `json:"phase"`
	ContentType string `json:"contentType"`
	SizeBytes   int64  `json:"sizeBytes"`
}
type Upload struct {
	ID        string              `json:"id"`
	URL       string              `json:"url"`
	Headers   map[string][]string `json:"headers"`
	ExpiresAt time.Time           `json:"expiresAt"`
}

func (s *Service) ReserveUpload(ctx context.Context, actor, id string, b UploadRequest) (*Upload, error) {
	if uuid.Validate(id) != nil || (b.Phase != "pickup" && b.Phase != "delivery" && b.Phase != "return") || (b.ContentType != "image/jpeg" && b.ContentType != "image/png") || b.SizeBytes < 1 || b.SizeBytes > 8<<20 {
		return nil, fail(400, "invalid_delivery_upload")
	}
	if s.Files == nil {
		return nil, ErrUnavailable
	}
	tx, e := s.Pool.Begin(ctx)
	if e != nil {
		return nil, e
	}
	defer tx.Rollback(ctx)
	if _, e = tx.Exec(ctx, `SELECT trip_id FROM delivery_jobs WHERE trip_id=$1::uuid FOR UPDATE`, id); e != nil {
		return nil, e
	}
	var allowed bool
	e = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM trips t JOIN delivery_jobs j ON j.trip_id=t.id WHERE t.id=$1::uuid AND t.assigned_driver_id=$2::uuid AND (($3='pickup' AND t.status IN('accepted','arrived') AND j.stage='searching') OR ($3='delivery' AND j.stage='collected') OR ($3='return' AND j.stage='returning')))`, id, actor, b.Phase).Scan(&allowed)
	if e != nil {
		return nil, e
	}
	if !allowed {
		return nil, fail(409, "delivery_upload_unavailable")
	}
	// Bound reserved objects independently of whether a provider upload succeeds.
	var count int
	e = tx.QueryRow(ctx, `SELECT count(*) FROM delivery_uploads WHERE trip_id=$1::uuid AND created_at>now()-INTERVAL '1 hour'`, id).Scan(&count)
	if e != nil {
		return nil, e
	}
	if count >= 20 {
		return nil, fail(429, "delivery_upload_limit")
	}
	u := &Upload{ID: uuid.NewString(), ExpiresAt: time.Now().Add(10 * time.Minute)}
	key := "delivery/" + id + "/" + b.Phase + "/" + u.ID
	u.URL, u.Headers, e = s.Files.PresignPut(ctx, key, b.ContentType, b.SizeBytes, 10*time.Minute)
	if e != nil {
		return nil, e
	}
	_, e = tx.Exec(ctx, `INSERT INTO delivery_uploads(id,trip_id,driver_id,phase,object_key,content_type,size_bytes,expires_at)VALUES($1::uuid,$2::uuid,$3::uuid,$4,$5,$6,$7,$8)`, u.ID, id, actor, b.Phase, key, b.ContentType, b.SizeBytes, u.ExpiresAt)
	if e == nil {
		e = tx.Commit(ctx)
	}
	return u, e
}
func (s *Service) verifyUpload(ctx context.Context, actor, id, upload string) error {
	if uuid.Validate(upload) != nil {
		return fail(400, "delivery_proof_required")
	}
	if s.Files == nil {
		return ErrUnavailable
	}
	var key, ct string
	var size int64
	e := s.Pool.QueryRow(ctx, `SELECT object_key,content_type,size_bytes FROM delivery_uploads WHERE id=$1::uuid AND trip_id=$2::uuid AND driver_id=$3::uuid AND expires_at>now()`, upload, id, actor).Scan(&key, &ct, &size)
	if errors.Is(e, pgx.ErrNoRows) {
		return fail(409, "delivery_proof_unavailable")
	}
	if e != nil {
		return e
	}
	frozen, e := s.freezeImage(ctx, id, key, ct, size)
	if e != nil {
		return e
	}
	if frozen != key {
		tag, e := s.Pool.Exec(ctx, `UPDATE delivery_uploads SET object_key=$4 WHERE id=$1::uuid AND trip_id=$2::uuid AND driver_id=$3::uuid AND object_key=$5 AND consumed_at IS NULL`, upload, id, actor, frozen, key)
		if e != nil {
			return e
		}
		if tag.RowsAffected() != 1 {
			return fail(409, "delivery_proof_changed")
		}
	}

	return nil
}

// Public tracking uses a high-entropy bearer capability. It intentionally omits
// names, full addresses, telephone numbers, private files and handover codes.
func (s *Service) Track(ctx context.Context, token string) (map[string]any, error) {
	normalized, readable := normalizeTrackingToken(token)
	legacy := false
	switch len(token) {
	case 64:
		_, e := hex.DecodeString(token)
		legacy = e == nil
	case 12:
		b, e := base64.RawURLEncoding.DecodeString(token)
		legacy = e == nil && len(b) == 9
	}
	if !legacy && !readable {
		return nil, fail(404, "tracking_not_found")
	}
	var id, stage, tripstatus string
	var at time.Time
	var rev int64
	e := s.Pool.QueryRow(ctx, `SELECT j.trip_id::text,j.stage,t.status,j.pickup_at,j.version+t.version FROM delivery_jobs j JOIN trips t ON t.id=j.trip_id WHERE (($2::boolean AND (j.tracking_hash=$1 OR j.short_tracking_hash=$1)) OR ($4::boolean AND j.readable_tracking_hash=$3)) AND j.created_at>now()-INTERVAL '60 days'`, digest(token), legacy, digest(normalized), readable).Scan(&id, &stage, &tripstatus, &at, &rev)
	if errors.Is(e, pgx.ErrNoRows) {
		return nil, fail(404, "tracking_not_found")
	}
	if e != nil {
		return nil, e
	}
	if stage == "searching" && (tripstatus == "accepted" || tripstatus == "arrived") {
		stage = "assigned"
	}
	if stage == "searching" && tripstatus == "cancelled" {
		stage = "expired"
	}
	return map[string]any{"id": id, "stage": stage, "pickupAt": at, "revision": rev}, nil
}
func (s *Service) RequestCode(ctx context.Context, actor, id, phase string) error {
	if uuid.Validate(id) != nil || (phase != "pickup" && phase != "delivery" && phase != "return") {
		return fail(400, "invalid_delivery_code_request")
	}
	if s.SMS == nil {
		return fail(503, "delivery_sms_unavailable")
	}
	tx, e := s.Pool.Begin(ctx)
	if e != nil {
		return e
	}
	defer tx.Rollback(ctx)
	var owner, recipientPhone, senderPhone, stage, tripstatus string
	var actorPhone *string
	var secret []byte
	e = tx.QueryRow(ctx, `SELECT t.rider_id::text,q.draft->>'recipientPhone',q.draft->>'senderPhone',j.stage,t.status,j.`+phase+`_secret,(SELECT phone_e164 FROM users WHERE id=$2::uuid AND phone_verified_at IS NOT NULL) FROM trips t JOIN delivery_jobs j ON j.trip_id=t.id JOIN delivery_quotes q ON q.id=j.quote_id WHERE t.id=$1::uuid FOR UPDATE OF j`, id, actor).Scan(&owner, &recipientPhone, &senderPhone, &stage, &tripstatus, &secret, &actorPhone)
	if errors.Is(e, pgx.ErrNoRows) {
		return fail(404, "delivery_not_found")
	}
	if e != nil {
		return e
	}
	phone := senderPhone
	allowed := actor == owner && phase == "pickup" && stage == "searching" && (tripstatus == "accepted" || tripstatus == "arrived")
	if phase == "delivery" {
		phone = recipientPhone
		allowed = actorPhone != nil && *actorPhone == phone && stage == "collected"
	}
	if phase == "return" {
		allowed = actor == owner && stage == "returning"
	}
	if !allowed {
		return fail(404, "delivery_code_unavailable")
	}
	if _, e = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, phone); e != nil {
		return e
	}
	var count int
	var cooling bool
	e = tx.QueryRow(ctx, `SELECT count(*),COALESCE(max(created_at)>now()-INTERVAL '60 seconds',false) FROM delivery_code_requests WHERE phone=$1 AND created_at>now()-INTERVAL '15 minutes'`, phone).Scan(&count, &cooling)
	if e != nil {
		return e
	}
	if count >= 5 || cooling {
		return fail(429, "delivery_code_rate_limited")
	}
	request := uuid.NewString()
	_, e = tx.Exec(ctx, `INSERT INTO delivery_code_requests(id,trip_id,phone,phase)VALUES($1::uuid,$2::uuid,$3,$4)`, request, id, phone, phase)
	if e != nil {
		return e
	}
	if e = tx.Commit(ctx); e != nil {
		return e
	}
	code, e := open(s.Key, id, phase, secret)
	if e != nil {
		return e
	}
	if e = s.SMS.SendOTP(ctx, phone, code); e != nil {
		return fail(503, "delivery_sms_unavailable")
	}
	_, e = s.Pool.Exec(ctx, `UPDATE delivery_code_requests SET provider_accepted=true WHERE id=$1::uuid`, request)
	return e
}

func (s *Service) ResetCode(ctx context.Context, actor, id, phase, request string, revision int64) error {
	if uuid.Validate(id) != nil || uuid.Validate(request) != nil || revision < 1 || (phase != "pickup" && phase != "delivery" && phase != "return") {
		return fail(400, "invalid_delivery_code_request")
	}
	tx, e := s.Pool.Begin(ctx)
	if e != nil {
		return e
	}
	defer tx.Rollback(ctx)
	var allowed bool
	var rev int64
	e = tx.QueryRow(ctx, `SELECT t.version+j.version,CASE WHEN $3='delivery' THEN j.stage='collected' AND EXISTS(SELECT 1 FROM users u WHERE u.id=$2::uuid AND u.active AND u.phone_verified_at IS NOT NULL AND u.phone_e164=q.draft->>'recipientPhone') WHEN $3='pickup' THEN t.rider_id=$2::uuid AND j.stage='searching' AND t.status IN('accepted','arrived') ELSE t.rider_id=$2::uuid AND j.stage='returning' END FROM trips t JOIN delivery_jobs j ON j.trip_id=t.id JOIN delivery_quotes q ON q.id=j.quote_id WHERE t.id=$1::uuid FOR UPDATE OF t,j`, id, actor, phase).Scan(&rev, &allowed)
	if errors.Is(e, pgx.ErrNoRows) || e == nil && !allowed {
		return fail(404, "delivery_code_unavailable")
	}
	if e != nil {
		return e
	}
	var done bool
	if e = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM delivery_actions WHERE trip_id=$1::uuid AND request_id=$2::uuid AND actor_id=$3::uuid AND action=$4)`, id, request, actor, "reset_"+phase).Scan(&done); e != nil {
		return e
	}
	if done {
		return nil
	}
	if rev != revision {
		return fail(409, "delivery_changed")
	}
	var previousSecret []byte
	if e = tx.QueryRow(ctx, `SELECT `+phase+`_secret FROM delivery_jobs WHERE trip_id=$1::uuid`, id).Scan(&previousSecret); e != nil {
		return e
	}
	previous, e := open(s.Key, id, phase, previousSecret)
	if e != nil {
		return e
	}
	code, e := randomCode()
	if e != nil {
		return e
	}
	for code == previous {
		code, e = randomCode()
		if e != nil {
			return e
		}
	}
	secret, e := seal(s.Key, id, phase, code)
	if e != nil {
		return e
	}
	if _, e = tx.Exec(ctx, `UPDATE delivery_jobs SET `+phase+`_secret=$2,`+phase+`_attempts=0,version=version+1,updated_at=now() WHERE trip_id=$1::uuid`, id, secret); e != nil {
		return e
	}
	if _, e = tx.Exec(ctx, `INSERT INTO delivery_actions(trip_id,request_id,actor_id,action,request_hash,revision)VALUES($1::uuid,$2::uuid,$3::uuid,$4,$5,$6)`, id, request, actor, "reset_"+phase, digest(map[string]any{"phase": phase, "revision": revision}), rev); e != nil {
		return e
	}
	if e = event(ctx, tx, id, "code_reset"); e != nil {
		return e
	}
	return tx.Commit(ctx)
}
