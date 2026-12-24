package handler

// Interstate trips: Riders request seats on a Driver's posted trip.
// Only Driver acceptance confirms a booking and consumes passenger capacity.
// Legacy bookings without rider_id remain linked by verified phone.

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"math/big"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	gatewayauth "github.com/luxipha/heyGo_backend/services/api-gateway/auth"
	"github.com/luxipha/heyGo_backend/services/ride-agent-gateway/agent"
	"github.com/luxipha/heyGo_backend/shared/messaging"
	"github.com/luxipha/heyGo_backend/shared/observe/logs"
)

const (
	interstateMaxSeats     = 6
	interstateDefaultSeats = 4 // a car with no recorded passenger seats
	interstateMinPrice     = 1000
	interstateMaxPrice     = 1000000
	interstatePriceStep    = 500
	interstateMaxAdvance   = 60 * 24 * time.Hour
	interstateContactAfter = 24 * time.Hour // phone access after the trip ends
	interstateReminderLead = 12 * time.Hour // "evening before" a morning departure
	interstateStaleOpen    = 24 * time.Hour // never started: closed this long after departure
	interstateStaleStarted = 48 * time.Hour // never marked done: completed this long after start
)

// Nigeria does not observe daylight saving; a fixed zone avoids tzdata.
var lagosTime = time.FixedZone("WAT", 3600)

var interstateCities = []string{"Ibadan", "Ijebu Ode", "Benin City", "Akure", "Ekiti", "Onitsha"}

func interstateCity(name string) (string, bool) {
	name = strings.TrimSpace(name)
	if strings.EqualFold(name, "Benin") {
		name = "Benin City"
	}
	for _, city := range append(append([]string{}, interstateCities...), "Lagos", "Enugu", "Owerri", "Abeokuta") {
		if strings.EqualFold(city, name) {
			return city, true
		}
	}
	if len([]rune(name)) >= 2 && len([]rune(name)) <= 40 && !strings.ContainsAny(name, "\n\r\t<>") {
		return name, true
	}
	return "", false
}

// The beta runs between Lagos and one other city, either way.
func interstateRouteAllowed(from, to string) bool {
	return from != to && (from == "Lagos" || to == "Lagos")
}

type interstateDemandRoute struct {
	From, To  string
	SeatNaira int
}

var interstateDemandWindows = []struct {
	Label  string
	Routes []interstateDemandRoute
}{
	{"Before Christmas", []interstateDemandRoute{{"Lagos", "Benin City", 18000}, {"Lagos", "Ibadan", 9000}}},
	{"After Christmas", []interstateDemandRoute{{"Benin City", "Lagos", 18000}, {"Ibadan", "Lagos", 9000}}},
	{"New Year", []interstateDemandRoute{{"Lagos", "Ibadan", 9000}, {"Lagos", "Benin City", 18000}}},
}

// interstateRidersWaiting is a generated count (product decision for the
// beta): 12–64, the same for every driver on a given Lagos calendar day.
func interstateRidersWaiting(from, to string, at time.Time) int {
	day := at.In(lagosTime)
	h := fnv.New64a()
	_, _ = fmt.Fprintf(h, "%s → %s|%04d-%02d-%02d", from, to, day.Year(), day.Month(), day.Day())
	v := h.Sum64()
	v ^= v >> 33
	v *= 0xff51afd7ed558ccd
	v ^= v >> 33
	return 12 + int(v%53)
}

var (
	interstateLocalMobile = regexp.MustCompile(`^0([789][01][0-9]{8})$`)
	interstateIntlMobile  = regexp.MustCompile(`^\+?234([789][01][0-9]{8})$`)
	interstatePhoneNoise  = strings.NewReplacer(" ", "", "-", "", "(", "", ")", "", ".", "")
)

// normalizeInterstatePhone accepts a Nigerian mobile number as 0803…, 234803…
// or +234803…, and returns it as +234803….
func normalizeInterstatePhone(raw string) (string, bool) {
	phone := interstatePhoneNoise.Replace(strings.TrimSpace(raw))
	if m := interstateLocalMobile.FindStringSubmatch(phone); m != nil {
		return "+234" + m[1], true
	}
	if m := interstateIntlMobile.FindStringSubmatch(phone); m != nil {
		return "+234" + m[1], true
	}
	return "", false
}

// maskInterstatePhone shows 0803 *** 4567.
func maskInterstatePhone(e164 string) string {
	if len(e164) != 14 {
		return ""
	}
	local := "0" + e164[4:]
	return local[:4] + " *** " + local[7:]
}

const interstateCodeAlphabet = "23456789ABCDEFGHJKMNPQRSTVWXYZ"

var interstateShareCodePattern = regexp.MustCompile(`^[A-Za-z0-9]{6,8}$`)

// isInterstateShareCode tells interstate codes (6–8 characters) apart from
// delivery tracking codes (12 or 15) on the shared /t/{code} route.
func isInterstateShareCode(code string) bool { return interstateShareCodePattern.MatchString(code) }

// newInterstateShareCode makes a 6-character code: up to three letters of
// the driver's first name, then random characters.
func newInterstateShareCode(firstName string) (string, error) {
	var b strings.Builder
	for _, r := range strings.ToUpper(firstName) {
		if b.Len() == 3 {
			break
		}
		if r >= 'A' && r <= 'Z' {
			b.WriteRune(r)
		}
	}
	for b.Len() < 6 {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(interstateCodeAlphabet))))
		if err != nil {
			return "", err
		}
		b.WriteByte(interstateCodeAlphabet[n.Int64()])
	}
	return b.String(), nil
}

func interstateShareURL(code string) string {
	origin := strings.TrimRight(strings.TrimSpace(os.Getenv("DELIVERY_TRACKING_ORIGIN")), "/")
	if origin == "" {
		origin = "https://heygo.ng"
	}
	return origin + "/t/" + code
}

// formatInterstateDeparture gives "Wed 23 Dec, 6:00 AM" in Lagos time.
func formatInterstateDeparture(at time.Time) string {
	return at.In(lagosTime).Format("Mon 2 Jan, 3:04 PM")
}

func interstateSeatsLabel(n int) string {
	if n == 1 {
		return "1 seat"
	}
	return fmt.Sprintf("%d seats", n)
}

// interstateProblem is an error the API returns as is.
type interstateProblem struct {
	status        int
	code, message string
}

func (p *interstateProblem) Error() string { return p.code }

func interstateFail(c *gin.Context, err error) {
	var p *interstateProblem
	if errors.As(err, &p) {
		driverError(c, p.status, p.code, p.message)
		return
	}
	if errors.Is(err, pgx.ErrNoRows) {
		driverError(c, 404, "interstate_trip_not_found", "This trip was not found.")
		return
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch {
		case pgErr.Code == "23514" && strings.Contains(pgErr.Message, "suspended"):
			driverError(c, 403, "interstate_partner_suspended", "Your account is suspended. Contact heyGo support.")
			return
		case pgErr.Code == "23505" && pgErr.ConstraintName == "interstate_trips_one_live":
			driverError(c, 409, "interstate_trip_exists", "You already have a trip posted. Cancel or finish it to post another.")
			return
		}
		slog.Warn("Interstate database operation failed", "code", pgErr.Code)
	} else {
		slog.Warn("Interstate operation failed", "error", err)
	}
	driverError(c, 503, "interstate_unavailable", "Interstate trips are temporarily unavailable. Try again.")
}

type interstateDB interface {
	QueryRow(context.Context, string, ...any) pgx.Row
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

type interstateBookingView struct {
	ID          string     `json:"id"`
	Name        string     `json:"name"`
	PhoneMasked string     `json:"phoneMasked"`
	Seats       int        `json:"seats"`
	Note        string     `json:"note"`
	Status      string     `json:"status"`
	Source      string     `json:"source"`
	Boarded     bool       `json:"boarded"`
	CreatedAt   time.Time  `json:"createdAt"`
	ExpiresAt   *time.Time `json:"expiresAt,omitempty"`
}

type interstateTripView struct {
	ID                string                  `json:"id"`
	Status            string                  `json:"status"`
	FromCity          string                  `json:"fromCity"`
	ToCity            string                  `json:"toCity"`
	FromPoint         string                  `json:"fromPoint"`
	ToPoint           string                  `json:"toPoint"`
	FromPlace         *agent.Place            `json:"fromPlace,omitempty"`
	ToPlace           *agent.Place            `json:"toPlace,omitempty"`
	FromArea          string                  `json:"fromArea"`
	ToArea            string                  `json:"toArea"`
	DepartAt          time.Time               `json:"departAt"`
	Seats             int                     `json:"seats"`
	MaxSeats          int                     `json:"maxSeats"`
	PriceNaira        int                     `json:"priceNaira"`
	RequestsOpen      bool                    `json:"requestsOpen"`
	ShareCode         string                  `json:"shareCode"`
	ShareURL          string                  `json:"shareUrl"`
	ReturnOfTripID    *string                 `json:"returnOfTripId"`
	Revision          int64                   `json:"revision"`
	SeatsBooked       int                     `json:"seatsBooked"`
	SeatsLeft         int                     `json:"seatsLeft"`
	Full              bool                    `json:"full"`
	BoardedSeats      int                     `json:"boardedSeats"`
	CashExpectedNaira int                     `json:"cashExpectedNaira"`
	CashInHandNaira   int                     `json:"cashInHandNaira"`
	Feedback          *int                    `json:"feedback"`
	StartedAt         *time.Time              `json:"startedAt"`
	CompletedAt       *time.Time              `json:"completedAt"`
	CancelledAt       *time.Time              `json:"cancelledAt"`
	Bookings          []interstateBookingView `json:"bookings"`
}

// readInterstateTrip loads the driver's view of one trip. Removed bookings are
// left out; a cancelled trip keeps its cancelled bookings for the record.
func readInterstateTrip(ctx context.Context, q interstateDB, tripID, driver string) (interstateTripView, error) {
	var v interstateTripView
	err := q.QueryRow(ctx, `SELECT t.id::text,t.status,t.from_city,t.to_city,t.from_point,t.to_point,t.from_area,t.to_area,t.depart_at,t.seats,
		LEAST(COALESCE(v.passenger_seats,$3),$4),t.price_naira,t.requests_open,t.share_code,t.return_of_trip_id::text,t.revision,
		(SELECT f.rating FROM interstate_trip_feedback f WHERE f.trip_id=t.id),t.started_at,t.completed_at,t.cancelled_at,t.from_place,t.to_place
		FROM interstate_trips t LEFT JOIN driver_vehicle_records v ON v.id=t.vehicle_id WHERE t.id=$1::uuid AND t.driver_id=$2::uuid`,
		tripID, driver, interstateDefaultSeats, interstateMaxSeats).Scan(&v.ID, &v.Status, &v.FromCity, &v.ToCity, &v.FromPoint, &v.ToPoint, &v.FromArea, &v.ToArea, &v.DepartAt, &v.Seats,
		&v.MaxSeats, &v.PriceNaira, &v.RequestsOpen, &v.ShareCode, &v.ReturnOfTripID, &v.Revision, &v.Feedback, &v.StartedAt, &v.CompletedAt, &v.CancelledAt, &v.FromPlace, &v.ToPlace)
	if err != nil {
		return v, err
	}
	if v.MaxSeats < v.Seats {
		v.MaxSeats = v.Seats
	}
	v.ShareURL = interstateShareURL(v.ShareCode)
	rows, err := q.Query(ctx, `SELECT id::text,name,phone_e164,seats,note,status,source,boarded_at IS NOT NULL,created_at,expires_at
		FROM interstate_bookings WHERE trip_id=$1::uuid AND status<>'removed' ORDER BY created_at,id`, tripID)
	if err != nil {
		return v, err
	}
	defer rows.Close()
	v.Bookings = []interstateBookingView{}
	for rows.Next() {
		var b interstateBookingView
		var phone string
		if err = rows.Scan(&b.ID, &b.Name, &phone, &b.Seats, &b.Note, &b.Status, &b.Source, &b.Boarded, &b.CreatedAt, &b.ExpiresAt); err != nil {
			return v, err
		}
		b.PhoneMasked = maskInterstatePhone(phone)
		v.Bookings = append(v.Bookings, b)
		if b.Status == "confirmed" {
			v.SeatsBooked += b.Seats
			if b.Boarded {
				v.BoardedSeats += b.Seats
			}
		}
	}
	if err = rows.Err(); err != nil {
		return v, err
	}
	v.SeatsLeft = max(v.Seats-v.SeatsBooked, 0)
	v.Full = v.SeatsBooked >= v.Seats
	v.CashExpectedNaira = v.SeatsBooked * v.PriceNaira
	v.CashInHandNaira = v.BoardedSeats * v.PriceNaira
	return v, nil
}

type interstateAPI struct {
	pool         *pgxpool.Pool
	resolvePlace func(context.Context, string) (agent.Place, error)
	now          func() time.Time
}

func (a *interstateAPI) clock() time.Time {
	if a.now != nil {
		return a.now()
	}
	return time.Now()
}

func registerInterstateRoutes(group *gin.RouterGroup, pool *pgxpool.Pool) {
	if pool == nil {
		return
	}
	a := &interstateAPI{pool: pool}
	a.register(group)
}

func (a *interstateAPI) register(group *gin.RouterGroup) {
	group.POST("/t/:trackingCode", a.saveLinkIntent)
	d := group.Group("/driver/interstate", gatewayauth.RequireRole("driver"))
	d.GET("/demand", a.demand)
	d.GET("/config", a.placeConfig)
	d.GET("/places", a.places)
	d.POST("/places/resolve", a.resolvePlacePoint)
	d.GET("/trip", a.liveTrip)
	d.POST("/trips", a.create)
	d.GET("/trips/:tripID", a.trip)
	d.PATCH("/trips/:tripID", a.edit)
	d.POST("/trips/:tripID/requests/close", func(c *gin.Context) { a.setRequestsOpen(c, false) })
	d.POST("/trips/:tripID/requests/open", func(c *gin.Context) { a.setRequestsOpen(c, true) })
	d.POST("/trips/:tripID/bookings", func(c *gin.Context) {
		driverError(c, 410, "interstate_request_required", "Riders request seats from the posted trip. Accept their request to book.")
	})
	d.POST("/trips/:tripID/requests/:bookingID/accept", a.answerRequest(true))
	d.POST("/trips/:tripID/requests/:bookingID/decline", a.answerRequest(false))
	d.DELETE("/trips/:tripID/bookings/:bookingID", a.removeBooking)
	d.POST("/trips/:tripID/cancel", a.cancel)
	d.POST("/trips/:tripID/boarding", a.boarding)
	d.POST("/trips/:tripID/start", a.start)
	d.POST("/trips/:tripID/complete", a.complete)
	d.POST("/trips/:tripID/feedback", a.feedback)
	d.GET("/trips/:tripID/contact/:bookingID", a.contact)
	r := group.Group("/rider/interstate", gatewayauth.RequireRole("rider"))
	r.GET("/seats", a.riderSeats)
	r.GET("/seats/:bookingID", a.riderSeats)
	r.GET("/seats/:bookingID/contact", a.riderContact)
	r.GET("/trips", a.riderTrips)
	r.GET("/shared/:code", a.riderSharedTrip)
	r.GET("/link-intent", a.pendingLinkIntent)
	r.DELETE("/link-intent/:intentID", a.dismissLinkIntent)
	r.GET("/config", a.placeConfig)
	r.POST("/trips/:tripID/requests", a.requestSeats)
	r.DELETE("/requests/:bookingID", a.withdrawRequest)
	r.POST("/seats/:bookingID/cancel", a.cancelSeat)
	r.POST("/seats/:bookingID/reconfirm", a.reconfirmSeat)
}

func (a *interstateAPI) demand(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	type route struct {
		Route         string `json:"route"`
		FromCity      string `json:"fromCity"`
		ToCity        string `json:"toCity"`
		SeatNaira     int    `json:"seatNaira"`
		RidersWaiting int    `json:"ridersWaiting"`
	}
	type window struct {
		Label  string  `json:"label"`
		Routes []route `json:"routes"`
	}
	now := a.clock()
	windows := make([]window, 0, len(interstateDemandWindows))
	for _, w := range interstateDemandWindows {
		out := window{Label: w.Label}
		for _, r := range w.Routes {
			out.Routes = append(out.Routes, route{r.From + " → " + r.To, r.From, r.To, r.SeatNaira, interstateRidersWaiting(r.From, r.To, now)})
		}
		sort.SliceStable(out.Routes, func(i, j int) bool { return out.Routes[i].RidersWaiting > out.Routes[j].RidersWaiting })
		windows = append(windows, out)
	}
	heroData(c, gin.H{"windows": windows})
}

func (a *interstateAPI) liveTrip(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	ctx := c.Request.Context()
	var id string
	err := a.pool.QueryRow(ctx, `SELECT id::text FROM interstate_trips WHERE driver_id=$1::uuid AND status IN ('open','started')`, driverID(c)).Scan(&id)
	if err == nil {
		var v interstateTripView
		if v, err = readInterstateTrip(ctx, a.pool, id, driverID(c)); err == nil {
			heroData(c, v)
			return
		}
	}
	if errors.Is(err, pgx.ErrNoRows) {
		driverError(c, 404, "interstate_trip_not_found", "You have no trip posted.")
		return
	}
	interstateFail(c, err)
}

func (a *interstateAPI) trip(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	if uuid.Validate(c.Param("tripID")) != nil {
		driverError(c, 404, "interstate_trip_not_found", "This trip was not found.")
		return
	}
	v, err := readInterstateTrip(c.Request.Context(), a.pool, c.Param("tripID"), driverID(c))
	if err != nil {
		interstateFail(c, err)
		return
	}
	heroData(c, v)
}

func readInterstatePolicy(ctx context.Context, q scheduleDB) (interstatePolicy, error) {
	p, err := readSchedulePolicy(ctx, q)
	if err != nil || p.Interstate == nil {
		return interstatePolicy{}, err
	}
	return *p.Interstate, nil
}

func interstateDriverFirstName(ctx context.Context, q interstateDB, driver string) (string, error) {
	var name string
	err := q.QueryRow(ctx, `SELECT COALESCE(
		NULLIF(split_part(btrim((SELECT ip.first_name FROM driver_identity_profiles ip WHERE ip.driver_id=$1::uuid)),' ',1),''),
		NULLIF(split_part(btrim((SELECT p.display_name FROM driver_profiles p WHERE p.driver_id=$1::uuid)),' ',1),''),
		'Your driver')`, driver).Scan(&name)
	return name, err
}

func validInterstatePoint(s string) bool {
	n := len([]rune(strings.TrimSpace(s)))
	return n >= 2 && n <= 120
}

func (a *interstateAPI) checkDeparture(at time.Time, policy interstatePolicy) error {
	now := a.clock()
	if at.Before(now.Add(time.Duration(policy.MinNotice) * time.Minute)) {
		hours := (policy.MinNotice + 59) / 60
		return &interstateProblem{400, "interstate_departure_too_soon", fmt.Sprintf("Leave at least %d hours from now.", hours)}
	}
	if at.After(now.Add(interstateMaxAdvance)) {
		return &interstateProblem{400, "interstate_departure_too_far", "Post trips up to 60 days ahead."}
	}
	return nil
}

func validInterstatePrice(p int) bool {
	return p >= interstateMinPrice && p <= interstateMaxPrice && p%interstatePriceStep == 0
}

func (a *interstateAPI) create(c *gin.Context) {
	var b struct {
		FromCity       string    `json:"fromCity"`
		FromPlaceID    string    `json:"fromPlaceId"`
		ToPlaceID      string    `json:"toPlaceId"`
		ToCity         string    `json:"toCity"`
		FromPoint      string    `json:"fromPoint"`
		ToPoint        string    `json:"toPoint"`
		FromArea       string    `json:"fromArea"`
		ToArea         string    `json:"toArea"`
		DepartAt       time.Time `json:"departAt"`
		Seats          int       `json:"seats"`
		PriceNaira     int       `json:"priceNaira"`
		ReturnOfTripID string    `json:"returnOfTripId"`
	}
	if c.ShouldBindJSON(&b) != nil {
		driverError(c, 400, "invalid_interstate_trip", "Check the trip details and try again.")
		return
	}
	from, okFrom := interstateCity(b.FromCity)
	to, okTo := interstateCity(b.ToCity)
	if !okFrom || !okTo || !interstateRouteAllowed(from, to) {
		driverError(c, 400, "interstate_route_unavailable", "Interstate trips run between Lagos and Enugu, Benin, Owerri, Ibadan or Abeokuta.")
		return
	}
	if !validInterstatePoint(b.FromPoint) || !validInterstatePoint(b.ToPoint) || len([]rune(b.FromArea)) > 120 || len([]rune(b.ToArea)) > 120 {
		driverError(c, 400, "invalid_interstate_points", "Add a pickup and drop-off point riders can find.")
		return
	}
	fromPlace, placeErr := a.meetingPoint(c.Request.Context(), from, b.FromPlaceID, b.FromPoint, b.FromArea)
	if placeErr != nil {
		interstateFail(c, placeErr)
		return
	}
	toPlace, placeErr := a.meetingPoint(c.Request.Context(), to, b.ToPlaceID, b.ToPoint, b.ToArea)
	if placeErr != nil {
		interstateFail(c, placeErr)
		return
	}
	b.FromPoint = fromPlace.Name
	b.ToPoint = toPlace.Name
	b.FromArea = fromPlace.Address
	b.ToArea = toPlace.Address
	if len([]rune(b.FromArea)) > 120 {
		b.FromArea = string([]rune(b.FromArea)[:120])
	}
	if len([]rune(b.ToArea)) > 120 {
		b.ToArea = string([]rune(b.ToArea)[:120])
	}
	if !validInterstatePrice(b.PriceNaira) {
		driverError(c, 400, "invalid_interstate_price", "Set a seat price from ₦1,000, in steps of ₦500.")
		return
	}
	if b.ReturnOfTripID != "" && uuid.Validate(b.ReturnOfTripID) != nil {
		driverError(c, 400, "invalid_interstate_trip", "Check the trip details and try again.")
		return
	}
	ctx := c.Request.Context()
	driver := driverID(c)
	tx, err := a.pool.Begin(ctx)
	if err != nil {
		interstateFail(c, err)
		return
	}
	defer tx.Rollback(ctx)
	policy, err := readInterstatePolicy(ctx, tx)
	if err != nil {
		interstateFail(c, err)
		return
	}
	if !policy.Enabled {
		driverError(c, 403, "interstate_closed", "Interstate trips are not open yet.")
		return
	}
	if err = a.checkDeparture(b.DepartAt, policy); err != nil {
		interstateFail(c, err)
		return
	}
	var eligible bool
	if err = tx.QueryRow(ctx, `SELECT COALESCE((SELECT eligible_to_drive FROM driver_eligibility WHERE driver_id=$1::uuid),FALSE)`, driver).Scan(&eligible); err != nil {
		interstateFail(c, err)
		return
	}
	if !eligible {
		driverError(c, 403, "interstate_not_eligible", "Interstate trips are for approved car drivers.")
		return
	}
	var vehicle *string
	maxSeats := interstateDefaultSeats
	var recorded *int
	err = tx.QueryRow(ctx, `SELECT id::text,passenger_seats FROM driver_vehicles WHERE driver_id=$1::uuid`, driver).Scan(&vehicle, &recorded)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		interstateFail(c, err)
		return
	}
	if recorded != nil {
		maxSeats = *recorded
	}
	maxSeats = min(maxSeats, interstateMaxSeats)
	if b.Seats < 1 || b.Seats > maxSeats {
		driverError(c, 400, "invalid_interstate_seats", fmt.Sprintf("Offer 1 to %d seats.", maxSeats))
		return
	}
	var returnOf *string
	if b.ReturnOfTripID != "" {
		var owned bool
		if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM interstate_trips WHERE id=$1::uuid AND driver_id=$2::uuid)`, b.ReturnOfTripID, driver).Scan(&owned); err != nil {
			interstateFail(c, err)
			return
		}
		if owned {
			returnOf = &b.ReturnOfTripID
		}
	}
	if err = saveInterstatePlace(ctx, tx, driver, from, fromPlace); err != nil {
		interstateFail(c, err)
		return
	}
	if err = saveInterstatePlace(ctx, tx, driver, to, toPlace); err != nil {
		interstateFail(c, err)
		return
	}
	first, err := interstateDriverFirstName(ctx, tx, driver)
	if err != nil {
		interstateFail(c, err)
		return
	}
	id := uuid.NewString()
	inserted := false
	for attempt := 0; attempt < 5 && !inserted; attempt++ {
		code, codeErr := newInterstateShareCode(first)
		if codeErr != nil {
			interstateFail(c, codeErr)
			return
		}
		tag, insErr := tx.Exec(ctx, `INSERT INTO interstate_trips(id,driver_id,vehicle_id,from_city,to_city,from_point,to_point,from_area,to_area,depart_at,seats,price_naira,share_code,return_of_trip_id)
			VALUES($1::uuid,$2::uuid,$3::uuid,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14::uuid) ON CONFLICT(share_code) DO NOTHING`,
			id, driver, vehicle, from, to, strings.TrimSpace(b.FromPoint), strings.TrimSpace(b.ToPoint), strings.TrimSpace(b.FromArea), strings.TrimSpace(b.ToArea), b.DepartAt.UTC(), b.Seats, b.PriceNaira, code, returnOf)
		if insErr != nil {
			interstateFail(c, insErr)
			return
		}
		inserted = tag.RowsAffected() == 1
	}
	if !inserted {
		interstateFail(c, errors.New("no free interstate share code"))
		return
	}
	if _, err = tx.Exec(ctx, `UPDATE interstate_trips SET from_place=$2,to_place=$3 WHERE id=$1::uuid`, id, interstatePlaceJSON(fromPlace), interstatePlaceJSON(toPlace)); err != nil {
		interstateFail(c, err)
		return
	}
	v, err := readInterstateTrip(ctx, tx, id, driver)
	if err == nil {
		err = tx.Commit(ctx)
	}
	if err != nil {
		interstateFail(c, err)
		return
	}
	c.JSON(201, gin.H{"data": v})
}

// lockedInterstateTrip is the row a mutation works on, locked for update.
type lockedInterstateTrip struct {
	ID, Driver, Status, FromCity, ToCity, FromPoint string
	DepartAt                                        time.Time
	Seats, PriceNaira                               int
	Revision                                        int64
	StartedAt, CompletedAt, CancelledAt             *time.Time
}

func interstateRevision(c *gin.Context, body int64) int64 {
	if body > 0 {
		return body
	}
	var q int64
	_, _ = fmt.Sscan(c.Query("revision"), &q)
	return q
}

// mutate locks the driver's trip, checks its status and revision, runs fn,
// bumps the revision and returns the new snapshot.
func (a *interstateAPI) mutate(c *gin.Context, revision int64, allowed []string, fn func(context.Context, pgx.Tx, *lockedInterstateTrip) error) {
	if uuid.Validate(c.Param("tripID")) != nil {
		driverError(c, 404, "interstate_trip_not_found", "This trip was not found.")
		return
	}
	ctx := c.Request.Context()
	tx, err := a.pool.Begin(ctx)
	if err != nil {
		interstateFail(c, err)
		return
	}
	defer tx.Rollback(ctx)
	var t lockedInterstateTrip
	err = tx.QueryRow(ctx, `SELECT id::text,driver_id::text,status,from_city,to_city,from_point,depart_at,seats,price_naira,revision,started_at,completed_at,cancelled_at
		FROM interstate_trips WHERE id=$1::uuid AND driver_id=$2::uuid FOR UPDATE`, c.Param("tripID"), driverID(c)).
		Scan(&t.ID, &t.Driver, &t.Status, &t.FromCity, &t.ToCity, &t.FromPoint, &t.DepartAt, &t.Seats, &t.PriceNaira, &t.Revision, &t.StartedAt, &t.CompletedAt, &t.CancelledAt)
	if err != nil {
		interstateFail(c, err)
		return
	}
	statusOK := false
	for _, s := range allowed {
		statusOK = statusOK || s == t.Status
	}
	if !statusOK {
		driverError(c, 409, "interstate_trip_"+t.Status, interstateStatusMessage(t.Status))
		return
	}
	if revision > 0 && revision != t.Revision {
		driverError(c, 409, "interstate_stale", "This trip changed. Refresh and try again.")
		return
	}
	if err = fn(ctx, tx, &t); err != nil {
		interstateFail(c, err)
		return
	}
	if _, err = tx.Exec(ctx, `UPDATE interstate_trips SET revision=revision+1,updated_at=NOW() WHERE id=$1::uuid`, t.ID); err != nil {
		interstateFail(c, err)
		return
	}
	v, err := readInterstateTrip(ctx, tx, t.ID, t.Driver)
	if err == nil {
		err = tx.Commit(ctx)
	}
	if err != nil {
		interstateFail(c, err)
		return
	}
	heroData(c, v)
}

func interstateStatusMessage(status string) string {
	switch status {
	case "started":
		return "This trip has started."
	case "completed":
		return "This trip is finished."
	case "cancelled":
		return "This trip was cancelled."
	}
	return "This trip has not started yet."
}

func (a *interstateAPI) edit(c *gin.Context) {
	var b struct {
		Revision    int64      `json:"revision"`
		FromPlaceID *string    `json:"fromPlaceId"`
		ToPlaceID   *string    `json:"toPlaceId"`
		FromPoint   *string    `json:"fromPoint"`
		ToPoint     *string    `json:"toPoint"`
		FromArea    *string    `json:"fromArea"`
		ToArea      *string    `json:"toArea"`
		DepartAt    *time.Time `json:"departAt"`
		Seats       *int       `json:"seats"`
		PriceNaira  *int       `json:"priceNaira"`
	}
	if c.ShouldBindJSON(&b) != nil {
		driverError(c, 400, "invalid_interstate_trip", "Check the trip details and try again.")
		return
	}
	a.mutate(c, b.Revision, []string{"open"}, func(ctx context.Context, tx pgx.Tx, t *lockedInterstateTrip) error {
		if b.FromPoint != nil || b.FromPlaceID != nil || b.FromArea != nil {
			id, typed, typedArea := "", "", ""
			if b.FromPlaceID != nil {
				id = *b.FromPlaceID
			}
			if b.FromPoint != nil {
				typed = *b.FromPoint
			}
			if b.FromArea != nil {
				typedArea = *b.FromArea
			}
			var city string
			if err := tx.QueryRow(ctx, `SELECT from_city FROM interstate_trips WHERE id=$1::uuid`, t.ID).Scan(&city); err != nil {
				return err
			}
			p, err := a.meetingPoint(ctx, city, id, typed, typedArea)
			if err != nil {
				return err
			}
			if _, err = tx.Exec(ctx, `UPDATE interstate_trips SET from_place=$2,from_point=$3 WHERE id=$1::uuid`, t.ID, interstatePlaceJSON(p), p.Name); err != nil {
				return err
			}
			b.FromPoint = &p.Name
			area := string([]rune(p.Address)[:min(len([]rune(p.Address)), 120)])
			b.FromArea = &area
			if err = saveInterstatePlace(ctx, tx, t.Driver, city, p); err != nil {
				return err
			}
		}
		if b.ToPoint != nil || b.ToPlaceID != nil || b.ToArea != nil {
			id, typed, typedArea := "", "", ""
			if b.ToPlaceID != nil {
				id = *b.ToPlaceID
			}
			if b.ToPoint != nil {
				typed = *b.ToPoint
			}
			if b.ToArea != nil {
				typedArea = *b.ToArea
			}
			var city string
			if err := tx.QueryRow(ctx, `SELECT to_city FROM interstate_trips WHERE id=$1::uuid`, t.ID).Scan(&city); err != nil {
				return err
			}
			p, err := a.meetingPoint(ctx, city, id, typed, typedArea)
			if err != nil {
				return err
			}
			if _, err = tx.Exec(ctx, `UPDATE interstate_trips SET to_place=$2,to_point=$3 WHERE id=$1::uuid`, t.ID, interstatePlaceJSON(p), p.Name); err != nil {
				return err
			}
			b.ToPoint = &p.Name
			area := string([]rune(p.Address)[:min(len([]rune(p.Address)), 120)])
			b.ToArea = &area
			if err = saveInterstatePlace(ctx, tx, t.Driver, city, p); err != nil {
				return err
			}
		}
		for _, p := range []*string{b.FromPoint, b.ToPoint} {
			if p != nil && !validInterstatePoint(*p) {
				return &interstateProblem{400, "invalid_interstate_points", "Add a pickup and drop-off point riders can find."}
			}
		}
		for _, p := range []*string{b.FromArea, b.ToArea} {
			if p != nil && len([]rune(*p)) > 120 {
				return &interstateProblem{400, "invalid_interstate_points", "Keep the area under 120 characters."}
			}
		}
		if b.PriceNaira != nil && !validInterstatePrice(*b.PriceNaira) {
			return &interstateProblem{400, "invalid_interstate_price", "Set a seat price from ₦1,000, in steps of ₦500."}
		}
		timeChanged := b.DepartAt != nil && !b.DepartAt.Equal(t.DepartAt)
		if timeChanged {
			policy, err := readInterstatePolicy(ctx, tx)
			if err != nil {
				return err
			}
			if err = a.checkDeparture(*b.DepartAt, policy); err != nil {
				return err
			}
		}
		if b.Seats != nil {
			var booked, maxSeats int
			if err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT SUM(seats) FROM interstate_bookings WHERE trip_id=$1::uuid AND status='confirmed'),0),
				LEAST(COALESCE((SELECT v.passenger_seats FROM interstate_trips t JOIN driver_vehicle_records v ON v.id=t.vehicle_id WHERE t.id=$1::uuid),$2),$3)`,
				t.ID, interstateDefaultSeats, interstateMaxSeats).Scan(&booked, &maxSeats); err != nil {
				return err
			}
			maxSeats = max(maxSeats, t.Seats)
			if *b.Seats < max(booked, 1) || *b.Seats > maxSeats {
				return &interstateProblem{400, "invalid_interstate_seats", fmt.Sprintf("Offer %d to %d seats. %s are booked.", max(booked, 1), maxSeats, interstateSeatsLabel(booked))}
			}
		}
		pointChanged := b.FromPoint != nil && strings.TrimSpace(*b.FromPoint) != t.FromPoint
		var departAt *time.Time
		if b.DepartAt != nil {
			at := b.DepartAt.UTC()
			departAt = &at
		}
		trim := func(p *string) *string {
			if p == nil {
				return nil
			}
			s := strings.TrimSpace(*p)
			return &s
		}
		if _, err := tx.Exec(ctx, `UPDATE interstate_trips SET from_point=COALESCE($2,from_point),to_point=COALESCE($3,to_point),from_area=COALESCE($4,from_area),
			to_area=COALESCE($5,to_area),depart_at=COALESCE($6,depart_at),seats=COALESCE($7,seats),price_naira=COALESCE($8,price_naira),
			reminder_sent_at=CASE WHEN $6::timestamptz IS NULL THEN reminder_sent_at ELSE NULL END WHERE id=$1::uuid`,
			t.ID, trim(b.FromPoint), trim(b.ToPoint), trim(b.FromArea), trim(b.ToArea), departAt, b.Seats, b.PriceNaira); err != nil {
			return err
		}
		if !timeChanged && !pointChanged {
			return nil
		}
		// A response applies to the departure and meeting point the Rider saw.
		if _, err := tx.Exec(ctx, `UPDATE interstate_bookings SET reconfirmed_at=NULL WHERE trip_id=$1::uuid AND status='confirmed'`, t.ID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE interstate_trips SET reminder_sent_at=NULL WHERE id=$1::uuid`, t.ID); err != nil {
			return err
		}
		var at time.Time
		var point string
		if err := tx.QueryRow(ctx, `SELECT depart_at,from_point FROM interstate_trips WHERE id=$1::uuid`, t.ID).Scan(&at, &point); err != nil {
			return err
		}
		return notifyInterstateRiders(ctx, tx, t.ID, t.Revision+1, "", "changed", "Your interstate trip changed",
			fmt.Sprintf("Now leaving %s from %s.", formatInterstateDeparture(at), point))
	})
}

func (a *interstateAPI) setRequestsOpen(c *gin.Context, open bool) {
	var b struct {
		Revision int64 `json:"revision"`
	}
	_ = c.ShouldBindJSON(&b)
	a.mutate(c, b.Revision, []string{"open"}, func(ctx context.Context, tx pgx.Tx, t *lockedInterstateTrip) error {
		_, err := tx.Exec(ctx, `UPDATE interstate_trips SET requests_open=$2 WHERE id=$1::uuid`, t.ID, open)
		return err
	})
}

func (a *interstateAPI) removeBooking(c *gin.Context) {
	booking := c.Param("bookingID")
	if uuid.Validate(booking) != nil {
		driverError(c, 404, "interstate_booking_not_found", "This booking was not found.")
		return
	}
	a.mutate(c, interstateRevision(c, 0), []string{"open"}, func(ctx context.Context, tx pgx.Tx, t *lockedInterstateTrip) error {
		tag, err := tx.Exec(ctx, `UPDATE interstate_bookings SET status='removed',boarded_at=NULL,updated_at=NOW() WHERE id=$1::uuid AND trip_id=$2::uuid AND status='confirmed'`, booking, t.ID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return &interstateProblem{404, "interstate_booking_not_found", "This booking was not found."}
		}
		first, err := interstateDriverFirstName(ctx, tx, t.Driver)
		if err != nil {
			return err
		}
		return notifyInterstateRiders(ctx, tx, t.ID, t.Revision+1, booking, "removed", "Your interstate seat was removed",
			fmt.Sprintf("%s removed your seat to %s. Call them if this is a mistake.", first, t.ToCity))
	})
}

func (a *interstateAPI) cancel(c *gin.Context) {
	var b struct {
		Revision int64 `json:"revision"`
	}
	_ = c.ShouldBindJSON(&b)
	a.mutate(c, b.Revision, []string{"open"}, func(ctx context.Context, tx pgx.Tx, t *lockedInterstateTrip) error {
		// Notify while the bookings are still confirmed, then cancel them.
		first, err := interstateDriverFirstName(ctx, tx, t.Driver)
		if err != nil {
			return err
		}
		if err = notifyInterstateRiders(ctx, tx, t.ID, t.Revision+1, "", "cancelled", "Your interstate trip was cancelled",
			fmt.Sprintf("%s cancelled the trip from %s to %s on %s.", first, t.FromCity, t.ToCity, formatInterstateDeparture(t.DepartAt))); err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `UPDATE interstate_bookings SET status='cancelled',updated_at=NOW() WHERE trip_id=$1::uuid AND status IN ('confirmed','requested','accepted')`, t.ID); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE interstate_trips SET status='cancelled',cancelled_at=NOW(),requests_open=FALSE WHERE id=$1::uuid`, t.ID)
		return err
	})
}

// onTripDay reports whether boarding may begin: from the start of the
// departure day in Lagos.
func (a *interstateAPI) onTripDay(departAt time.Time) bool {
	d := departAt.In(lagosTime)
	dayStart := time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, lagosTime)
	return !a.clock().Before(dayStart)
}

func (a *interstateAPI) boarding(c *gin.Context) {
	var b struct {
		Revision  int64  `json:"revision"`
		BookingID string `json:"bookingId"`
		Boarded   bool   `json:"boarded"`
	}
	if c.ShouldBindJSON(&b) != nil || uuid.Validate(b.BookingID) != nil {
		driverError(c, 400, "invalid_interstate_booking", "Choose a booking.")
		return
	}
	a.mutate(c, b.Revision, []string{"open", "started"}, func(ctx context.Context, tx pgx.Tx, t *lockedInterstateTrip) error {
		if !a.onTripDay(t.DepartAt) {
			return &interstateProblem{409, "interstate_not_trip_day", "Tick riders in on the day of the trip."}
		}
		tag, err := tx.Exec(ctx, `UPDATE interstate_bookings SET boarded_at=CASE WHEN $3 THEN COALESCE(boarded_at,NOW()) END,updated_at=NOW()
			WHERE id=$1::uuid AND trip_id=$2::uuid AND status='confirmed'`, b.BookingID, t.ID, b.Boarded)
		if err == nil && tag.RowsAffected() == 0 {
			err = &interstateProblem{404, "interstate_booking_not_found", "This booking was not found."}
		}
		return err
	})
}

func (a *interstateAPI) start(c *gin.Context) {
	var b struct {
		Revision int64 `json:"revision"`
	}
	_ = c.ShouldBindJSON(&b)
	a.mutate(c, b.Revision, []string{"open"}, func(ctx context.Context, tx pgx.Tx, t *lockedInterstateTrip) error {
		if !a.onTripDay(t.DepartAt) {
			return &interstateProblem{409, "interstate_not_trip_day", "Start the trip on the day you leave."}
		}
		if _, err := tx.Exec(ctx, `UPDATE interstate_trips SET status='started',started_at=NOW(),requests_open=FALSE WHERE id=$1::uuid`, t.ID); err != nil {
			return err
		}
		first, err := interstateDriverFirstName(ctx, tx, t.Driver)
		if err != nil {
			return err
		}
		return notifyInterstateRiders(ctx, tx, t.ID, t.Revision+1, "", "started", "Your interstate trip has started",
			fmt.Sprintf("%s is on the way to %s.", first, t.ToCity))
	})
}

func (a *interstateAPI) complete(c *gin.Context) {
	var b struct {
		Revision int64 `json:"revision"`
	}
	_ = c.ShouldBindJSON(&b)
	a.mutate(c, b.Revision, []string{"started"}, func(ctx context.Context, tx pgx.Tx, t *lockedInterstateTrip) error {
		_, err := tx.Exec(ctx, `UPDATE interstate_trips SET status='completed',completed_at=NOW() WHERE id=$1::uuid`, t.ID)
		if err != nil {
			return err
		}
		return notifyInterstateRiders(ctx, tx, t.ID, t.Revision+1, "", "completed", "Your interstate trip is complete", fmt.Sprintf("Your trip to %s is complete.", t.ToCity))
	})
}

func (a *interstateAPI) feedback(c *gin.Context) {
	var b struct {
		Revision int64 `json:"revision"`
		Rating   int   `json:"rating"`
	}
	if c.ShouldBindJSON(&b) != nil || b.Rating < 1 || b.Rating > 3 {
		driverError(c, 400, "invalid_interstate_feedback", "Pick one of the three answers.")
		return
	}
	a.mutate(c, b.Revision, []string{"completed"}, func(ctx context.Context, tx pgx.Tx, t *lockedInterstateTrip) error {
		_, err := tx.Exec(ctx, `INSERT INTO interstate_trip_feedback(trip_id,driver_id,rating)VALUES($1::uuid,$2::uuid,$3)
			ON CONFLICT(trip_id) DO UPDATE SET rating=EXCLUDED.rating,created_at=NOW()`, t.ID, t.Driver, b.Rating)
		return err
	})
}

// contact gives the driver one booking's phone number for a call, from the
// moment it is booked until 24 hours after the trip ends.
func (a *interstateAPI) contact(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	if uuid.Validate(c.Param("tripID")) != nil || uuid.Validate(c.Param("bookingID")) != nil {
		driverError(c, 404, "interstate_booking_not_found", "This booking was not found.")
		return
	}
	var phone string
	err := a.pool.QueryRow(c.Request.Context(), `SELECT b.phone_e164 FROM interstate_bookings b JOIN interstate_trips t ON t.id=b.trip_id
		WHERE b.id=$1::uuid AND t.id=$2::uuid AND t.driver_id=$3::uuid AND b.status IN ('confirmed','requested')
		AND COALESCE(t.completed_at,t.cancelled_at,'infinity'::timestamptz)>$4`, c.Param("bookingID"), c.Param("tripID"), driverID(c), a.clock().Add(-interstateContactAfter)).Scan(&phone)
	if errors.Is(err, pgx.ErrNoRows) {
		driverError(c, 404, "interstate_booking_not_found", "This booking was not found.")
		return
	}
	if err != nil {
		interstateFail(c, err)
		return
	}
	heroData(c, gin.H{"phone": phone})
}

type interstateRiderSeat struct {
	BookingReference string     `json:"bookingReference"`
	VehicleName      string     `json:"vehicleName"`
	VehiclePlate     string     `json:"vehiclePlate"`
	Rating           *float64   `json:"rating"`
	CompletedTrips   int        `json:"completedTrips"`
	CompletedAt      *time.Time `json:"completedAt,omitempty"`
	ReconfirmedAt    *time.Time `json:"reconfirmedAt,omitempty"`
	RequestedAt      time.Time  `json:"requestedAt"`
	AcceptedAt       *time.Time `json:"acceptedAt,omitempty"`
	ID               string     `json:"id"`
	TripID           string     `json:"tripId"`
	DepartAt         time.Time  `json:"departAt"`
	FromCity         string     `json:"fromCity"`
	ToCity           string     `json:"toCity"`
	FromPoint        string     `json:"fromPoint"`
	ToPoint          string     `json:"toPoint"`
	DriverFirstName  string     `json:"driverFirstName"`
	PriceNaira       int        `json:"priceNaira"`
	Seats            int        `json:"seats"`
	Status           string     `json:"status"`
	TripStatus       string     `json:"tripStatus"`
}

// riderSeats lists upcoming seats booked with the rider's verified phone.
func (a *interstateAPI) riderSeats(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	bookingID := c.Param("bookingID")
	if bookingID != "" && uuid.Validate(bookingID) != nil {
		driverError(c, 404, "interstate_booking_not_found", "This booking was not found.")
		return
	}
	rows, err := a.pool.Query(c.Request.Context(), `SELECT b.id::text,t.id::text,t.depart_at,t.from_city,t.to_city,t.from_point,t.to_point,
		COALESCE(NULLIF(split_part(btrim(ip.first_name),' ',1),''),NULLIF(split_part(btrim(p.display_name),' ',1),''),'Your driver'),
		t.price_naira,b.seats,b.status,t.status,b.created_at,b.accepted_at,b.reconfirmed_at,
 COALESCE((SELECT NULLIF(btrim(concat_ws(' ',v.color,v.make,v.model)),'') FROM driver_vehicles v WHERE v.driver_id=t.driver_id),''),
 COALESCE((SELECT v.plate FROM driver_vehicles v WHERE v.driver_id=t.driver_id),''),
 (SELECT ROUND(AVG(r.rating)::numeric,1)::float8 FROM trip_ratings r JOIN trips rt ON rt.id=r.trip_id WHERE r.subject_id=t.driver_id AND r.actor_id=rt.rider_id AND rt.assigned_driver_id=t.driver_id AND rt.status='completed'),
 (SELECT COUNT(*) FROM trips WHERE assigned_driver_id=t.driver_id AND status='completed'),t.completed_at,b.booking_reference
		FROM users u
		JOIN interstate_bookings b ON (b.rider_id=u.id OR (b.rider_id IS NULL AND b.phone_e164=u.phone_e164)) AND ($2<>'' OR b.status IN ('confirmed','requested','declined','expired'))
		JOIN interstate_trips t ON t.id=b.trip_id AND ($2<>'' OR t.status IN ('open','started'))
		LEFT JOIN driver_profiles p ON p.driver_id=t.driver_id
		LEFT JOIN driver_identity_profiles ip ON ip.driver_id=t.driver_id
		WHERE u.id=$1::uuid AND u.active AND u.phone_verified_at IS NOT NULL AND COALESCE(u.phone_e164,'')<>'' AND t.driver_id<>u.id AND ($2='' OR b.id::text=$2)
		ORDER BY t.depart_at,b.id LIMIT 20`, riderAccountOwner(c), bookingID)
	if err != nil {
		interstateFail(c, err)
		return
	}
	defer rows.Close()
	seats := []interstateRiderSeat{}
	for rows.Next() {
		var s interstateRiderSeat
		if err = rows.Scan(&s.ID, &s.TripID, &s.DepartAt, &s.FromCity, &s.ToCity, &s.FromPoint, &s.ToPoint, &s.DriverFirstName, &s.PriceNaira, &s.Seats, &s.Status, &s.TripStatus, &s.RequestedAt, &s.AcceptedAt, &s.ReconfirmedAt, &s.VehicleName, &s.VehiclePlate, &s.Rating, &s.CompletedTrips, &s.CompletedAt, &s.BookingReference); err != nil {
			interstateFail(c, err)
			return
		}
		seats = append(seats, s)
	}
	if err = rows.Err(); err != nil {
		interstateFail(c, err)
		return
	}
	if bookingID != "" && len(seats) == 0 {
		driverError(c, 404, "interstate_booking_not_found", "This booking was not found.")
		return
	}
	heroData(c, gin.H{"seats": seats})
}

// notifyInterstateRiders sends an event to every active rider whose verified
// phone matches a confirmed booking on the trip (or only bookingID, when
// set). Riders without the app get nothing; the driver calls them.
func notifyInterstateRiders(ctx context.Context, tx pgx.Tx, tripID string, revision int64, bookingID, kind, title, message string) error {
	rows, err := tx.Query(ctx, `SELECT b.id::text,u.id::text FROM interstate_bookings b
		JOIN users u ON (b.rider_id=u.id OR (b.rider_id IS NULL AND u.phone_e164=b.phone_e164)) AND u.active AND u.phone_verified_at IS NOT NULL AND 'rider'=ANY(u.roles)
		JOIN interstate_trips t ON t.id=b.trip_id AND t.driver_id<>u.id
		WHERE b.trip_id=$1::uuid AND ($2='' OR b.id::text=$2) AND ((b.status='confirmed' OR (b.status='requested' AND $3 IN ('changed','cancelled'))) OR ($2<>'' AND b.status IN ('removed','declined','expired','cancelled')))`, tripID, bookingID, kind)
	if err != nil {
		return err
	}
	type recipient struct{ booking, rider string }
	var recipients []recipient
	for rows.Next() {
		var r recipient
		if err = rows.Scan(&r.booking, &r.rider); err != nil {
			rows.Close()
			return err
		}
		recipients = append(recipients, r)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}
	for _, r := range recipients {
		data, _ := json.Marshal(map[string]any{"audience": "rider", "bookingId": r.booking, "tripId": tripID, "title": title, "message": message, "refreshInterstateSeats": true})
		if _, err = messaging.AppendEventTx(ctx, tx, r.rider, fmt.Sprintf("interstate:%s:%d:%s:%s", tripID, revision, kind, r.booking), "interstate.event."+kind, data); err != nil {
			return err
		}
	}
	return nil
}

// StartInterstateJobs sends the day-before reminders and closes trips that
// were never started or never marked done.
func StartInterstateJobs(ctx context.Context, pool *pgxpool.Pool) {
	go func() {
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for {
			if err := RunInterstateJobsOnce(ctx, pool, time.Now()); err != nil {
				logs.L().Warnw("Interstate jobs failed", "error", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

func RunInterstateJobsOnce(ctx context.Context, pool *pgxpool.Pool, now time.Time) error {
	if _, err := pool.Exec(ctx, `DELETE FROM interstate_link_intents WHERE expires_at<=$1`, now); err != nil {
		return err
	}
	for i := 0; i < 100; i++ {
		found, err := expireInterstateRequests(ctx, pool, now)
		if err != nil {
			return err
		}
		if !found {
			break
		}
	}

	if _, err := pool.Exec(ctx, `UPDATE interstate_trips SET status='cancelled',cancelled_at=$1,requests_open=FALSE,revision=revision+1,updated_at=$1
		WHERE status='open' AND depart_at<$2`, now, now.Add(-interstateStaleOpen)); err != nil {
		return err
	}
	if _, err := pool.Exec(ctx, `UPDATE interstate_trips SET status='completed',completed_at=$1,revision=revision+1,updated_at=$1
		WHERE status='started' AND started_at<$2`, now, now.Add(-interstateStaleStarted)); err != nil {
		return err
	}
	for i := 0; i < 100; i++ {
		found, err := sendInterstateReminder(ctx, pool, now)
		if err != nil || !found {
			return err
		}
	}
	return nil
}

func sendInterstateReminder(ctx context.Context, pool *pgxpool.Pool, now time.Time) (bool, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	var t lockedInterstateTrip
	err = tx.QueryRow(ctx, `SELECT id::text,driver_id::text,to_city,from_point,depart_at,revision FROM interstate_trips
		WHERE status='open' AND reminder_sent_at IS NULL AND depart_at>$1 AND depart_at<=$2
		ORDER BY depart_at,id LIMIT 1 FOR UPDATE SKIP LOCKED`, now, now.Add(interstateReminderLead)).Scan(&t.ID, &t.Driver, &t.ToCity, &t.FromPoint, &t.DepartAt, &t.Revision)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if _, err = tx.Exec(ctx, `UPDATE interstate_trips SET reminder_sent_at=$2 WHERE id=$1::uuid`, t.ID, now); err != nil {
		return false, err
	}
	var booked int
	if err = tx.QueryRow(ctx, `SELECT COALESCE(SUM(seats),0) FROM interstate_bookings WHERE trip_id=$1::uuid AND status='confirmed'`, t.ID).Scan(&booked); err != nil {
		return false, err
	}
	first, err := interstateDriverFirstName(ctx, tx, t.Driver)
	if err != nil {
		return false, err
	}
	when := formatInterstateDeparture(t.DepartAt)
	if err = notifyInterstateRiders(ctx, tx, t.ID, t.Revision, "", "reminder", "Your interstate trip is coming up",
		fmt.Sprintf("Meet %s at %s before %s. Pay cash as you board.", first, t.FromPoint, when)); err != nil {
		return false, err
	}
	data, _ := json.Marshal(map[string]any{"audience": "driver", "tripId": t.ID,
		"title":   "Your interstate trip is coming up",
		"message": fmt.Sprintf("%s booked. Meet your riders at %s before %s and collect cash as they board.", interstateSeatsLabel(booked), t.FromPoint, when)})
	if _, err = messaging.AppendEventTx(ctx, tx, t.Driver, fmt.Sprintf("interstate:%s:%d:reminder:driver", t.ID, t.Revision), "interstate.event.reminder", data); err != nil {
		return false, err
	}
	return true, tx.Commit(ctx)
}
