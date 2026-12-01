package delivery

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"strings"
	"time"
)

// Recipient access requires the account's current verified phone. Tracking
// tokens alone cannot reveal private destination instructions or issue codes.
func (s *Service) Recipient(ctx context.Context, actor, id string) (map[string]any, error) {
	if uuid.Validate(id) != nil {
		return nil, fail(400, "invalid_delivery_id")
	}
	var raw []byte
	e := s.Pool.QueryRow(ctx, `SELECT jsonb_build_object('id',t.id,'stage',CASE WHEN j.stage='searching' AND t.status IN('accepted','arrived') THEN 'assigned' WHEN j.stage='searching' AND t.status='cancelled' THEN 'expired' ELSE j.stage END,'revision',t.version+j.version,'pickupAt',j.pickup_at,'dropoff',q.draft->'dropoff','size',q.draft->>'size','instructions',q.draft->>'instructions','partnerName',d.name,'plate',d.car_plate,'paymentMethod',j.payment_method,'collectKobo',CASE WHEN j.payment_method='prepaid' THEN 0 ELSE q.fare_kobo END) FROM trips t JOIN delivery_jobs j ON j.trip_id=t.id JOIN delivery_quotes q ON q.id=j.quote_id JOIN users u ON u.id=$2::uuid AND u.active AND u.phone_verified_at IS NOT NULL AND u.phone_e164=q.draft->>'recipientPhone' LEFT JOIN drivers d ON d.id=t.assigned_driver_id WHERE t.id=$1::uuid`, id, actor).Scan(&raw)
	if errors.Is(e, pgx.ErrNoRows) {
		return nil, fail(404, "delivery_not_found")
	}
	if e != nil {
		return nil, e
	}
	var out map[string]any
	e = json.Unmarshal(raw, &out)
	return out, e
}

type RecipientRequest struct {
	RequestID string `json:"requestId"`
	Kind      string `json:"kind"`
	Details   string `json:"details"`
}

func (s *Service) RecipientRequest(ctx context.Context, actor, id string, b RecipientRequest) error {
	if uuid.Validate(b.RequestID) != nil || (b.Kind != "instructions" && b.Kind != "alternative_receiver" && b.Kind != "reschedule" && b.Kind != "problem") || len(strings.TrimSpace(b.Details)) < 3 || len(b.Details) > 800 {
		return fail(400, "invalid_recipient_request")
	}
	if _, e := s.Recipient(ctx, actor, id); e != nil {
		return e
	}
	reason := b.Kind + ": " + b.Details
	// A request records a support task; it cannot silently move custody, change
	// the authorized recipient or move a paid booking to another day.
	tag, e := s.Pool.Exec(ctx, `INSERT INTO delivery_issues(id,trip_id,actor_id,reason)SELECT $1::uuid,j.trip_id,$3::uuid,$4 FROM delivery_jobs j JOIN delivery_quotes q ON q.id=j.quote_id JOIN users u ON u.id=$3::uuid AND u.phone_verified_at IS NOT NULL AND u.phone_e164=q.draft->>'recipientPhone' WHERE j.trip_id=$2::uuid AND j.stage NOT IN('delivered','returned','cancelled','expired') ON CONFLICT DO NOTHING`, b.RequestID, id, actor, reason)
	if e != nil {
		return e
	}
	if tag.RowsAffected() == 0 {
		var same bool
		if e = s.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM delivery_issues WHERE id=$1::uuid AND trip_id=$2::uuid AND actor_id=$3::uuid AND reason=$4)`, b.RequestID, id, actor, reason).Scan(&same); e != nil {
			return e
		}
		if !same {
			return fail(409, "recipient_request_unavailable")
		}
	}
	return nil
}
func (s *Service) Proof(ctx context.Context, actor, id, upload string) (map[string]any, error) {
	if uuid.Validate(id) != nil || uuid.Validate(upload) != nil {
		return nil, fail(400, "invalid_delivery_proof")
	}
	var key string
	e := s.Pool.QueryRow(ctx, `SELECT u.object_key FROM delivery_uploads u JOIN trips t ON t.id=u.trip_id WHERE t.id=$1::uuid AND u.id=$2::uuid AND u.consumed_at IS NOT NULL AND (t.rider_id=$3::uuid OR t.assigned_driver_id=$3::uuid)`, id, upload, actor).Scan(&key)
	if errors.Is(e, pgx.ErrNoRows) {
		return nil, fail(404, "delivery_proof_not_found")
	}
	if e != nil {
		return nil, e
	}
	if s.Files == nil {
		return nil, ErrUnavailable
	}
	url, e := s.Files.PresignGet(ctx, key, 2*time.Minute)
	return map[string]any{"url": url, "expiresAt": time.Now().Add(2 * time.Minute)}, e
}
