package handler

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	gatewayauth "github.com/luxipha/heyGo_backend/services/api-gateway/auth"
	"github.com/luxipha/heyGo_backend/shared/contracts"
	"github.com/luxipha/heyGo_backend/shared/driverstate"
	"github.com/luxipha/heyGo_backend/shared/messaging"
	"github.com/luxipha/heyGo_backend/shared/messaging/pubsub"
	"github.com/luxipha/heyGo_backend/shared/observe/logs"
	"github.com/luxipha/heyGo_backend/shared/proto/driver"
	"github.com/luxipha/heyGo_backend/shared/tripsafety"
)

const maxWebSocketMessageBytes = 64 << 10

// RidersWSHandler handles WebSocket connections for riders
func RidersWSHandler(ctx *gin.Context, bus *pubsub.Client, connManager *messaging.ConnectionManager, pool *pgxpool.Pool) {
	ridersWSHandler(ctx, bus, connManager, messaging.NewEventStore(pool))
}

func ridersWSHandler(ctx *gin.Context, bus *pubsub.Client, connManager *messaging.ConnectionManager, store *messaging.EventStore) {
	conn, err := connManager.Upgrade(ctx.Writer, ctx.Request)
	if err != nil {
		logs.L().Errorw("websocket upgrade failed", "error", err)
		return
	}
	defer conn.Close()
	conn.SetReadLimit(maxWebSocketMessageBytes)

	user, _ := gatewayauth.CurrentUser(ctx)
	riderID := user.ID

	cancelStream, err := attachEventStream(ctx.Request.Context(), connManager, conn, store, riderID, riderReplayCursor(ctx.Query("afterEventId")))
	if err != nil {
		logs.L().Errorw("failed to attach rider event stream", "riderID", riderID, "error", err)
		return
	}
	defer cancelStream()
	defer connManager.RemoveIf(riderID, conn)

	for {
		_, _, err := conn.ReadMessage()
		if err != nil {
			logs.L().Errorw("Error reading message", "error", err)
			break
		}
		logs.L().Infow("Received message to rider", "riderID", riderID)
	}
}

// DriversWSHandler handles WebSocket connections for drivers
func DriversWSHandler(ctx *gin.Context, bus *pubsub.Client, connManager *messaging.ConnectionManager, pool *pgxpool.Pool) {
	driversWSHandler(ctx, bus, connManager, pool, messaging.NewEventStore(pool))
}

func driversWSHandler(ctx *gin.Context, bus *pubsub.Client, connManager *messaging.ConnectionManager, pool *pgxpool.Pool, store *messaging.EventStore) {
	conn, err := connManager.Upgrade(ctx.Writer, ctx.Request)
	if err != nil {
		logs.L().Errorw("websocket upgrade failed", "error", err)
		return
	}
	defer conn.Close()
	conn.SetReadLimit(maxWebSocketMessageBytes)

	user, _ := gatewayauth.CurrentUser(ctx)
	driverID := user.ID
	sessionID := uuid.NewString()

	identity := &driver.Driver{Id: driverID}
	err = pool.QueryRow(ctx.Request.Context(), `SELECT p.display_name,p.photo_url,COALESCE(v.plate,''),driver_online_package(p.driver_id)
		FROM driver_profiles p LEFT JOIN driver_vehicles v ON v.driver_id=p.driver_id WHERE p.driver_id=$1::UUID`, driverID).Scan(&identity.Name, &identity.ProfilePic, &identity.CarPlate, &identity.PackageSlug)
	if err != nil && err != pgx.ErrNoRows {
		logs.L().Errorw("driver identity unavailable", "driverID", driverID, "error", err)
		_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseTryAgainLater, "driver identity unavailable"), time.Now().Add(time.Second))
		return
	}

	var authSessionID any
	if linked := gatewayauth.CurrentSessionID(ctx); linked != "" {
		authSessionID = linked
	} else {
		raw := bearerFromHeader(ctx.GetHeader("Authorization"))
		if raw == "" {
			raw = ctx.Query("access_token")
		}
		var linked string
		if err = pool.QueryRow(ctx.Request.Context(), `SELECT id::text FROM user_sessions WHERE user_id=$1::uuid AND access_token_hash=$2`, driverID, gatewayauth.TokenHash(raw)).Scan(&linked); err == nil {
			authSessionID = linked
		} else if err != pgx.ErrNoRows {
			return
		}
	}

	if _, err := pool.Exec(ctx.Request.Context(), `INSERT INTO driver_socket_sessions(driver_id,session_id,expires_at,auth_session_id)
		VALUES($1::UUID,$2::UUID,NOW()+INTERVAL '30 seconds',$3::uuid)
		ON CONFLICT(driver_id) DO UPDATE SET session_id=EXCLUDED.session_id,expires_at=EXCLUDED.expires_at,auth_session_id=EXCLUDED.auth_session_id`, driverID, sessionID, authSessionID); err != nil {
		logs.L().Errorw("failed to register driver socket session", "driverID", driverID, "error", err)
		return
	}
	defer func() {
		connManager.RemoveIf(driverID, conn)
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		result, err := pool.Exec(cleanupCtx, `DELETE FROM driver_socket_sessions WHERE driver_id=$1::UUID AND session_id=$2::UUID`, driverID, sessionID)
		if err != nil {
			logs.L().Errorw("failed to clear driver socket session", "driverID", driverID, "error", err)
			return
		}
		if result.RowsAffected() == 0 {
			return // Another gateway now owns this driver's socket.
		}
		if _, err := pool.Exec(cleanupCtx, `UPDATE drivers SET status=CASE WHEN status='on_trip' THEN status ELSE 'offline' END,available=FALSE,online_requested=FALSE,last_seen_at=NOW(),updated_at=NOW() WHERE id=$1::UUID
			AND NOT EXISTS(SELECT 1 FROM driver_socket_sessions WHERE driver_id=$1::UUID AND expires_at>NOW())`, driverID); err != nil {
			logs.L().Errorw("failed to mark disconnected driver offline", "driverID", driverID, "error", err)
		}
	}()
	// Retain the existing socket-ownership cleanup guard. A revoked auth
	// session cannot replay events or keep a lease alive.
	if authSessionID != nil {
		var active bool
		if err = pool.QueryRow(ctx.Request.Context(), `SELECT EXISTS(SELECT 1 FROM user_sessions WHERE id=$1::uuid AND revoked_at IS NULL AND refresh_expires_at>NOW())`, authSessionID).Scan(&active); err != nil || !active {
			return
		}
	}
	cancelStream, err := attachEventStreamForSession(ctx.Request.Context(), connManager, conn, store, driverID, sessionID, ctx.Query("afterEventId"))
	if err != nil {
		logs.L().Errorw("failed to replay driver events", "driverID", driverID, "error", err)
		return
	}
	defer cancelStream()
	requestCtx := ctx.Request.Context()
	go func() {
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-requestCtx.Done():
				return
			case <-ticker.C:
				result, err := pool.Exec(requestCtx, `UPDATE driver_socket_sessions SET expires_at=NOW()+INTERVAL '30 seconds' WHERE driver_id=$1::UUID AND session_id=$2::UUID AND (auth_session_id IS NULL OR EXISTS(SELECT 1 FROM user_sessions a WHERE a.id=auth_session_id AND a.revoked_at IS NULL AND a.refresh_expires_at>NOW()))`, driverID, sessionID)
				if err != nil {
					logs.L().Warnw("failed to refresh driver socket session", "driverID", driverID, "error", err)
					continue
				}
				if result.RowsAffected() == 0 {
					_ = conn.Close() // Another gateway has replaced this socket.
					return
				}
			}
		}
	}()

	registration, err := json.Marshal(identity)
	if err != nil {
		return
	}
	if _, err := store.Append(ctx.Request.Context(), driverID, uuid.NewString(), contracts.DriverCmdRegister, registration); err != nil {
		logs.L().Errorw("failed to store register message for driver", "driverID", driverID, "error", err)
		return
	}

	for {
		_, message, err := conn.ReadMessage()
		if err != nil {
			if !errors.Is(err, net.ErrClosed) && !websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway, websocket.CloseNoStatusReceived, websocket.ClosePolicyViolation) {
				logs.L().Errorw("error reading message", "error", err)
			}
			break
		}
		var ownsSession bool
		if err := pool.QueryRow(ctx.Request.Context(), `SELECT EXISTS(SELECT 1 FROM driver_socket_sessions WHERE driver_id=$1::UUID AND session_id=$2::UUID AND expires_at>NOW() AND (auth_session_id IS NULL OR EXISTS(SELECT 1 FROM user_sessions a WHERE a.id=auth_session_id AND a.revoked_at IS NULL AND a.refresh_expires_at>NOW())))`, driverID, sessionID).Scan(&ownsSession); err != nil || !ownsSession {
			logs.L().Warnw("driver socket session is no longer current", "driverID", driverID, "error", err)
			break
		}

		type driverMessage struct {
			Type string          `json:"type"`
			Data json.RawMessage `json:"data"`
		}

		var dm driverMessage
		if err := json.Unmarshal(message, &dm); err != nil {
			logs.L().Warnw("Failed to unmarshal message", "error", err)
			continue
		}

		switch dm.Type {
		case contracts.DriverCmdLocation:
			var location messaging.DriverLocationData
			if err := json.Unmarshal(dm.Data, &location); err != nil || !validCoordinate(location.Location.Latitude, location.Location.Longitude) || (location.Location.Heading != nil && (math.IsNaN(*location.Location.Heading) || *location.Location.Heading < 0 || *location.Location.Heading >= 360)) || (location.Location.Speed != nil && (math.IsNaN(*location.Location.Speed) || *location.Location.Speed < 0)) {
				logs.L().Warnw("Invalid driver location", "driverID", driverID, "error", err)
				continue
			}
			capturedAt := time.Now().UTC()
			if location.RecordedAt != nil {
				capturedAt = *location.RecordedAt
			}
			if capturedAt.After(time.Now().Add(10*time.Second)) || capturedAt.Before(time.Now().Add(-2*time.Minute)) {
				continue
			}
			// Persist the trusted socket reading before acknowledging it through
			// Pub/Sub. Go Online can then use a location sent while still offline.
			locationTx, err := pool.Begin(ctx.Request.Context())
			if err != nil {
				logs.L().Errorw("failed to begin driver location update", "driverID", driverID, "error", err)
				continue
			}
			var recordedAt time.Time
			if err := locationTx.QueryRow(ctx.Request.Context(), `INSERT INTO driver_live_locations(driver_id,location,recorded_at)
				SELECT $1::UUID,ST_SetSRID(ST_MakePoint($3,$2),4326)::geography,$4 WHERE EXISTS(SELECT 1 FROM driver_socket_sessions WHERE driver_id=$1::UUID AND session_id=$5::UUID AND expires_at>NOW())
				ON CONFLICT(driver_id) DO UPDATE SET location=EXCLUDED.location,recorded_at=EXCLUDED.recorded_at
				WHERE EXCLUDED.recorded_at>driver_live_locations.recorded_at AND EXISTS(SELECT 1 FROM driver_socket_sessions WHERE driver_id=$1::UUID AND session_id=$5::UUID AND expires_at>NOW())
 RETURNING recorded_at`, driverID, location.Location.Latitude, location.Location.Longitude, capturedAt, sessionID).Scan(&recordedAt); err != nil {
				_ = locationTx.Rollback(ctx.Request.Context())
				if errors.Is(err, pgx.ErrNoRows) {
					// Expected: a repeated reading (not newer than the stored
					// one) or an expired socket session. Nothing to persist.
					logs.L().Debugw("driver location not newer or session expired", "driverID", driverID)
				} else {
					logs.L().Errorw("failed to persist driver location", "driverID", driverID, "error", err)
				}
				continue
			}
			if err := appendRiderLocationAndRefreshMarket(ctx.Request.Context(), locationTx, driverID, recordedAt, location.Location.Latitude, location.Location.Longitude, location.RecordedAt != nil); err != nil {
				_ = locationTx.Rollback(ctx.Request.Context())
				continue
			}
			if err := locationTx.Commit(ctx.Request.Context()); err != nil {
				logs.L().Errorw("failed to commit driver location", "driverID", driverID, "error", err)
				continue
			}
			location.RecordedAt = &recordedAt
			trustedData, _ := json.Marshal(location)
			if err := bus.Producer.SendMessage(ctx, dm.Type, &contracts.EventMessage{EntityID: driverID, Data: trustedData}); err != nil {
				logs.L().Errorw("failed to publish driver location", "driverID", driverID, "error", err)
			}
		case contracts.DriverCmdTripAccept, contracts.DriverCmdTripDecline:
			var response messaging.DriverTripResponseData
			if err := json.Unmarshal(dm.Data, &response); err != nil || response.TripID == "" {
				logs.L().Warnw("Invalid driver trip response", "driverID", driverID, "error", err)
				continue
			}
			if _, err := uuid.Parse(response.TripID); err != nil {
				continue
			}
			response.Driver = identity
			response.RiderID = ""
			trustedData, err := json.Marshal(response)
			if err != nil {
				logs.L().Warnw("Failed to marshal driver trip response", "driverID", driverID, "error", err)
				continue
			}
			// Record the tap while the offer is live, so a slow queue cannot
			// expire an accept the driver made in time.
			if dm.Type == contracts.DriverCmdTripAccept {
				if _, err := pool.Exec(ctx.Request.Context(), driverstate.RecordAcceptSQL, response.TripID, driverID); err != nil {
					logs.L().Warnw("failed to record driver accept time", "driverID", driverID, "tripID", response.TripID, "error", err)
				}
			}
			// Notify trip service about trip acceptance/decline
			if err := bus.Producer.SendMessageAndWait(ctx, dm.Type, &contracts.EventMessage{
				EntityID: driverID,
				Data:     trustedData,
			}, 5*time.Second); err != nil {
				logs.L().Errorw("failed to send message to trip service", "error", err)
				continue
			}
		default:
			logs.L().Warnw("Unknown message from driver", "driverID", driverID, "type", dm.Type)
		}
	}
}

func riderReplayCursor(cursor string) string {
	if cursor == "" {
		return "evt_0"
	}
	return cursor
}

// Match the trip -> driver lock order used by terminal delivery actions.
// Refreshing the driver first deadlocks against driver_release_job.
func appendRiderLocationAndRefreshMarket(ctx context.Context, tx pgx.Tx, driverID string, at time.Time, lat, lng float64, deviceCapture ...bool) error {
	if err := appendRiderLocation(ctx, tx, driverID, at, lat, lng, deviceCapture...); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `SELECT refresh_driver_operating_market($1::UUID)`, driverID)
	return err
}

func appendRiderLocation(ctx context.Context, tx pgx.Tx, driverID string, at time.Time, lat, lng float64, deviceCapture ...bool) error {
	rows, err := tx.Query(ctx, `SELECT t.id::text,t.rider_id::text,t.id::text||':'||a.attempt::text FROM trips t JOIN driver_assignments a ON a.trip_id=t.id AND a.driver_id=t.assigned_driver_id AND a.status='accepted' AND a.responded_at<=$2 WHERE t.assigned_driver_id=$1::uuid AND t.status IN('accepted','arrived','started') ORDER BY t.id FOR SHARE OF t`, driverID, at)
	if err != nil {
		return err
	}
	type scopedJob struct{ trip, rider, assignment string }
	jobs := []scopedJob{}
	for rows.Next() {
		var job scopedJob
		if err = rows.Scan(&job.trip, &job.rider, &job.assignment); err != nil {
			break
		}
		jobs = append(jobs, job)
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return err
	}
	source := "server_received"
	if len(deviceCapture) > 0 && deviceCapture[0] {
		source = "device_captured"
	}
	for _, job := range jobs {
		data, _ := json.Marshal(map[string]any{"captureTimeSource": source, "tripId": job.trip, "assignmentId": job.assignment, "driverId": driverID, "capturedAt": at, "recordedAt": time.Now().UTC(), "freshnessSeconds": 120, "location": map[string]any{"latitude": lat, "longitude": lng}})
		if err = tripsafety.Observe(ctx, tx, job.trip, at, lat, lng); err != nil {
			return err
		}
		if _, err = messaging.AppendEventTx(ctx, tx, job.rider, "location:"+job.assignment+":"+at.UTC().Format(time.RFC3339Nano), contracts.DriverEventLocationUpdated, data); err != nil {
			return err
		}
	}
	return nil
}
