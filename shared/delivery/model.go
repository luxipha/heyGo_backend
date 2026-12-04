// Package delivery owns single-pickup, single-dropoff local logistics. Dispatch
// uses trips; custody and money may only advance through this package's gates.
package delivery

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/luxipha/heyGo_backend/shared/geo"
	"github.com/luxipha/heyGo_backend/shared/storage"
)

type Problem struct {
	Status              int
	Code                string
	MinimumAdvanceHours int
}

func (p *Problem) Error() string         { return p.Code }
func fail(status int, code string) error { return &Problem{Status: status, Code: code} }

var ErrUnavailable = errors.New("delivery service unavailable")

type SMS interface {
	SendOTP(context.Context, string, string) error
}
type Service struct {
	TrackingOrigin string
	Pool           *pgxpool.Pool
	Routes         geo.RouteService
	Files          storage.ObjectStore
	Key            []byte
	SMS            SMS
}
type Place struct {
	geo.Coordinate
	Address  string `json:"address"`
	Landmark string `json:"landmark"`
}
type Draft struct {
	PhotoID           string    `json:"photoId,omitempty"`
	Pickup            Place     `json:"pickup"`
	Dropoff           Place     `json:"dropoff"`
	SenderName        string    `json:"senderName"`
	SenderPhone       string    `json:"senderPhone"`
	RecipientName     string    `json:"recipientName"`
	RecipientPhone    string    `json:"recipientPhone"`
	Size              string    `json:"size"`
	WeightGrams       int       `json:"weightGrams"`
	Contents          string    `json:"contents"`
	Instructions      string    `json:"instructions"`
	Fragile           bool      `json:"fragile"`
	DeclaredValueKobo int64     `json:"declaredValueKobo"`
	Permitted         bool      `json:"permitted"`
	Service           string    `json:"service"`
	PaymentMethod     string    `json:"paymentMethod"`
	PickupAt          time.Time `json:"pickupAt"`
}

var phonePattern = regexp.MustCompile(`^\+234[789][0-9]{9}$`)

func NormalizePhone(v string) string {
	v = strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(v), " ", ""), "-", "")
	if len(v) == 11 && v[0] == '0' {
		v = "+234" + v[1:]
	}
	return v
}
func (d *Draft) Validate(now time.Time) error {
	d.SenderPhone = NormalizePhone(d.SenderPhone)
	d.RecipientPhone = NormalizePhone(d.RecipientPhone)
	if !d.Pickup.Valid() || !d.Dropoff.Valid() || len(strings.TrimSpace(d.Pickup.Address)) < 3 || len(d.Pickup.Address) > 300 || len(strings.TrimSpace(d.Dropoff.Address)) < 3 || len(d.Dropoff.Address) > 300 || len(d.Pickup.Landmark) > 300 || len(d.Dropoff.Landmark) > 300 {
		return fail(400, "invalid_delivery_address")
	}
	if !phonePattern.MatchString(d.SenderPhone) || !phonePattern.MatchString(d.RecipientPhone) || len(strings.TrimSpace(d.SenderName)) < 1 || len(d.SenderName) > 100 || len(strings.TrimSpace(d.RecipientName)) < 1 || len(d.RecipientName) > 100 {
		return fail(400, "invalid_delivery_contact")
	}
	if !d.Permitted || len(strings.TrimSpace(d.Contents)) < 1 || len(d.Contents) > 300 || len(d.Instructions) > 1000 || d.WeightGrams < 1 || d.WeightGrams > 100000 || d.DeclaredValueKobo < 0 || d.DeclaredValueKobo > 100000000 {
		return fail(400, "invalid_delivery_package")
	}
	if d.Size != "envelope" && d.Size != "small" && d.Size != "medium" && d.Size != "large" {
		return fail(400, "invalid_delivery_size")
	}
	if d.Service != "express" && d.Service != "scheduled" {
		return fail(400, "invalid_delivery_service")
	}
	if d.PaymentMethod != "prepaid" && d.PaymentMethod != "cash_on_delivery" && d.PaymentMethod != "transfer_on_delivery" {
		return fail(400, "invalid_delivery_payment")
	}
	if d.Service == "express" {
		d.PickupAt = now.UTC()
	} else if d.PickupAt.Before(now.Add(time.Hour)) || d.PickupAt.After(now.Add(30*24*time.Hour)) {
		return fail(400, "invalid_delivery_time")
	}
	return nil
}

type Policy struct {
	Version             int64    `json:"version"`
	MarketCode          string   `json:"marketCode"`
	Service             string   `json:"service"`
	Size                string   `json:"size"`
	Enabled             bool     `json:"enabled"`
	BaseKobo            int64    `json:"baseKobo"`
	PerKmKobo           int64    `json:"perKmKobo"`
	MaxWeightGrams      int      `json:"maxWeightGrams"`
	MaxDistanceMeters   int      `json:"maxDistanceMeters"`
	MinimumAdvanceHours int      `json:"minimumAdvanceHours"`
	CommissionBPS       int      `json:"commissionBps"`
	ReturnEarningBPS    int      `json:"returnEarningBps"`
	PaymentMethods      []string `json:"paymentMethods"`
	Reason              string   `json:"reason"`
}

func (p Policy) Validate() error {
	if len(p.MarketCode) < 1 || len(p.MarketCode) > 64 || (p.Service != "express" && p.Service != "scheduled") || (p.Size != "envelope" && p.Size != "small" && p.Size != "medium" && p.Size != "large") || p.BaseKobo < 1 || p.BaseKobo > 100000000 || p.PerKmKobo < 0 || p.PerKmKobo > 1000000 || p.MaxWeightGrams < 1 || p.MaxWeightGrams > 100000 || p.MaxDistanceMeters < 100 || p.MaxDistanceMeters > 500000 || p.MinimumAdvanceHours < 1 || p.MinimumAdvanceHours > 720 || (p.CommissionBPS < 0 || p.CommissionBPS > 10000) || p.ReturnEarningBPS < 0 || p.ReturnEarningBPS > 10000 || len(strings.TrimSpace(p.Reason)) < 1 || len(p.Reason) > 500 || len(p.PaymentMethods) < 1 || len(p.PaymentMethods) > 3 {
		return fail(400, "invalid_delivery_policy")
	}
	if p.Service == "scheduled" && p.MinimumAdvanceHours < 24 {
		return fail(400, "scheduled_advance_must_precede_claim_cutoff")
	}
	seen := map[string]bool{}
	for _, v := range p.PaymentMethods {
		if seen[v] || (v != "cash_on_delivery" && v != "prepaid" && v != "transfer_on_delivery") {
			return fail(400, "invalid_delivery_policy")
		}
		seen[v] = true
	}
	return nil
}
func seal(key []byte, id, phase, value string) ([]byte, error) {
	b, e := aes.NewCipher(key)
	if e != nil {
		return nil, ErrUnavailable
	}
	g, e := cipher.NewGCM(b)
	if e != nil {
		return nil, e
	}
	nonce := make([]byte, g.NonceSize())
	if _, e = rand.Read(nonce); e != nil {
		return nil, e
	}
	return g.Seal(nonce, nonce, []byte(value), []byte("heygo-delivery:"+id+":"+phase)), nil
}
func open(key []byte, id, phase string, value []byte) (string, error) {
	b, e := aes.NewCipher(key)
	if e != nil {
		return "", ErrUnavailable
	}
	g, e := cipher.NewGCM(b)
	if e != nil || len(value) < g.NonceSize() {
		return "", ErrUnavailable
	}
	p, e := g.Open(nil, value[:g.NonceSize()], value[g.NonceSize():], []byte("heygo-delivery:"+id+":"+phase))
	return string(p), e
}
func randomCode() (string, error) {
	n, e := rand.Int(rand.Reader, big.NewInt(1000000))
	if e != nil {
		return "", e
	}
	return fmt.Sprintf("%06d", n.Int64()), nil
}
func randomToken() (string, error) {
	b := make([]byte, 32)
	_, e := rand.Read(b)
	return hex.EncodeToString(b), e
}

// A domain-separated 72-bit alias of an independently random 256-bit token.
// Never derive tracking capabilities from the booking reference or trip ID.
func legacyShortTrackingToken(original string) string {
	sum := sha256.Sum256([]byte("heygo-short-tracking:v1:" + original))
	return base64.RawURLEncoding.EncodeToString(sum[:9])
}

const trackingAlphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// Fifteen Crockford base32 characters retain 75 bits of random capability.
func shortTrackingToken(original string) string {
	sum := sha256.Sum256([]byte("heygo-readable-tracking:v2:" + original))
	return base32.NewEncoding(trackingAlphabet).WithPadding(base32.NoPadding).EncodeToString(sum[:10])[:15]
}
func normalizeTrackingToken(token string) (string, bool) {
	token = strings.ReplaceAll(strings.ToUpper(strings.TrimSpace(token)), "-", "")
	if len(token) != 15 {
		return "", false
	}
	token = strings.NewReplacer("O", "0", "I", "1", "L", "1").Replace(token)
	for _, c := range token {
		if !strings.ContainsRune(trackingAlphabet, c) {
			return "", false
		}
	}
	return token, true
}
func digest(v any) []byte { b, _ := json.Marshal(v); h := sha256.Sum256(b); return h[:] }

func validRoute(route *geo.RouteResponse) bool {
	if route == nil || len(route.Routes) != 1 {
		return false
	}
	r := route.Routes[0]
	if math.IsNaN(r.Distance) || math.IsInf(r.Distance, 0) || r.Distance < 1 || math.IsNaN(r.Duration) || math.IsInf(r.Duration, 0) || r.Duration <= 0 || len(r.Geometry.Coordinates) < 2 {
		return false
	}
	for _, point := range r.Geometry.Coordinates {
		if len(point) != 2 || !(geo.Coordinate{Latitude: point[1], Longitude: point[0]}).Valid() {
			return false
		}
	}
	return true
}
