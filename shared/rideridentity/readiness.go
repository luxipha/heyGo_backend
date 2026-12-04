package rideridentity

import (
	"context"
	"errors"
	"github.com/jackc/pgx/v5"
)

var ErrContactVerificationRequired = errors.New("rider name and contact verification required")

type Reader interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}
type Readiness struct {
	NameProvided  bool `json:"nameProvided"`
	EmailVerified bool `json:"emailVerified"`
	PhoneVerified bool `json:"phoneVerified"`
}

func Read(ctx context.Context, q Reader, id string) (out Readiness, err error) {
	err = q.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM rider_profiles p WHERE p.rider_id=users.id AND length(trim(p.display_name))>0),email_verified AND COALESCE(email,'')<>'',phone_verified_at IS NOT NULL AND COALESCE(phone_e164,'') ~ '^\+[1-9][0-9]{7,14}$' FROM users WHERE id=$1::uuid AND active AND 'rider'=ANY(roles)`, id).Scan(&out.NameProvided, &out.EmailVerified, &out.PhoneVerified)
	return
}
func Require(ctx context.Context, q Reader, id string) error {
	state, e := Read(ctx, q, id)
	if e != nil {
		return e
	}
	if !state.NameProvided || !state.PhoneVerified {
		return ErrContactVerificationRequired
	}
	return nil
}
