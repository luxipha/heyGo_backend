package handler

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	gatewayauth "github.com/luxipha/heyGo_backend/services/api-gateway/auth"
	grpcclient "github.com/luxipha/heyGo_backend/services/api-gateway/grpc-client"
	"github.com/luxipha/heyGo_backend/shared/contracts"
	"github.com/luxipha/heyGo_backend/shared/driverstate"
	"github.com/luxipha/heyGo_backend/shared/messaging"
	driverpb "github.com/luxipha/heyGo_backend/shared/proto/driver"
	"github.com/luxipha/heyGo_backend/shared/storage"
)

type driverAPI struct {
	pool  *pgxpool.Pool
	files storage.ObjectStore
}

func registerDriverRoutes(authenticated *gin.RouterGroup, pool *pgxpool.Pool, files storage.ObjectStore) {
	api := &driverAPI{pool: pool, files: files}
	authenticated.POST("/routes/driver", gatewayauth.RequireRole("driver"), api.route)
	driver := authenticated.Group("/driver", gatewayauth.RequireRole("driver"))
	driver.GET("/logistics-eligibility", api.logisticsEligibility)
	driver.GET("/logistics-profile", api.logisticsProfile)
	driver.PUT("/logistics-profile", api.putLogisticsProfile)
	driver.GET("/ride-preferences", api.ridePreferences)
	driver.PATCH("/ride-preferences/auto-accept", api.toggleAutoAccept)
	driver.GET("/home-destination", api.homeDestination)
	driver.POST("/home-destination/resolve", api.resolveHomeDestination)
	driver.PUT("/home-destination", api.saveHomeDestination)
	driver.PATCH("/home-destination", api.toggleHomeDestination)
	driver.PUT("/ride-preferences", api.putRidePreferences)
	driver.GET("/profile", api.profile)
	driver.PATCH("/profile", api.updateProfile)
	driver.GET("/vehicles", api.vehicles)
	driver.POST("/vehicles", api.addVehicle)
	driver.PUT("/vehicles/:vehicleID/active", api.activateVehicle)
	driver.GET("/vehicle", withVehicleScope(pool, api.vehicle))
	driver.GET("/vehicle/photos", withInitialVehicleScope(pool, api.ownVehiclePhotos, true))
	driver.POST("/vehicle/photos/uploads", withInitialVehicleScope(pool, api.reserveOwnVehiclePhoto, true))
	driver.POST("/vehicle/photos", withInitialVehicleScope(pool, api.submitOwnVehiclePhoto, true))
	driver.PATCH("/vehicle", withVehicleScope(pool, api.updateVehicle))
	driver.PUT("/vehicle-package", api.updatePackage)
	driver.GET("/onboarding", api.onboarding)
	driver.GET("/identity", api.identity)
	driver.PUT("/identity", api.updateIdentity)
	driver.GET("/two-factor", api.twoFactorStatus)
	driver.PUT("/two-factor", api.setTwoFactor)
	driver.GET("/document-pin", api.documentPINStatus)
	driver.PUT("/document-pin", api.setDocumentPIN)
	driver.POST("/documents/:id/view", api.viewApprovedDocument)
	driver.GET("/documents", withVehicleScope(pool, api.documents))
	driver.POST("/documents/uploads", api.withInitialDocumentVehicleScope())
	driver.POST("/documents", withVehicleScope(pool, api.submitDocument))
	driver.POST("/documents/:id/resubmit", withVehicleScope(pool, api.submitDocument))
	driver.GET("/inspection", withVehicleScope(pool, api.inspection))
	driver.GET("/dashboard", api.dashboard)
	driver.GET("/earnings", api.earnings)
	driver.GET("/operating-balance", api.operatingBalance)
	driver.GET("/operating-balance/transactions", api.operatingBalanceTransactions)
	driver.POST("/operating-balance/topups", api.createOperatingTopup)
	driver.GET("/operating-balance/topups/:id", api.operatingTopup)
	driver.GET("/refunds/:id", api.driverRefund)
	driver.POST("/refunds/:id/destination", api.supplyRefundDestination)
	driver.POST("/availability", api.availability)
	driver.GET("/trips", api.tripHistory)
	driver.GET("/reviews", api.driverReviews)
	driver.GET("/performance", api.driverPerformance)
	registerDriverSafetyContactRoutes(driver, api)
	registerDriverNotificationRoutes(driver, api)
	registerDriverPrivacyRoutes(driver, api)
	driver.GET("/trips/active", api.activeTrip)
	driver.GET("/trips/active-jobs", api.activeJobs)
	driver.GET("/trips/:tripID", api.tripDetail)
	driver.GET("/trips/:tripID/contact", api.tripRiderContact)
	driver.GET("/trips/:tripID/receipt", api.tripReceipt)
	driver.GET("/trips/:tripID/settlement", api.tripSettlement)
	driver.POST("/trips/:tripID/settlement/confirm", api.confirmTripSettlement)
	driver.POST("/trips/:tripID/settlement/disputes", api.disputeTripSettlement)
	registerNoShowDriverRoutes(driver, api)
	driver.GET("/events", api.events)
}

func driverID(ctx *gin.Context) string {
	user, _ := gatewayauth.CurrentUser(ctx)
	return user.ID
}

func driverError(ctx *gin.Context, status int, code, message string) {
	ctx.JSON(status, contracts.APIErrorResponse{Error: contracts.APIError{Code: code, Message: message}})
}

func (a *driverAPI) ensureProfile(ctx *gin.Context) bool {
	_, err := a.vehicleDB(ctx).Exec(ctx.Request.Context(), `INSERT INTO driver_profiles(driver_id) VALUES($1::UUID) ON CONFLICT DO NOTHING`, driverID(ctx))
	if err != nil {
		driverError(ctx, http.StatusServiceUnavailable, "driver_profile_unavailable", "Driver profile is unavailable")
		return false
	}
	return true
}

func (a *driverAPI) profile(ctx *gin.Context) {
	if !a.ensureProfile(ctx) {
		return
	}
	var name, photo, portraitKey, adminStatus, adminReason string
	err := a.vehicleDB(ctx).QueryRow(ctx.Request.Context(), `SELECT COALESCE(NULLIF(BTRIM(CONCAT_WS(' ',ip.first_name,ip.last_name)),''),p.display_name),p.photo_url,COALESCE((SELECT d.storage_key FROM driver_documents d WHERE d.driver_id=p.driver_id AND d.type='driver_picture' AND d.status='approved' AND p.manual_verification_status='approved' ORDER BY d.submitted_at DESC,d.id DESC LIMIT 1),''),CASE WHEN p.suspended THEN 'suspended' ELSE p.admin_status END,CASE WHEN p.suspended THEN p.suspension_reason ELSE p.admin_reason END FROM driver_profiles p LEFT JOIN driver_identity_profiles ip ON ip.driver_id=p.driver_id WHERE p.driver_id=$1::UUID`, driverID(ctx)).Scan(&name, &photo, &portraitKey, &adminStatus, &adminReason)
	if err != nil {
		driverError(ctx, http.StatusServiceUnavailable, "driver_profile_unavailable", "Driver profile is unavailable")
		return
	}
	// Only the approved portrait is suitable for profile display. Identity evidence stays private.
	if portraitKey != "" && a.files != nil {
		if signed, err := a.files.PresignGet(ctx.Request.Context(), portraitKey, time.Hour); err == nil {
			photo = signed
		}
	}
	ctx.Header("Cache-Control", "private, no-store")
	ctx.JSON(http.StatusOK, contracts.APIResponse{Data: gin.H{"displayName": name, "photoUrl": photo, "adminStatus": adminStatus, "adminReason": adminReason}})
}

func (a *driverAPI) updateProfile(ctx *gin.Context) {
	var body struct {
		DisplayName *string `json:"displayName"`
	}
	if err := ctx.ShouldBindJSON(&body); err != nil || body.DisplayName == nil || strings.TrimSpace(*body.DisplayName) == "" || len(*body.DisplayName) > 120 {
		driverError(ctx, http.StatusBadRequest, "invalid_profile", "A display name of at most 120 characters is required")
		return
	}
	if !a.ensureProfile(ctx) {
		return
	}
	_, err := a.vehicleDB(ctx).Exec(ctx.Request.Context(), `UPDATE driver_profiles SET display_name=$2,admin_status='pending',admin_reason='',admin_reviewed_at=NULL,updated_at=NOW() WHERE driver_id=$1::UUID`, driverID(ctx), strings.TrimSpace(*body.DisplayName))
	if err != nil {
		driverError(ctx, http.StatusServiceUnavailable, "driver_profile_unavailable", "Driver profile could not be updated")
		return
	}
	if err := a.markOffline(ctx); err != nil {
		driverError(ctx, http.StatusServiceUnavailable, "availability_unavailable", "Driver availability could not be updated")
		return
	}
	a.profile(ctx)
}

func (a *driverAPI) vehicle(ctx *gin.Context) {
	var data json.RawMessage
	err := a.vehicleDB(ctx).QueryRow(ctx.Request.Context(), `SELECT jsonb_build_object('vehicleId',v.id,'isActive',v.is_active,'approvalStatus',v.approval_status,'packageSlug',v.package_slug,'make',v.make,'model',v.model,'year',v.model_year,'color',v.color,'plate',v.plate,'reviewStatus',v.review_status,'reviewReason',v.review_reason,'catalogueModelId',v.catalogue_model_id,'passengerSeats',v.passenger_seats,'workingAc',v.working_ac,'findings',v.findings,'vehicleRevision',v.inspection_revision,'inspectionStatus',COALESCE((SELECT CASE WHEN i.vehicle_revision=v.inspection_revision THEN i.status ELSE 'required' END FROM driver_inspections i WHERE i.driver_id=v.driver_id ORDER BY i.created_at DESC,i.id DESC LIMIT 1),'required'),'bodyType',m.body_type,'variant',m.variant,'categories',COALESCE((SELECT jsonb_agg(jsonb_build_object('id',c.id,'slug',c.slug,'name',c.name,'passengers',c.passengers) ORDER BY c.name) FROM ride_categories c WHERE driver_category_eligible(v.driver_id,c.slug)),'[]'::JSONB)) FROM driver_vehicles v LEFT JOIN vehicle_catalogue m ON m.id=v.catalogue_model_id WHERE v.driver_id=$1::UUID`, driverID(ctx)).Scan(&data)
	if errors.Is(err, pgx.ErrNoRows) {
		ctx.JSON(http.StatusOK, contracts.APIResponse{Data: gin.H{"packageSlug": "", "make": "", "model": "", "year": nil, "color": "", "plate": "", "reviewStatus": "required"}})
		return
	}
	if err != nil {
		driverError(ctx, http.StatusServiceUnavailable, "vehicle_unavailable", "Vehicle is unavailable")
		return
	}
	var projection map[string]any
	if json.Unmarshal(data, &projection) != nil {
		driverError(ctx, 503, "vehicle_unavailable", "Vehicle unavailable")
		return
	}
	projection["photos"] = []gin.H{}
	if projection["reviewStatus"] == "approved" && projection["inspectionStatus"] == "completed" {
		revision := int64(projection["vehicleRevision"].(float64))
		photos, e := signedVehiclePhotos(ctx, a.vehicleDB(ctx), a.files, driverID(ctx), revision)
		if e != nil {
			driverError(ctx, 503, "vehicle_photos_unavailable", "Vehicle photos could not be loaded")
			return
		}
		filtered := []gin.H{}
		for _, photo := range photos {
			if photo["angle"] == "front" {
				filtered = append(filtered, photo)
			}
		}
		projection["photos"] = filtered
	}
	ctx.Header("Cache-Control", "no-store")
	ctx.JSON(http.StatusOK, contracts.APIResponse{Data: projection})
}

func validPackage(value string) bool {
	switch value {
	case "bike", "auto", "sedan", "suv":
		return true
	}
	return false
}

func (a *driverAPI) updatePackage(ctx *gin.Context) {
	driverError(ctx, http.StatusForbidden, "category_assigned_by_review", "Vehicle category is assigned by the review team after inspection")
}

func (a *driverAPI) updateVehicle(ctx *gin.Context) {
	var body struct {
		Make  string `json:"make"`
		Model string `json:"model"`
		Year  *int   `json:"year"`
		Color string `json:"color"`
		Plate string `json:"plate"`
	}
	vehicleType, err := partnerVehicleType(ctx.Request.Context(), a.vehicleDB(ctx), driverID(ctx))
	if err != nil {
		driverError(ctx, http.StatusServiceUnavailable, "vehicle_unavailable", "Vehicle could not be updated")
		return
	}
	if ctx.ShouldBindJSON(&body) != nil || strings.TrimSpace(body.Make) == "" || strings.TrimSpace(body.Model) == "" || len(body.Plate) > 30 || body.Year == nil || *body.Year < 1900 || *body.Year > time.Now().Year()+1 {
		driverError(ctx, http.StatusBadRequest, "invalid_vehicle", "Make, model, year, and plate are required")
		return
	}
	// A bicycle usually has no number plate, so it is optional there.
	if strings.TrimSpace(body.Plate) == "" && vehicleType != driverstate.VehicleBicycle {
		driverError(ctx, http.StatusBadRequest, "invalid_vehicle", "Make, model, year, and plate are required")
		return
	}
	if !a.ensureProfile(ctx) {
		return
	}
	if !inactiveVehicleOnly(ctx) {
		var busy bool
		e := a.vehicleDB(ctx).QueryRow(ctx.Request.Context(), `SELECT online_requested OR available OR status<>'offline' OR EXISTS(SELECT 1 FROM trips WHERE assigned_driver_id=$1::uuid AND status IN ('accepted','arrived','started')) OR EXISTS(SELECT 1 FROM driver_assignments WHERE driver_id=$1::uuid AND status='offered') FROM drivers WHERE id=$1::uuid FOR UPDATE`, driverID(ctx)).Scan(&busy)
		if e != nil && e != pgx.ErrNoRows {
			reviewFailure(ctx)
			return
		}
		if busy {
			driverError(ctx, 409, "vehicle_edit_busy", "Go offline and finish your trip or offer before editing the active vehicle")
			return
		}
	}
	_, err = a.vehicleDB(ctx).Exec(ctx.Request.Context(), `INSERT INTO driver_vehicle_records(driver_id) SELECT $1::uuid WHERE selected_driver_vehicle($1::uuid) IS NULL ON CONFLICT(driver_id) WHERE is_active DO NOTHING`, driverID(ctx))
	if err == nil {
		_, err = a.vehicleDB(ctx).Exec(ctx.Request.Context(), `UPDATE driver_vehicles SET make=$2,model=$3,model_year=$4,color=$5,plate=$6,inspection_revision=inspection_revision+1,review_status='pending',approval_status='pending',review_reason='',reviewed_at=NULL,updated_at=NOW() WHERE driver_id=$1::uuid`, driverID(ctx), strings.TrimSpace(body.Make), strings.TrimSpace(body.Model), *body.Year, strings.TrimSpace(body.Color), strings.TrimSpace(body.Plate))
	}
	if err != nil {
		driverError(ctx, http.StatusServiceUnavailable, "vehicle_unavailable", "Vehicle could not be updated")
		return
	}
	if err := a.invalidateApproval(ctx); err != nil {
		driverError(ctx, http.StatusServiceUnavailable, "review_unavailable", "Driver review state could not be updated")
		return
	}
	a.vehicle(ctx)
}

func (a *driverAPI) markOffline(ctx *gin.Context) error {
	_, err := a.vehicleDB(ctx).Exec(ctx.Request.Context(), `UPDATE drivers SET status=CASE WHEN status='on_trip' THEN status ELSE 'offline' END,available=FALSE,online_requested=FALSE,updated_at=NOW() WHERE id=$1::UUID`, driverID(ctx))
	return err
}

func (a *driverAPI) invalidateApproval(ctx *gin.Context) error {
	_, err := a.vehicleDB(ctx).Exec(ctx.Request.Context(), `UPDATE driver_vehicles SET approval_status='pending',approved_at=NULL WHERE driver_id=$1::uuid`, driverID(ctx))
	if err != nil {
		return err
	}
	if inactiveVehicleOnly(ctx) {
		return nil
	}
	return a.markOffline(ctx)
}

func (a *driverAPI) onboarding(ctx *gin.Context) {
	state, err := driverstate.Read(ctx.Request.Context(), a.vehicleDB(ctx), driverID(ctx))
	if err != nil {
		driverError(ctx, http.StatusServiceUnavailable, "onboarding_unavailable", "Onboarding status is unavailable")
		return
	}
	ctx.JSON(http.StatusOK, contracts.APIResponse{Data: state})
}

type documentData struct {
	ID          *string    `json:"id"`
	Type        string     `json:"type"`
	Status      string     `json:"status"`
	Reason      string     `json:"reason"`
	SubmittedAt *time.Time `json:"submittedAt"`
	VerifiedAt  *time.Time `json:"verifiedAt"`
	ExpiresAt   *time.Time `json:"expiresAt"`
}

func (a *driverAPI) documents(ctx *gin.Context) {
	user, _ := gatewayauth.CurrentUser(ctx)
	var manualStatus, manualReason string
	var manualVerifiedAt *time.Time
	if err := a.vehicleDB(ctx).QueryRow(ctx.Request.Context(), `SELECT CASE WHEN manual_verification_status='pending' AND NOT EXISTS(SELECT 1 FROM driver_identity_profiles ip WHERE ip.driver_id=driver_profiles.driver_id) THEN 'required' ELSE manual_verification_status END,manual_verification_reason,manual_verified_at FROM driver_profiles WHERE driver_id=$1::UUID`, user.ID).Scan(&manualStatus, &manualReason, &manualVerifiedAt); err != nil {
		driverError(ctx, http.StatusServiceUnavailable, "documents_unavailable", "Documents are unavailable")
		return
	}
	result := []documentData{{Type: "manual_identity", Status: manualStatus, Reason: manualReason, VerifiedAt: manualVerifiedAt}}
	rows, err := a.vehicleDB(ctx).Query(ctx.Request.Context(), `SELECT DISTINCT ON (type) id::TEXT,type,
		CASE WHEN status='approved' AND expires_at IS NOT NULL AND expires_at<=NOW() THEN 'expired' ELSE status END,
		rejection_reason,submitted_at,reviewed_at,expires_at
		FROM driver_documents WHERE driver_id=$1::UUID ORDER BY type,submitted_at DESC,id DESC`, user.ID)
	if err != nil {
		driverError(ctx, http.StatusServiceUnavailable, "documents_unavailable", "Documents are unavailable")
		return
	}
	documents := map[string]documentData{}
	for rows.Next() {
		var doc documentData
		if err := rows.Scan(&doc.ID, &doc.Type, &doc.Status, &doc.Reason, &doc.SubmittedAt, &doc.VerifiedAt, &doc.ExpiresAt); err != nil {
			rows.Close()
			driverError(ctx, http.StatusServiceUnavailable, "documents_unavailable", "Documents are unavailable")
			return
		}
		documents[doc.Type] = doc
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		driverError(ctx, http.StatusServiceUnavailable, "documents_unavailable", "Documents are unavailable")
		return
	}
	rows.Close()
	for _, kind := range []string{"driver_license", "vehicle_license", "roadworthiness", "auto_insurance", "hackney_permit"} {
		if doc, ok := documents[kind]; ok {
			result = append(result, doc)
		} else {
			result = append(result, documentData{Type: kind, Status: "required"})
		}
	}
	for _, kind := range []string{"lasdri", "lasrra_lag_id", "driver_picture", "selfie_with_id", "id_document"} {
		if doc, ok := documents[kind]; ok {
			result = append(result, doc)
		}
	}
	var inspectionID *string
	var status string
	var inspectedAt *time.Time
	err = a.vehicleDB(ctx).QueryRow(ctx.Request.Context(), `SELECT i.id::TEXT,CASE WHEN i.vehicle_revision=COALESCE(v.inspection_revision,0) THEN i.status ELSE 'required' END,CASE WHEN i.vehicle_revision=COALESCE(v.inspection_revision,0) THEN i.inspected_at ELSE NULL END FROM driver_inspections i LEFT JOIN driver_vehicles v ON v.driver_id=i.driver_id WHERE i.driver_id=$1::UUID ORDER BY i.created_at DESC,i.id DESC LIMIT 1`, user.ID).Scan(&inspectionID, &status, &inspectedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		status = "required"
	} else if err != nil {
		driverError(ctx, http.StatusServiceUnavailable, "documents_unavailable", "Documents are unavailable")
		return
	}
	result = append(result, documentData{ID: inspectionID, Type: "vehicle_inspection", Status: status, VerifiedAt: inspectedAt})
	ctx.JSON(http.StatusOK, contracts.APIResponse{Data: result})
}

func (a *driverAPI) inspection(ctx *gin.Context) {
	var id string
	var partnerName, locationName, status, reason string
	var reportReceivedAt, inspectedAt *time.Time
	err := a.vehicleDB(ctx).QueryRow(ctx.Request.Context(), `SELECT i.id::TEXT,i.partner_name,i.location_name,i.report_received_at,CASE WHEN i.vehicle_revision=COALESCE(v.inspection_revision,0) THEN i.status ELSE 'required' END,CASE WHEN i.vehicle_revision=COALESCE(v.inspection_revision,0) THEN i.outcome_reason ELSE 'Vehicle details changed; a current inspection is required.' END,i.inspected_at FROM driver_inspections i LEFT JOIN driver_vehicles v ON v.driver_id=i.driver_id WHERE i.driver_id=$1::UUID ORDER BY i.created_at DESC,i.id DESC LIMIT 1`, driverID(ctx)).Scan(&id, &partnerName, &locationName, &reportReceivedAt, &status, &reason, &inspectedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		ctx.JSON(http.StatusOK, contracts.APIResponse{Data: gin.H{"status": "required"}})
		return
	}
	if err != nil {
		driverError(ctx, http.StatusServiceUnavailable, "inspection_unavailable", "Inspection is unavailable")
		return
	}
	ctx.JSON(http.StatusOK, contracts.APIResponse{Data: gin.H{"id": id, "partnerName": partnerName, "locationName": locationName, "reportReceivedAt": reportReceivedAt, "status": status, "reason": reason, "inspectedAt": inspectedAt}})
}

type activeTripData struct {
	ExpiresAt           *time.Time      `json:"expiresAt,omitempty"`
	Delivery            json.RawMessage `json:"delivery,omitempty"`
	ScheduledBookingID  *string         `json:"scheduledBookingId"`
	ScheduledPickupAt   *time.Time      `json:"scheduledPickupAt"`
	RidePreferences     json.RawMessage `json:"ridePreferences"`
	PreferencesRevision int64           `json:"preferencesRevision"`
	GuestPhone          string          `json:"guestPhone,omitempty"`
	GuestName           string          `json:"guestName"`
	PickupNote          string          `json:"pickupNote"`
	Stops               json.RawMessage `json:"stops"`
	RouteRevision       int64           `json:"routeRevision"`
	Version             int64           `json:"version"`
	ID                  string          `json:"id"`
	Status              string          `json:"status"`
	RiderID             string          `json:"riderId"`
	FareID              string          `json:"fareId"`
	FareKobo            int64           `json:"fareKobo"`
	NoShowDebtKobo      int64           `json:"noShowDebtKobo"`
	AmountDueKobo       int64           `json:"amountDueKobo"`
	RideCreditKobo      int64           `json:"rideCreditKobo"`
	Route               json.RawMessage `json:"route"`
	PickupMetadata      json.RawMessage `json:"pickupMetadata"`
	DestinationMetadata json.RawMessage `json:"destinationMetadata"`
	CreatedAt           time.Time       `json:"createdAt"`
	StartedAt           *time.Time      `json:"startedAt"`
	ArrivedAt           *time.Time      `json:"arrivedAt"`
}

func (a *driverAPI) readActiveTrip(ctx *gin.Context) (*activeTripData, error) {
	return a.readActiveJob(ctx, "")
}

func (a *driverAPI) readActiveJob(ctx *gin.Context, jobID string) (*activeTripData, error) {
	var trip activeTripData
	var route []byte
	err := a.vehicleDB(ctx).QueryRow(ctx.Request.Context(), `SELECT t.id::TEXT,t.status,t.rider_id::TEXT,t.ride_fare_id::TEXT,ROUND(f.total_fare_minor)::BIGINT,t.no_show_debt_kobo,ROUND(f.total_fare_minor)::BIGINT+t.no_show_debt_kobo-t.ride_credit_kobo,t.ride_credit_kobo,f.route,f.pickup_metadata,f.destination_metadata,t.created_at,t.arrived_at,t.started_at
		FROM trips t JOIN ride_fares f ON f.id=t.ride_fare_id WHERE t.assigned_driver_id=$1::UUID AND t.status IN ('assigned','accepted','arrived','started') AND ($2='' OR t.id=NULLIF($2,'')::uuid)
		ORDER BY t.updated_at DESC LIMIT 1`, driverID(ctx), jobID).Scan(&trip.ID, &trip.Status, &trip.RiderID, &trip.FareID, &trip.FareKobo, &trip.NoShowDebtKobo, &trip.AmountDueKobo, &trip.RideCreditKobo, &route, &trip.PickupMetadata, &trip.DestinationMetadata, &trip.CreatedAt, &trip.ArrivedAt, &trip.StartedAt)
	if err != nil {
		return nil, err
	}
	if err := a.vehicleDB(ctx).QueryRow(ctx.Request.Context(), `SELECT ride_preferences,preferences_revision,guest_name,CASE WHEN status IN ('accepted','arrived','started') THEN guest_phone ELSE '' END,pickup_note,stops,route_revision,version FROM trips WHERE id=$1::uuid AND assigned_driver_id=$2::uuid`, trip.ID, driverID(ctx)).Scan(&trip.RidePreferences, &trip.PreferencesRevision, &trip.GuestName, &trip.GuestPhone, &trip.PickupNote, &trip.Stops, &trip.RouteRevision, &trip.Version); err != nil {
		return nil, err
	}
	if err := a.vehicleDB(ctx).QueryRow(ctx.Request.Context(), `SELECT delivery_metadata($1::uuid)`, trip.ID).Scan(&trip.Delivery); err != nil {
		return nil, err
	}
	if len(trip.Delivery) > 0 && string(trip.Delivery) != "null" && trip.Status == "assigned" {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(route, &fields); err != nil {
			return nil, err
		}
		if rawRoutes := fields["routes"]; len(rawRoutes) > 0 {
			var routes []map[string]json.RawMessage
			if err := json.Unmarshal(rawRoutes, &routes); err != nil {
				return nil, err
			}
			for _, r := range routes {
				delete(r, "geometry")
				delete(r, "maneuvers")
			}
			fields["routes"], _ = json.Marshal(routes)
		}
		route, _ = json.Marshal(fields)
		// Area only until accepted, as in the live offer.
		trip.PickupMetadata = driverstate.DeliveryOfferArea(trip.PickupMetadata)
		trip.DestinationMetadata = driverstate.DeliveryOfferArea(trip.DestinationMetadata)
		trip.PickupNote = ""
	}
	trip.Route = route
	if err := a.vehicleDB(ctx).QueryRow(ctx.Request.Context(), `SELECT (SELECT id::text FROM scheduled_rides WHERE trip_id=$1::uuid),(SELECT pickup_at FROM scheduled_rides WHERE trip_id=$1::uuid)`, trip.ID).Scan(&trip.ScheduledBookingID, &trip.ScheduledPickupAt); err != nil {
		return nil, err
	}
	if err := a.vehicleDB(ctx).QueryRow(ctx.Request.Context(), `SELECT (SELECT expires_at FROM driver_assignments WHERE trip_id=$1::uuid AND driver_id=$2::uuid AND status='offered' ORDER BY attempt DESC LIMIT 1)`, trip.ID, driverID(ctx)).Scan(&trip.ExpiresAt); err != nil {
		return nil, err
	}
	return &trip, nil
}

func (a *driverAPI) activeJobs(ctx *gin.Context) {
	ctx.Header("Cache-Control", "no-store")
	rows, err := a.vehicleDB(ctx).Query(ctx.Request.Context(), `SELECT id::text FROM trips WHERE assigned_driver_id=$1::uuid AND status IN('assigned','accepted','arrived','started') ORDER BY created_at,id`, driverID(ctx))
	if err != nil {
		driverError(ctx, 503, "jobs_unavailable", "Active jobs are unavailable")
		return
	}
	ids := []string{}
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			break
		}
		ids = append(ids, id)
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		driverError(ctx, 503, "jobs_unavailable", "Active jobs are unavailable")
		return
	}
	jobs := []*activeTripData{}
	for _, id := range ids {
		job, e := a.readActiveJob(ctx, id)
		if errors.Is(e, pgx.ErrNoRows) {
			continue
		}
		if e != nil {
			driverError(ctx, 503, "jobs_unavailable", "Active jobs are unavailable")
			return
		}
		jobs = append(jobs, job)
	}
	ctx.JSON(200, contracts.APIResponse{Data: jobs})
}

func (a *driverAPI) activeTrip(ctx *gin.Context) {
	ctx.Header("Cache-Control", "no-store")
	trip, err := a.readActiveTrip(ctx)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		driverError(ctx, http.StatusServiceUnavailable, "trip_unavailable", "Active trip is unavailable")
		return
	}
	ctx.JSON(http.StatusOK, contracts.APIResponse{Data: trip})
}

func (a *driverAPI) dashboard(ctx *gin.Context) {
	ctx.Header("Cache-Control", "no-store")
	state, err := driverstate.Read(ctx.Request.Context(), a.vehicleDB(ctx), driverID(ctx))
	if err != nil {
		driverError(ctx, http.StatusServiceUnavailable, "dashboard_unavailable", "Dashboard is unavailable")
		return
	}
	trip, err := a.readActiveTrip(ctx)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		driverError(ctx, http.StatusServiceUnavailable, "dashboard_unavailable", "Dashboard is unavailable")
		return
	}
	var status string
	var available, onlineRequested, eligibleHere bool
	var latitude, longitude *float64
	var locationUpdatedAt *time.Time
	err = a.vehicleDB(ctx).QueryRow(ctx.Request.Context(), `SELECT status,available,online_requested,ST_Y(location::geometry),ST_X(location::geometry),last_seen_at,driver_online_eligible(id,online_market_code) FROM drivers WHERE id=$1::UUID`, driverID(ctx)).Scan(&status, &available, &onlineRequested, &latitude, &longitude, &locationUpdatedAt, &eligibleHere)
	if errors.Is(err, pgx.ErrNoRows) {
		status = "offline"
		available = false
	} else if err != nil {
		driverError(ctx, http.StatusServiceUnavailable, "dashboard_unavailable", "Dashboard is unavailable")
		return
	}
	if !eligibleHere && status != "on_trip" {
		status = "offline"
		available = false
	}
	var location any
	if latitude != nil && longitude != nil {
		location = gin.H{"latitude": *latitude, "longitude": *longitude, "updatedAt": locationUpdatedAt}
	}
	var offer any
	var offerTripID string
	var attempt int
	var expiresAt time.Time
	err = a.vehicleDB(ctx).QueryRow(ctx.Request.Context(), `SELECT trip_id::TEXT,attempt,expires_at FROM driver_assignments WHERE driver_id=$1::UUID AND status='offered' AND expires_at>NOW() ORDER BY offered_at DESC LIMIT 1`, driverID(ctx)).Scan(&offerTripID, &attempt, &expiresAt)
	if err == nil {
		offer = gin.H{"tripId": offerTripID, "attempt": attempt, "expiresAt": expiresAt}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		driverError(ctx, http.StatusServiceUnavailable, "dashboard_unavailable", "Dashboard is unavailable")
		return
	}
	earnings, err := readTodayEarnings(ctx.Request.Context(), a.pool, driverID(ctx), time.Now())
	if err != nil {
		driverError(ctx, http.StatusServiceUnavailable, "dashboard_unavailable", "Dashboard is unavailable")
		return
	}
	operatingBalance, err := readDriverOperatingBalance(ctx.Request.Context(), a.pool, driverID(ctx))
	if err != nil {
		driverError(ctx, http.StatusServiceUnavailable, "dashboard_unavailable", "Dashboard is unavailable")
		return
	}
	ctx.JSON(http.StatusOK, contracts.APIResponse{Data: gin.H{"onboarding": state, "eligibleToDrive": state.EligibleToDrive, "eligibleToDeliver": state.EligibleToDeliver, "eligibleToGoOnline": state.EligibleToGoOnline, "availability": gin.H{"status": status, "available": available, "onlineRequested": onlineRequested}, "map": gin.H{"driverLocation": location}, "activeOffer": offer, "activeTrip": trip, "todayEarnings": earnings, "operatingBalance": operatingBalance}})
}

func (a *driverAPI) availability(ctx *gin.Context) {
	var body struct {
		Available *bool `json:"available"`
	}
	if ctx.ShouldBindJSON(&body) != nil || body.Available == nil {
		driverError(ctx, http.StatusBadRequest, "invalid_availability", "available must be true or false")
		return
	}
	if *body.Available {
		var verified bool
		if err := a.pool.QueryRow(ctx.Request.Context(), `SELECT phone_verified_at IS NOT NULL AND COALESCE(phone_e164,'')<>'' FROM users WHERE id=$1::uuid AND active`, driverID(ctx)).Scan(&verified); err != nil {
			driverError(ctx, 503, "availability_unavailable", "Phone verification status is unavailable")
			return
		}
		if !verified {
			driverError(ctx, 403, "phone_verification_required", "Verify your phone number before going online")
			return
		}
	}
	state, err := driverstate.Read(ctx.Request.Context(), a.vehicleDB(ctx), driverID(ctx))
	if err != nil {
		driverError(ctx, http.StatusServiceUnavailable, "availability_unavailable", "Availability is unavailable")
		return
	}
	if *body.Available && !state.EligibleToDrive {
		// A saved declaration permits checking the delivery lane, never approval.
		// Its market-specific approval is checked below and again by registration.
		var declared bool
		if err := a.vehicleDB(ctx).QueryRow(ctx.Request.Context(), `SELECT EXISTS(SELECT 1 FROM logistics_partner_profiles WHERE driver_id=$1::uuid AND purpose IN('packages','rides_and_packages'))`, driverID(ctx)).Scan(&declared); err != nil {
			driverError(ctx, 503, "availability_unavailable", "Partner eligibility is unavailable")
			return
		}
		if !declared {
			driverError(ctx, http.StatusForbidden, "driver_not_eligible", "Complete all required items and obtain admin approval before going online")
			return
		}
	}
	if *body.Available {
		present, err := a.driverSocketPresent(ctx)
		if err != nil {
			driverError(ctx, http.StatusServiceUnavailable, "availability_unavailable", "Socket presence is unavailable")
			return
		}
		if !present {
			driverError(ctx, http.StatusConflict, "socket_required", "Connect the driver socket before going online")
			return
		}
		var market *string
		var locationRecordedAt time.Time
		err = a.vehicleDB(ctx).QueryRow(ctx.Request.Context(), `SELECT driver_market_at(location),recorded_at FROM driver_live_locations WHERE driver_id=$1::UUID`, driverID(ctx)).Scan(&market, &locationRecordedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			driverError(ctx, http.StatusConflict, "location_required", "Share your current location before going online")
			return
		}
		if err != nil {
			driverError(ctx, http.StatusServiceUnavailable, "availability_unavailable", "Availability is unavailable")
			return
		}
		if time.Since(locationRecordedAt) > 30*time.Minute {
			driverError(ctx, http.StatusConflict, "location_stale", "Share your current location before going online")
			return
		}
		if market == nil {
			driverError(ctx, http.StatusConflict, "market_unavailable", "Unable to go online in this area right now")
			return
		}
		var eligible bool
		if err := a.vehicleDB(ctx).QueryRow(ctx.Request.Context(), `SELECT driver_online_eligible($1::uuid,$2)`, driverID(ctx), *market).Scan(&eligible); err != nil {
			driverError(ctx, 503, "availability_unavailable", "Partner eligibility is unavailable")
			return
		}
		if !eligible {
			driverError(ctx, 403, "driver_not_eligible", "Obtain approval for your selected service before going online")
			return
		}
		var policyCount int
		var minimum, balance, floor int64
		err = a.vehicleDB(ctx).QueryRow(ctx.Request.Context(), `SELECT COUNT(*),COALESCE(MIN(minimum_kobo),0),
			COALESCE((SELECT balance_kobo FROM driver_operating_accounts WHERE driver_id=$1::UUID),0),
			operating_negative_floor_kobo($2)
			FROM operating_balance_policies WHERE market_code=$2 AND status='approved'
			AND effective_from<=NOW() AND (effective_until IS NULL OR effective_until>NOW())`, driverID(ctx), *market).Scan(&policyCount, &minimum, &balance, &floor)
		if err != nil {
			driverError(ctx, http.StatusServiceUnavailable, "availability_unavailable", "Availability is unavailable")
			return
		}
		if policyCount != 1 {
			driverError(ctx, http.StatusConflict, "market_unavailable", "Unable to go online in this area right now")
			return
		}
		// A market with a negative allowance lets partners work until they
		// reach its floor (same rule as driver_balance_eligible for offers).
		if balance < minimum && (floor == 0 || balance <= -floor) {
			driverError(ctx, http.StatusConflict, "operating_balance_low", "Top up your operating balance to continue driving")
			return
		}
	}
	client, err := grpcclient.NewDriverServiceClient()
	if err != nil {
		driverError(ctx, http.StatusServiceUnavailable, "driver_service_unavailable", "Driver service is unavailable")
		return
	}
	defer client.Close()
	if *body.Available {
		var packageSlug string
		if err := a.vehicleDB(ctx).QueryRow(ctx.Request.Context(), `SELECT driver_online_package($1::uuid)`, driverID(ctx)).Scan(&packageSlug); err != nil {
			driverError(ctx, http.StatusConflict, "package_required", "Vehicle package is required")
			return
		}
		if _, err := client.Client.RegisterDriver(ctx.Request.Context(), &driverpb.RegisterDriverRequest{DriverID: driverID(ctx), PackageSlug: packageSlug}); err != nil {
			driverError(ctx, http.StatusForbidden, "driver_not_eligible", "Driver could not go online")
			return
		}
		present, err := a.driverSocketPresent(ctx)
		if err != nil || !present {
			_, _ = client.Client.UnregisterDriver(ctx.Request.Context(), &driverpb.RegisterDriverRequest{DriverID: driverID(ctx)})
			if err != nil {
				driverError(ctx, http.StatusServiceUnavailable, "availability_unavailable", "Socket presence is unavailable")
				return
			}
			driverError(ctx, http.StatusConflict, "socket_required", "Reconnect the driver socket before going online")
			return
		}
	} else {
		if _, err := client.Client.UnregisterDriver(ctx.Request.Context(), &driverpb.RegisterDriverRequest{DriverID: driverID(ctx)}); err != nil {
			driverError(ctx, http.StatusServiceUnavailable, "availability_unavailable", "Driver could not go offline")
			return
		}
	}
	var status string
	var available, onlineRequested bool
	err = a.vehicleDB(ctx).QueryRow(ctx.Request.Context(), `SELECT status,available,online_requested FROM drivers WHERE id=$1::UUID`, driverID(ctx)).Scan(&status, &available, &onlineRequested)
	if errors.Is(err, pgx.ErrNoRows) && !*body.Available {
		ctx.JSON(http.StatusOK, contracts.APIResponse{Data: gin.H{"status": "offline", "available": false, "onlineRequested": false}})
		return
	}
	if err != nil {
		driverError(ctx, http.StatusServiceUnavailable, "availability_unavailable", "Availability could not be confirmed")
		return
	}
	ctx.JSON(http.StatusOK, contracts.APIResponse{Data: gin.H{"status": status, "available": available, "onlineRequested": onlineRequested}})
}

func (a *driverAPI) driverSocketPresent(ctx *gin.Context) (bool, error) {
	var present bool
	if err := a.vehicleDB(ctx).QueryRow(ctx.Request.Context(), `SELECT EXISTS(SELECT 1 FROM driver_socket_sessions WHERE driver_id=$1::UUID AND expires_at>NOW())`, driverID(ctx)).Scan(&present); err != nil {
		return false, err
	}
	return present, nil
}

func (a *driverAPI) events(ctx *gin.Context) {
	events, err := messaging.NewEventStore(a.pool).ReadAfter(ctx.Request.Context(), driverID(ctx), ctx.Query("afterEventId"), 100)
	if err != nil {
		if errors.Is(err, messaging.ErrInvalidEventCursor) {
			driverError(ctx, http.StatusBadRequest, "invalid_event_cursor", "Event cursor is invalid")
		} else {
			driverError(ctx, http.StatusServiceUnavailable, "events_unavailable", "Events are unavailable")
		}
		return
	}
	var next *string
	if len(events) == 100 {
		id := events[len(events)-1].ID
		next = &id
	}
	ctx.JSON(http.StatusOK, contracts.APIResponse{Data: events, Meta: contracts.APIMeta{NextCursor: next}})
}
