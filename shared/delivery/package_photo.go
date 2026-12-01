package delivery

import (
	"bytes"
	"context"
	"errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"image"
	"io"
	"strings"
	"time"
)

func (s *Service) freezeImage(ctx context.Context, id, key, ct string, size int64) (string, error) {
	if s.Files == nil {
		return "", ErrUnavailable
	}
	info, e := s.Files.Head(ctx, key)
	if e != nil {
		return "", fail(409, "delivery_photo_not_uploaded")
	}
	if info.Size != size || info.ContentType != ct {
		return "", fail(400, "delivery_photo_invalid")
	}
	f, e := s.Files.Get(ctx, key)
	if e != nil {
		return "", e
	}
	defer f.Close()
	raw, e := io.ReadAll(io.LimitReader(f, (8<<20)+1))
	if e != nil || int64(len(raw)) != size {
		return "", fail(400, "delivery_photo_invalid")
	}
	cfg, format, e := image.DecodeConfig(bytes.NewReader(raw))
	if e != nil || cfg.Width < 1 || cfg.Height < 1 || int64(cfg.Width)*int64(cfg.Height) > 40000000 || (ct == "image/jpeg" && format != "jpeg") || (ct == "image/png" && format != "png") {
		return "", fail(400, "delivery_photo_invalid")
	}
	if _, _, e = image.Decode(bytes.NewReader(raw)); e != nil {
		return "", fail(400, "delivery_photo_invalid")
	}
	if strings.HasPrefix(key, "delivery-proof/") {
		return key, nil
	}
	frozen := "delivery-proof/" + id + "/" + uuid.NewString()
	if e = s.Files.Put(ctx, frozen, ct, bytes.NewReader(raw), size); e != nil {
		return "", e
	}
	return frozen, nil
}
func (s *Service) ReservePackagePhoto(ctx context.Context, owner string, b UploadRequest) (*Upload, error) {
	if b.Phase != "" || (b.ContentType != "image/jpeg" && b.ContentType != "image/png") || b.SizeBytes < 1 || b.SizeBytes > 8<<20 {
		return nil, fail(400, "invalid_package_photo")
	}
	if s.Files == nil {
		return nil, ErrUnavailable
	}
	tx, e := s.Pool.Begin(ctx)
	if e != nil {
		return nil, e
	}
	defer tx.Rollback(ctx)
	var user string
	if e = tx.QueryRow(ctx, `SELECT id::text FROM users WHERE id=$1::uuid AND active AND NOT rider_trip_restricted AND phone_verified_at IS NOT NULL FOR UPDATE`, owner).Scan(&user); e != nil {
		return nil, fail(403, "verified_rider_required")
	}
	var count int
	if e = tx.QueryRow(ctx, `SELECT count(*) FROM delivery_package_uploads WHERE owner_id=$1::uuid AND created_at>now()-INTERVAL '1 hour'`, owner).Scan(&count); e != nil {
		return nil, e
	}
	if count >= 20 {
		return nil, fail(429, "delivery_upload_limit")
	}
	u := &Upload{ID: uuid.NewString(), ExpiresAt: time.Now().Add(30 * time.Minute)}
	key := "delivery-package/" + owner + "/" + u.ID
	u.URL, u.Headers, e = s.Files.PresignPut(ctx, key, b.ContentType, b.SizeBytes, 10*time.Minute)
	if e != nil {
		return nil, e
	}
	if _, e = tx.Exec(ctx, `INSERT INTO delivery_package_uploads(id,owner_id,object_key,content_type,size_bytes,expires_at)VALUES($1::uuid,$2::uuid,$3,$4,$5,$6)`, u.ID, owner, key, b.ContentType, b.SizeBytes, u.ExpiresAt); e != nil {
		return nil, e
	}
	if e = tx.Commit(ctx); e != nil {
		return nil, e
	}
	return u, nil
}
func (s *Service) verifyPackagePhoto(ctx context.Context, owner, id string) error {
	if id == "" {
		return nil
	}
	if uuid.Validate(id) != nil {
		return fail(400, "invalid_package_photo")
	}
	var key, ct string
	var size int64
	e := s.Pool.QueryRow(ctx, `SELECT object_key,content_type,size_bytes FROM delivery_package_uploads WHERE id=$1::uuid AND owner_id=$2::uuid AND expires_at>now()`, id, owner).Scan(&key, &ct, &size)
	if errors.Is(e, pgx.ErrNoRows) {
		return fail(409, "package_photo_unavailable")
	}
	if e != nil {
		return e
	}
	frozen, e := s.freezeImage(ctx, id, key, ct, size)
	if e != nil {
		return e
	}
	tag, e := s.Pool.Exec(ctx, `UPDATE delivery_package_uploads SET object_key=$3,verified_at=now() WHERE id=$1::uuid AND owner_id=$2::uuid AND object_key=$4`, id, owner, frozen, key)
	if e != nil {
		return e
	}
	if tag.RowsAffected() != 1 {
		return fail(409, "package_photo_changed")
	}
	return nil
}
func (s *Service) PackagePhoto(ctx context.Context, actor, id string) (map[string]any, error) {
	if uuid.Validate(id) != nil {
		return nil, fail(400, "invalid_delivery_id")
	}
	var key string
	e := s.Pool.QueryRow(ctx, `SELECT u.object_key FROM trips t JOIN delivery_jobs j ON j.trip_id=t.id JOIN delivery_quotes q ON q.id=j.quote_id JOIN delivery_package_uploads u ON u.id::text=q.draft->>'photoId' AND u.owner_id=t.rider_id AND u.verified_at IS NOT NULL WHERE t.id=$1::uuid AND (t.rider_id=$2::uuid OR t.assigned_driver_id=$2::uuid OR j.claimed_driver_id=$2::uuid OR EXISTS(SELECT 1 FROM driver_assignments a WHERE a.trip_id=t.id AND a.driver_id=$2::uuid AND a.status='offered' AND a.expires_at>now()))`, id, actor).Scan(&key)
	if errors.Is(e, pgx.ErrNoRows) {
		return nil, fail(404, "package_photo_not_found")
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
