package delivery

import (
	"context"
	"github.com/google/uuid"
)

// The gateway verifies the bank with the existing provider adapter before this
// method is called. Account numbers are encrypted, never returned by snapshots.
func (s *Service) SaveRefundDestination(ctx context.Context, owner, id, account, bank, name string) error {
	if uuid.Validate(id) != nil || len(account) != 10 || len(bank) < 1 || len(bank) > 20 || len(name) < 1 || len(name) > 150 {
		return fail(400, "invalid_refund_destination")
	}
	for _, v := range account {
		if v < '0' || v > '9' {
			return fail(400, "invalid_refund_destination")
		}
	}
	cipher, e := seal(s.Key, id, "refund-bank", account)
	if e != nil {
		return e
	}
	tag, e := s.Pool.Exec(ctx, `UPDATE delivery_refunds r SET bank_account_ciphertext=$3,bank_code=$4,bank_name=$5,destination_verified_at=now(),updated_at=now() FROM trips t WHERE r.trip_id=t.id AND t.id=$1::uuid AND t.rider_id=$2::uuid AND r.status='pending' AND r.submitted_at IS NULL`, id, owner, cipher, bank, name)
	if e != nil {
		return e
	}
	if tag.RowsAffected() != 1 {
		return fail(409, "delivery_refund_destination_unavailable")
	}
	return nil
}
func OpenRefundDestination(key []byte, id string, value []byte) (string, error) {
	return open(key, id, "refund-bank", value)
}
