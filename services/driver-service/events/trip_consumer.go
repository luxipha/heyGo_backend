package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/luxipha/heyGo_backend/services/driver-service/repo"
	"github.com/luxipha/heyGo_backend/services/driver-service/service"
	"github.com/luxipha/heyGo_backend/shared/contracts"
	"github.com/luxipha/heyGo_backend/shared/messaging"
	"github.com/luxipha/heyGo_backend/shared/messaging/pubsub"
	"github.com/luxipha/heyGo_backend/shared/observe/logs"
)

type TripConsumer struct {
	bus             *pubsub.Client
	svc             service.DriverService
	expiryScheduler OfferExpiryScheduler
}

type OfferExpiryScheduler interface {
	ScheduleOfferExpiry(context.Context, string, int, time.Time) error
}

func NewTripConsumer(bus *pubsub.Client, svc service.DriverService, schedulers ...OfferExpiryScheduler) *TripConsumer {
	consumer := &TripConsumer{bus: bus, svc: svc}
	if len(schedulers) > 0 {
		consumer.expiryScheduler = schedulers[0]
	}
	return consumer
}

func (c *TripConsumer) Consume(ctx context.Context, topics []string) error {
	return c.bus.Consumer.SubscribeAndConsume(ctx, topics, c.Handle)
}

func (c *TripConsumer) Handle(ctx context.Context, msg *pubsub.Message) error {
	var envelope contracts.EventMessage
	if err := json.Unmarshal(msg.Data, &envelope); err != nil {
		return fmt.Errorf("decode event envelope: %w", err)
	}
	switch msg.Topic {
	case contracts.TripEventCreated, contracts.TripEventDriverNotInterested:
		return c.match(ctx, envelope.Data)
	case contracts.DriverCmdTripDecline:
		var response messaging.DriverTripResponseData
		if err := json.Unmarshal(envelope.Data, &response); err != nil {
			return err
		}
		_, err := c.svc.Decline(ctx, response.TripID, envelope.EntityID)
		if errors.Is(err, repo.ErrAssignmentNotActive) {
			// The offer already expired, was accepted elsewhere, or this decline was
			// already applied. There is nothing left to undo and a retry can never
			// succeed, so acknowledge it. Returning the error made Pub/Sub redeliver
			// the same message endlessly.
			logs.L().Infow("Ignoring decline for an assignment that is no longer offered", "tripID", response.TripID, "driverID", envelope.EntityID)
			return nil
		}
		return err // Trigger queues the acknowledgement and durable retry.
	case contracts.DriverCmdLocation:
		var location messaging.DriverLocationData
		if err := json.Unmarshal(envelope.Data, &location); err != nil {
			return err
		}
		riderID, err := c.svc.UpdateLocation(ctx, envelope.EntityID, location.Location.Latitude, location.Location.Longitude)
		if err != nil {
			return err
		}
		_ = riderID
		return nil // Gateway atomically persists scoped Rider location events.

	default:
		return nil
	}
}

func (c *TripConsumer) RunExpiryWorker(ctx context.Context) error {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			_, err := c.svc.ExpireOffers(ctx)
			if err != nil {
				logs.L().Warnw("Failed to expire driver offers", "error", err)
				continue
			}
			// The outbox retry event drives rematching after commit.
		}
	}
}

func (c *TripConsumer) match(ctx context.Context, raw []byte) error {
	var payload messaging.TripEventData
	if err := json.Unmarshal(raw, &payload); err != nil {
		return fmt.Errorf("decode trip event: %w", err)
	}
	candidate, err := c.svc.MatchAndReserve(ctx, payload.Trip, raw)
	if errors.Is(err, repo.ErrTripAlreadyMatched) {
		candidate, err = c.svc.ActiveOffer(ctx, payload.Trip.Id)
		if errors.Is(err, repo.ErrNoActiveOffer) {
			return nil
		}
	}
	if errors.Is(err, repo.ErrNoAvailableDriver) {
		return nil // Repository committed the terminal outcome and durable outbox event.
	}
	if err != nil {
		return err
	}
	if c.expiryScheduler != nil {
		if err := c.expiryScheduler.ScheduleOfferExpiry(ctx, payload.Trip.Id, candidate.Attempt, candidate.ExpiresAt.Add(time.Second)); err != nil {
			return fmt.Errorf("schedule driver offer expiry: %w", err)
		}
	}
	logs.L().Infow("Reserved nearby driver", "tripID", payload.Trip.Id, "driverID", candidate.Driver.Id, "distanceMeters", candidate.Distance)
	if candidate.ScheduledDirect {
		return c.acceptScheduled(ctx, payload.Trip.Id, candidate)
	}
	return nil
}

// acceptScheduled assigns a scheduled ride to the driver who claimed it and
// checked in, through the same accept command a tap sends. Trip-service treats
// a repeat accept by the same driver as done, so a tap or a redelivery is safe.
func (c *TripConsumer) acceptScheduled(ctx context.Context, tripID string, candidate *repo.Candidate) error {
	data, err := json.Marshal(messaging.DriverTripResponseData{Driver: candidate.Driver, TripID: tripID})
	if err != nil {
		return err
	}
	if err := c.bus.Producer.SendMessageAndWait(ctx, contracts.DriverCmdTripAccept, &contracts.EventMessage{EntityID: candidate.Driver.Id, Data: data}, 5*time.Second); err != nil {
		return fmt.Errorf("assign scheduled ride: %w", err)
	}
	logs.L().Infow("Assigned scheduled ride to its driver", "tripID", tripID, "driverID", candidate.Driver.Id)
	return nil
}
