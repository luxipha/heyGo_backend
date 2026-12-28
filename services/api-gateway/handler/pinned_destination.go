package handler

import (
	"errors"
	"fmt"
	"github.com/luxipha/heyGo_backend/services/api-gateway/types"
	"github.com/luxipha/heyGo_backend/services/ride-agent-gateway/agent"
	"strings"
	"unicode"
)

// The coordinate identity is internal metadata, never a provider place ID.
// Routing and service-map checks still use the exact user-confirmed point.
func pinnedPreviewDestination(p types.PreviewTripRequest) (*agent.Place, error) {
	if p.SchemaVersion != 1 || p.DestinationSource != "pin" || p.DestinationPlaceID != "" || !validCoordinate(p.Destination.Latitude, p.Destination.Longitude) {
		return nil, errors.New("Confirm valid destination coordinates and omit destinationPlaceId for a pin")
	}
	// The app's device geocoding names the pin (display only, like a device
	// pickup); the exact pinned coordinates are still what is routed.
	name, address := strings.TrimSpace(p.DestinationName), strings.TrimSpace(p.DestinationAddress)
	for _, value := range []string{name, address} {
		if len([]rune(value)) > 500 || strings.ContainsFunc(value, unicode.IsControl) {
			return nil, errors.New("Destination address allows at most 500 characters without control characters")
		}
	}
	if name == "" {
		name = address
	}
	if name == "" {
		name = "Pinned destination"
	}
	return &agent.Place{ID: fmt.Sprintf("pin:%.7f,%.7f", p.Destination.Latitude, p.Destination.Longitude), Name: name, Address: address, Provider: "pin", Location: agent.Coordinate{Latitude: p.Destination.Latitude, Longitude: p.Destination.Longitude}}, nil
}
