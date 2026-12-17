package handler

import (
	"encoding/json"
	"errors"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/luxipha/heyGo_backend/shared/contracts"
	"strings"
	"time"
)

// Explicit projections keep contact details and arbitrary delivery drafts out of the directory.
const workspaceRideSQL = `SELECT t.id,'ride'::text kind,t.created_at sort_at,t.created_at occurs_at,t.status state,t.market_code market,
 t.rider_id,t.assigned_driver_id driver_id,CASE WHEN $8 THEN NULLIF(BTRIM(rp.display_name),'') END person,
 CASE WHEN $9 THEN d.name END driver,COALESCE(f.pickup_metadata->>'address',f.pickup_metadata->>'name') pickup,
 COALESCE(f.destination_metadata->>'address',f.destination_metadata->>'name') dropoff,
 ROUND(f.total_fare_minor)::bigint fare_kobo,NULL::text payment_method,NULL::text payment_status,
 t.status IN('pending','assigned','accepted','arrived','started') live,t.status='completed' done,t.status='cancelled' cancelled,
 EXISTS(SELECT 1 FROM trip_settlements s WHERE s.trip_id=t.id AND s.status='disputed') attention,
 jsonb_build_object('packageSlug',f.package_slug) extra
 FROM trips t JOIN ride_fares f ON f.id=t.ride_fare_id LEFT JOIN rider_profiles rp ON rp.rider_id=t.rider_id LEFT JOIN drivers d ON d.id=t.assigned_driver_id
 WHERE NOT EXISTS(SELECT 1 FROM delivery_jobs j WHERE j.trip_id=t.id)`
const workspacePackageSQL = `SELECT t.id,'package'::text,j.created_at,j.created_at,
 CASE WHEN j.stage='searching' AND t.status IN('accepted','arrived') THEN 'assigned' WHEN t.status='cancelled' THEN 'cancelled' ELSE j.stage END,t.market_code,
 t.rider_id,COALESCE(t.assigned_driver_id,j.claimed_driver_id),CASE WHEN $8 THEN q.draft->>'senderName' END,CASE WHEN $9 THEN d.name END,
 COALESCE(q.draft#>>'{pickup,address}',q.draft#>>'{pickup,name}'),COALESCE(q.draft#>>'{dropoff,address}',q.draft#>>'{dropoff,name}'),
 q.fare_kobo,j.payment_method,CASE WHEN p.verified_at IS NOT NULL THEN p.status ELSE NULL END,
 t.status<>'cancelled' AND j.stage IN('searching','scheduled','collected','returning'),j.stage='delivered',t.status='cancelled',
 EXISTS(SELECT 1 FROM delivery_issues i WHERE i.trip_id=t.id AND i.status='open') OR (j.stage='searching' AND t.assigned_driver_id IS NULL AND j.created_at<now()-interval '5 minutes'),
 jsonb_build_object('size',q.draft->>'size','stage',j.stage,'revision',j.version+t.version)
 FROM delivery_jobs j JOIN trips t ON t.id=j.trip_id JOIN delivery_quotes q ON q.id=j.quote_id LEFT JOIN delivery_payments p ON p.trip_id=t.id LEFT JOIN drivers d ON d.id=COALESCE(t.assigned_driver_id,j.claimed_driver_id)`
const workspaceInterstateSQL = `SELECT i.id,'interstate'::text,i.created_at,i.depart_at,i.status,NULL::text,NULL::uuid,i.driver_id,NULL::text,CASE WHEN $9 THEN d.name END,
 i.from_city||' · '||i.from_point,i.to_city||' · '||i.to_point,i.price_naira::bigint*100,'cash'::text,NULL::text,
 i.status IN('open','started'),i.status='completed',i.status='cancelled',FALSE,
 jsonb_build_object('seats',i.seats,'bookedSeats',(SELECT COALESCE(SUM(b.seats),0) FROM interstate_bookings b WHERE b.trip_id=i.id AND b.status='confirmed'),'requestsOpen',i.requests_open)
 FROM interstate_trips i LEFT JOIN drivers d ON d.id=i.driver_id`

func (a *adminAPI) tripWorkspace(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if !adminHasPermission(c, permissionTripRead) {
		driverError(c, 403, "admin_permission_denied", "Trips access is required")
		return
	}
	kind, view, period := c.DefaultQuery("kind", "all"), c.DefaultQuery("view", "all"), c.DefaultQuery("period", "all")
	if !map[string]bool{"all": true, "ride": true, "package": true, "interstate": true}[kind] || !map[string]bool{"all": true, "live": true, "attention": true, "completed": true, "cancelled": true}[view] || !map[string]bool{"all": true, "today": true, "week": true}[period] || len(c.Query("q")) > 200 || len(c.Query("market")) > 80 || len(c.Query("payment")) > 80 {
		driverError(c, 400, "invalid_trip_filters", "Select valid trip filters")
		return
	}
	limit, at, id, ok := staffPage(c)
	if !ok {
		return
	}
	var hasInterstate bool
	if e := a.pool.QueryRow(c.Request.Context(), `SELECT to_regclass('interstate_trips') IS NOT NULL`).Scan(&hasInterstate); e != nil {
		driverError(c, 503, "trips_unavailable", "Trips are unavailable")
		return
	}
	source := workspaceRideSQL + " UNION ALL " + workspacePackageSQL
	unavailable := []string{}
	if hasInterstate {
		source += " UNION ALL " + workspaceInterstateSQL
	} else {
		unavailable = append(unavailable, "interstate")
	}
	// The same snapshot powers counts and rows; cursor limits do not change aggregates.
	sql := `WITH source AS (` + source + `),dated AS(SELECT * FROM source WHERE ($3='all' OR occurs_at >= CASE WHEN $3='today' THEN date_trunc('day',now() AT TIME ZONE 'Africa/Lagos') AT TIME ZONE 'Africa/Lagos' ELSE now()-interval '7 days' END) AND ($3='all' OR occurs_at<CASE WHEN $3='today' THEN (date_trunc('day',now() AT TIME ZONE 'Africa/Lagos')+interval '1 day') AT TIME ZONE 'Africa/Lagos' ELSE now() END)),filtered AS(SELECT * FROM dated WHERE ($1='all' OR kind=$1) AND ($10='' OR market=$10) AND ($11='' OR payment_method=$11) AND ($4='' OR strpos(lower(id::text||' '||COALESCE(person,'')||' '||COALESCE(driver,'')||' '||COALESCE(pickup,'')||' '||COALESCE(dropoff,'')),lower($4))>0)),selected AS(SELECT * FROM filtered WHERE ($2='all' OR ($2='live' AND live) OR ($2='attention' AND attention) OR ($2='completed' AND done) OR ($2='cancelled' AND cancelled))),paged AS(SELECT * FROM selected WHERE ($5::timestamptz IS NULL OR (sort_at,id)<($5,$6::uuid)) ORDER BY sort_at DESC,id DESC LIMIT $7)
 SELECT jsonb_build_object('markets',COALESCE((SELECT jsonb_agg(market ORDER BY market) FROM (SELECT DISTINCT market FROM dated WHERE market IS NOT NULL) m),'[]'::jsonb),'paymentMethods',COALESCE((SELECT jsonb_agg(payment_method ORDER BY payment_method) FROM (SELECT DISTINCT payment_method FROM dated WHERE payment_method IS NOT NULL) m),'[]'::jsonb),'counts',(SELECT jsonb_build_object('all',COUNT(*),'ride',COUNT(*) FILTER(WHERE kind='ride'),'package',COUNT(*) FILTER(WHERE kind='package'),'interstate',COUNT(*) FILTER(WHERE kind='interstate')) FROM dated),
 'summary',(SELECT jsonb_build_object('total',COUNT(*),'live',COUNT(*) FILTER(WHERE live),'completed',COUNT(*) FILTER(WHERE done),'cancelled',COUNT(*) FILTER(WHERE cancelled),'attention',COUNT(*) FILTER(WHERE attention),'fareKobo',COALESCE(SUM(CASE WHEN kind='interstate' THEN fare_kobo*(extra->>'bookedSeats')::bigint ELSE fare_kobo END),0)) FROM filtered),
 'matched',(SELECT COUNT(*) FROM selected),'items',COALESCE((SELECT jsonb_agg(jsonb_build_object('id',id,'kind',kind,'createdAt',sort_at,'when',occurs_at,'status',state,'market',market,'riderId',rider_id,'driverId',driver_id,'person',person,'driver',driver,'pickup',pickup,'dropoff',dropoff,'fareKobo',fare_kobo,'paymentMethod',payment_method,'paymentStatus',payment_status,'attention',attention,'extra',extra) ORDER BY sort_at DESC,id DESC) FROM paged),'[]'::jsonb))`
	var raw []byte
	e := a.pool.QueryRow(c.Request.Context(), sql, kind, view, period, strings.TrimSpace(c.Query("q")), at, id, limit+1, adminHasPermission(c, permissionRiderRead), adminHasPermission(c, permissionDriverRead), strings.TrimSpace(c.Query("market")), strings.TrimSpace(c.Query("payment"))).Scan(&raw)
	if e != nil {
		driverError(c, 503, "trips_unavailable", "Trips are unavailable")
		return
	}
	var data map[string]json.RawMessage
	if json.Unmarshal(raw, &data) != nil {
		driverError(c, 503, "trips_unavailable", "Trips are unavailable")
		return
	}
	var items []struct {
		ID        string    `json:"id"`
		CreatedAt time.Time `json:"createdAt"`
	}
	_ = json.Unmarshal(data["items"], &items)
	var next *string
	if len(items) > limit {
		var rows []json.RawMessage
		_ = json.Unmarshal(data["items"], &rows)
		data["items"], _ = json.Marshal(rows[:limit])
		v := encodeDriverTripHistoryCursor(driverTripHistoryCursor{OccurredAt: items[limit-1].CreatedAt, ID: items[limit-1].ID})
		next = &v
	}
	data["unavailableProducts"], _ = json.Marshal(unavailable)
	c.JSON(200, contracts.APIResponse{Data: data, Meta: contracts.APIMeta{NextCursor: next}})
}

func (a *adminAPI) staffInterstateTrip(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if !adminHasPermission(c, permissionTripRead) {
		driverError(c, 403, "admin_permission_denied", "Trips access is required")
		return
	}
	id := c.Param("tripID")
	if uuid.Validate(id) != nil {
		driverError(c, 400, "invalid_trip_id", "Valid trip ID is required")
		return
	}
	var driver string
	e := a.pool.QueryRow(c.Request.Context(), `SELECT driver_id::text FROM interstate_trips WHERE id=$1::uuid`, id).Scan(&driver)
	if errors.Is(e, pgx.ErrNoRows) {
		driverError(c, 404, "trip_not_found", "Trip was not found")
		return
	}
	if e != nil {
		driverError(c, 503, "trips_unavailable", "Trip is unavailable")
		return
	}
	var trip json.RawMessage
	e = a.pool.QueryRow(c.Request.Context(), `SELECT jsonb_build_object(
 'id',i.id,'status',i.status,'createdAt',i.created_at,'departAt',i.depart_at,
 'fromCity',i.from_city,'fromPoint',i.from_point,'toCity',i.to_city,'toPoint',i.to_point,
 'priceNaira',i.price_naira,'seats',i.seats,'requestsOpen',i.requests_open,
 'seatsBooked',inventory.booked,'seatsLeft',GREATEST(i.seats-inventory.booked,0),
 'bookings',COALESCE((SELECT jsonb_agg(jsonb_build_object('id',b.id,'seats',b.seats,'status',b.status,
 'name',CASE WHEN $2 THEN b.name ELSE 'Rider' END,
 'phoneMasked',CASE WHEN $2 THEN '•••• '||right(b.phone_e164,4) ELSE 'Hidden' END,
 'note',CASE WHEN $2 THEN b.note ELSE '' END,'source',b.source,'boardedAt',b.boarded_at,'createdAt',b.created_at)
 ORDER BY b.created_at,b.id) FROM interstate_bookings b WHERE b.trip_id=i.id),'[]'::jsonb))
 FROM interstate_trips i CROSS JOIN LATERAL(SELECT COALESCE(SUM(b.seats),0) AS booked FROM interstate_bookings b WHERE b.trip_id=i.id AND b.status='confirmed')inventory
 WHERE i.id=$1::uuid`, id, adminHasPermission(c, permissionRiderRead)).Scan(&trip)
	if e != nil {
		driverError(c, 503, "trips_unavailable", "Trip is unavailable")
		return
	}
	c.JSON(200, contracts.APIResponse{Data: gin.H{"trip": trip, "driverId": driver}})
}

func (a *adminAPI) workspaceTripExists(c *gin.Context) (string, string, bool) {
	id, kind := c.Param("tripID"), c.DefaultQuery("kind", "ride")
	if uuid.Validate(id) != nil || !(kind == "ride" || kind == "package" || kind == "interstate") {
		driverError(c, 400, "invalid_trip_id", "Select a valid trip")
		return "", "", false
	}
	sql := `SELECT EXISTS(SELECT 1 FROM trips WHERE id=$1::uuid)`
	if kind == "interstate" {
		sql = `SELECT EXISTS(SELECT 1 FROM interstate_trips WHERE id=$1::uuid)`
	} else if kind == "package" {
		sql = `SELECT EXISTS(SELECT 1 FROM delivery_jobs WHERE trip_id=$1::uuid)`
	} else {
		sql = `SELECT EXISTS(SELECT 1 FROM trips t WHERE id=$1::uuid AND NOT EXISTS(SELECT 1 FROM delivery_jobs j WHERE j.trip_id=t.id))`
	}
	var exists bool
	if e := a.pool.QueryRow(c.Request.Context(), sql, id).Scan(&exists); e != nil {
		driverError(c, 503, "trips_unavailable", "Trip is unavailable")
		return "", "", false
	}
	if !exists {
		driverError(c, 404, "trip_not_found", "Trip was not found")
		return "", "", false
	}
	return id, kind, true
}
func (a *adminAPI) tripStaffNotes(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if !adminHasPermission(c, permissionTripRead) {
		driverError(c, 403, "admin_permission_denied", "Trips access is required")
		return
	}
	id, kind, ok := a.workspaceTripExists(c)
	if !ok {
		return
	}
	limit, at, cursor, ok := staffPage(c)
	if !ok {
		return
	}
	rows, e := a.pool.Query(c.Request.Context(), `SELECT a.id::text,a.details->>'body',COALESCE(u.username,'Staff'),a.created_at FROM admin_audit a LEFT JOIN admin_users u ON u.id=a.admin_id WHERE a.action='trip.note_added' AND a.target_type=$1 AND a.target_id=$2 AND ($3::timestamptz IS NULL OR (a.created_at,a.id)<($3,$4::uuid)) ORDER BY a.created_at DESC,a.id DESC LIMIT $5`, "trip."+kind, id, at, cursor, limit+1)
	if e != nil {
		driverError(c, 503, "notes_unavailable", "Staff notes are unavailable")
		return
	}
	defer rows.Close()
	items := []gin.H{}
	var lastTime time.Time
	var lastID string
	for rows.Next() {
		var noteID, body, author string
		var created time.Time
		if e = rows.Scan(&noteID, &body, &author, &created); e != nil {
			driverError(c, 503, "notes_unavailable", "Staff notes are unavailable")
			return
		}
		items = append(items, gin.H{"id": noteID, "body": body, "author": author, "createdAt": created})
		if len(items) == limit {
			lastTime = created
			lastID = noteID
		}
	}
	if rows.Err() != nil {
		driverError(c, 503, "notes_unavailable", "Staff notes are unavailable")
		return
	}
	var next *string
	if len(items) > limit {
		items = items[:limit]
		v := encodeDriverTripHistoryCursor(driverTripHistoryCursor{OccurredAt: lastTime, ID: lastID})
		next = &v
	}
	c.JSON(200, contracts.APIResponse{Data: items, Meta: contracts.APIMeta{NextCursor: next}})
}
func (a *adminAPI) addTripStaffNote(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if !adminHasPermission(c, permissionTripRead) || !adminHasPermission(c, permissionSupportWrite) {
		driverError(c, 403, "admin_permission_denied", "Trips and Support management access are required")
		return
	}
	var b struct {
		Body string `json:"body"`
	}
	if c.ShouldBindJSON(&b) != nil || len(strings.TrimSpace(b.Body)) < 1 || len(b.Body) > 2000 {
		driverError(c, 400, "invalid_note", "Enter a note of up to 2000 characters")
		return
	}
	id, kind, ok := a.workspaceTripExists(c)
	if !ok {
		return
	}
	noteID := uuid.New()
	payload, _ := json.Marshal(gin.H{"body": strings.TrimSpace(b.Body)})
	var at time.Time
	e := a.pool.QueryRow(c.Request.Context(), `INSERT INTO admin_audit(id,admin_id,action,target_type,target_id,details,before_state,after_state) VALUES($1,$2::uuid,'trip.note_added',$3,$4,$5::jsonb,'{}','{}') RETURNING created_at`, noteID, currentAdmin(c).ID, "trip."+kind, id, payload).Scan(&at)
	if e != nil {
		driverError(c, 503, "note_not_saved", "The note could not be saved")
		return
	}
	c.JSON(201, contracts.APIResponse{Data: gin.H{"id": noteID, "body": strings.TrimSpace(b.Body), "createdAt": at}})
}
