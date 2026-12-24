//go:build ignore

// Uploads only the explicitly approved synthetic fixture to its existing reservation.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"time"

	"github.com/aws/smithy-go"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/luxipha/heyGo_backend/shared/storage"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "Scoped inspection upload stopped:", err)
		os.Exit(1)
	}
}
func run() error {
	const owner = "478abc1d-2c3b-41c3-81c5-fac89a20a447"
	const hash = "9c01efa0f6e02bf2dd5b9acb2809c9cd6f255c55cd4698b353c14bd9614cc36e"
	if len(os.Args) != 3 || os.Getenv("HEYGO_QA_EXTERNAL_REPORT") != "approved-single-fixture" || uuid.Validate(os.Args[1]) != nil {
		return errors.New("approved reservation and fixture required")
	}
	u, e := url.Parse(os.Getenv("DATABASE_URL"))
	if e != nil || u.Hostname() != "127.0.0.1" || u.Port() != "55439" || u.Path != "/heygo_rider_staging" {
		return errors.New("local QA database required")
	}
	b, e := os.ReadFile(os.Args[2])
	if e != nil || len(b) != 2220 || fmt.Sprintf("%x", sha256.Sum256(b)) != hash {
		return errors.New("reviewed fixture mismatch")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool, e := pgxpool.New(ctx, os.Getenv("DATABASE_URL"))
	if e != nil {
		return errors.New("database unavailable")
	}
	defer pool.Close()
	var key string
	e = pool.QueryRow(ctx, `SELECT storage_key FROM admin_report_uploads WHERE id=$1::uuid AND driver_id=$2::uuid AND consumed_at IS NULL AND expires_at>NOW() AND size_bytes=2220 AND content_type='application/pdf'`, os.Args[1], owner).Scan(&key)
	if e != nil || key != "inspection-reports/"+owner+"/"+os.Args[1] {
		return errors.New("original upload reservation unavailable")
	}
	if os.Getenv("R2_BUCKET") != "driver-onboard" || os.Getenv("R2_ENDPOINT") != "https://150b5d1bbfa545d59ff4fcb9d7cbe6ba.r2.cloudflarestorage.com" {
		return errors.New("configured target mismatch")
	}
	store, e := storage.NewR2Store(storage.R2Config{Endpoint: os.Getenv("R2_ENDPOINT"), Bucket: os.Getenv("R2_BUCKET"), AccessKey: os.Getenv("R2_ACCESS_KEY_ID"), SecretKey: os.Getenv("R2_SECRET_ACCESS_KEY")})
	if e != nil {
		return errors.New("storage configuration invalid")
	}
	existing := false
	if info, err := store.Head(ctx, key); err == nil {
		if info.Size != 2220 || info.ContentType != "application/pdf" {
			return errors.New("existing object metadata mismatch")
		}
		r, err := store.Get(ctx, key)
		if err != nil {
			return errors.New("existing object read failed")
		}
		data, err := io.ReadAll(io.LimitReader(r, 2221))
		r.Close()
		if err != nil || fmt.Sprintf("%x", sha256.Sum256(data)) != hash {
			return errors.New("existing object content mismatch")
		}
		existing = true
	} else {
		var api smithy.APIError
		if !errors.As(err, &api) || (api.ErrorCode() != "NotFound" && api.ErrorCode() != "NoSuchKey") {
			return errors.New("object absence could not be verified")
		}
		signed, headers, err := store.PresignPut(ctx, key, "application/pdf", 2220, 5*time.Minute)
		if err != nil {
			return errors.New("scoped signing failed")
		}
		req, err := http.NewRequestWithContext(ctx, "PUT", signed, bytes.NewReader(b))
		if err != nil {
			return errors.New("upload request invalid")
		}
		req.Header = headers
		req.ContentLength = 2220
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return errors.New("upload response uncertain; reconcile existing object before retry")
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("upload returned status %d", resp.StatusCode)
		}
	}
	info, e := store.Head(ctx, key)
	if e != nil || info.Size != 2220 || info.ContentType != "application/pdf" {
		return errors.New("uploaded metadata not verified")
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]any{"verified": true, "alreadyPresent": existing, "bytes": 2220, "sha256": hash})
}
