package handler

import (
	"bytes"
	"context"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed interstate_web/page.html
var interstateWebFiles embed.FS
var interstateWebPage = template.Must(template.ParseFS(interstateWebFiles, "interstate_web/page.html"))

// The public page only shows the trip and sends riders to the app; the driver
// books seats, so it has no booking form and no contact details.
const interstateRiderAppURL = "https://play.google.com/store/apps/details?id=ng.heygo.rider"

type interstateShare struct {
	Status, Route, Departure, Driver, Vehicle string
	FromPoint, FromArea, ToPoint, ToArea      string
	PriceNaira, SeatsLeft                     int
	TakingBookings                            bool
}

type interstateShareFinder interface {
	FindShare(ctx context.Context, code string) (*interstateShare, error)
}

type interstateShares struct{ pool *pgxpool.Pool }

// FindShare returns nil when no trip has the code.
func (s interstateShares) FindShare(ctx context.Context, code string) (*interstateShare, error) {
	var v interstateShare
	var from, to string
	var departAt time.Time
	err := s.pool.QueryRow(ctx, `SELECT t.status,t.from_city,t.to_city,t.depart_at,
		COALESCE(NULLIF(split_part(btrim(ip.first_name),' ',1),''),NULLIF(split_part(btrim(p.display_name),' ',1),''),'Your driver'),
		btrim(concat_ws(' ',NULLIF(btrim(COALESCE(vr.make,'')),''),NULLIF(btrim(COALESCE(vr.model,'')),''))),
		t.from_point,t.from_area,t.to_point,t.to_area,t.price_naira,
		GREATEST(t.seats-COALESCE((SELECT SUM(b.seats) FROM interstate_bookings b WHERE b.trip_id=t.id AND b.status='confirmed'),0),0),t.requests_open
		FROM interstate_trips t
		LEFT JOIN driver_profiles p ON p.driver_id=t.driver_id
		LEFT JOIN driver_identity_profiles ip ON ip.driver_id=t.driver_id
		LEFT JOIN driver_vehicle_records vr ON vr.id=t.vehicle_id
		WHERE t.share_code=$1`, strings.ToUpper(code)).Scan(&v.Status, &from, &to, &departAt, &v.Driver, &v.Vehicle,
		&v.FromPoint, &v.FromArea, &v.ToPoint, &v.ToArea, &v.PriceNaira, &v.SeatsLeft, &v.TakingBookings)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	v.Route = from + " → " + to
	v.Departure = formatInterstateDeparture(departAt)
	return &v, nil
}

func formatNairaGrouped(n int) string {
	s := fmt.Sprint(n)
	var b strings.Builder
	for i, r := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(r)
	}
	return "₦" + b.String()
}

// renderInterstateShare serves /t/{code} for an interstate share code.
func renderInterstateShare(c *gin.Context, finder interstateShareFinder, code string) {
	share, err := finder.FindShare(c.Request.Context(), code)
	page := struct {
		Found                                bool
		Route, Departure, Driver, Vehicle    string
		FromPoint, FromArea, ToPoint, ToArea string
		Price, Availability, Message, AppURL string
	}{AppURL: interstateRiderAppURL}
	status := 200
	switch {
	case err != nil:
		status = 503
		page.Message = "This trip can’t be shown right now. Please try again shortly."
	case share == nil:
		status = 404
		page.Message = "Check the link with the driver. It may be incorrect."
	case share.Status == "cancelled":
		page.Message = "This trip was cancelled."
	case share.Status == "completed":
		page.Message = "This trip has ended."
	default:
		page.Found = true
		page.Route, page.Departure, page.Driver, page.Vehicle = share.Route, share.Departure, share.Driver, share.Vehicle
		page.FromPoint, page.FromArea, page.ToPoint, page.ToArea = share.FromPoint, share.FromArea, share.ToPoint, share.ToArea
		page.Price = formatNairaGrouped(share.PriceNaira)
		switch {
		case share.Status == "started":
			page.Availability = "This trip is on the way."
		case share.SeatsLeft == 0:
			page.Availability = "This car is full."
		case !share.TakingBookings:
			page.Availability = "The driver isn’t taking more bookings."
		default:
			page.Availability = interstateSeatsLabel(share.SeatsLeft) + " left"
		}
	}
	var body bytes.Buffer
	if err := interstateWebPage.Execute(&body, page); err != nil {
		c.Status(503)
		return
	}
	c.Data(status, "text/html; charset=utf-8", body.Bytes())
}
