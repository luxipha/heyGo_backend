package handler

import (
	"bytes"
	"context"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed interstate_web
var interstateWebFiles embed.FS
var interstateWebPage = template.Must(template.ParseFS(interstateWebFiles, "interstate_web/page.html"))

// Public selections are intent only. Booking still requires the authenticated app.
const interstateRiderAppURL = "https://play.google.com/store/apps/details?id=ng.heygo.rider"

type interstateShare struct {
	Status, Route, Departure, Driver, Vehicle string
	FromPoint, FromArea, ToPoint, ToArea      string
	FromCity, ToCity                          string
	PriceNaira, SeatsLeft                     int
	TakingBookings                            bool
	Plate                                     string
	Rating                                    *float64
	CompletedTrips                            int
	Verified                                  bool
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
		btrim(concat_ws(' ',NULLIF(btrim(COALESCE(vr.color,'')),''),NULLIF(btrim(COALESCE(vr.make,'')),''),NULLIF(btrim(COALESCE(vr.model,'')),''))),
		t.from_point,t.from_area,t.to_point,t.to_area,t.price_naira,
		GREATEST(t.seats-COALESCE((SELECT SUM(b.seats) FROM interstate_bookings b WHERE b.trip_id=t.id AND b.status='confirmed'),0),0),t.requests_open,COALESCE(vr.plate,''),
 (SELECT ROUND(AVG(r.rating)::numeric,1)::float8 FROM trip_ratings r JOIN trips rt ON rt.id=r.trip_id WHERE r.subject_id=t.driver_id AND r.actor_id=rt.rider_id AND rt.assigned_driver_id=t.driver_id AND rt.status='completed'),
 (SELECT COUNT(*) FROM trips WHERE assigned_driver_id=t.driver_id AND status='completed'),
 COALESCE((SELECT eligible_to_drive FROM driver_eligibility WHERE driver_id=t.driver_id),false)
		FROM interstate_trips t
		LEFT JOIN driver_profiles p ON p.driver_id=t.driver_id
		LEFT JOIN driver_identity_profiles ip ON ip.driver_id=t.driver_id
		LEFT JOIN driver_vehicle_records vr ON vr.id=t.vehicle_id
		WHERE t.share_code=$1`, strings.ToUpper(code)).Scan(&v.Status, &from, &to, &departAt, &v.Driver, &v.Vehicle,
		&v.FromPoint, &v.FromArea, &v.ToPoint, &v.ToArea, &v.PriceNaira, &v.SeatsLeft, &v.TakingBookings, &v.Plate, &v.Rating, &v.CompletedTrips, &v.Verified)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	v.TakingBookings = v.TakingBookings && departAt.After(time.Now()) && v.Verified
	v.FromCity, v.ToCity = from, to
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
		Found                                   bool
		Route, Departure, Driver, Vehicle       string
		FromPoint, FromArea, ToPoint, ToArea    string
		Price, Availability, Message, AppURL    string
		IOSAppURL, Code, Plate, Rating, Initial string
		Seats, Selected, CompletedTrips         int
		Available, Verified                     bool
	}{AppURL: interstateRiderAppURL}
	// Only a real Apple listing may enable the iPhone install action.
	if candidate, e := url.Parse(strings.TrimSpace(os.Getenv("INTERSTATE_IOS_APP_URL"))); e == nil && candidate.Scheme == "https" && candidate.Host == "apps.apple.com" && candidate.User == nil && candidate.Path != "" {
		page.IOSAppURL = candidate.String()
	}
	page.Code = strings.ToUpper(code)
	page.Selected, _ = strconv.Atoi(c.Query("seats"))
	if page.Selected < 1 {
		page.Selected = 1
	}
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
		page.FromPoint, page.ToPoint = compactInterstateMeetingPoint(share.FromPoint, share.FromCity), compactInterstateMeetingPoint(share.ToPoint, share.ToCity)
		page.FromArea, page.ToArea = share.FromArea, share.ToArea
		page.Price = formatNairaGrouped(share.PriceNaira)
		page.Plate, page.CompletedTrips, page.Verified = share.Plate, share.CompletedTrips, share.Verified
		if share.Rating != nil {
			page.Rating = fmt.Sprintf("%.1f", *share.Rating)
		}
		for _, r := range share.Driver {
			page.Initial = strings.ToUpper(string(r))
			break
		}
		page.Available = share.Status == "open" && share.TakingBookings && share.SeatsLeft > 0
		page.Seats = share.SeatsLeft
		if page.Selected > page.Seats && page.Seats > 0 {
			page.Selected = page.Seats
		}
		ref := url.Values{"interstate": {page.Code}, "seats": {strconv.Itoa(page.Selected)}}
		page.AppURL = interstateRiderAppURL + "&referrer=" + url.QueryEscape(ref.Encode())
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

// The public card shows the agreed meeting place and city; the app retains the full address.
func compactInterstateMeetingPoint(point, city string) string {
	point, city = strings.TrimSpace(point), strings.TrimSpace(city)
	if city == "" || strings.EqualFold(point, city) || strings.HasSuffix(strings.ToLower(point), ", "+strings.ToLower(city)) {
		return point
	}
	return point + ", " + city
}
