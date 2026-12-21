package handler

import (
	"context"
	"encoding/json"
	"github.com/luxipha/heyGo_backend/services/ride-agent-gateway/agent"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestInterstatePlaceRequiresProviderState(t *testing.T) {
	p := agent.Place{ID: "verified", Name: "Pickup gate", Address: "Lagos", State: "Oyo State", CountryCode: "ng", Location: agent.Coordinate{Latitude: 7.37, Longitude: 3.94}}
	if interstatePlaceMatches("Lagos", p) {
		t.Fatal("typed Lagos address bypassed Oyo state")
	}
	if !interstatePlaceMatches("Ibadan", p) {
		t.Fatal("verified Oyo point rejected")
	}
	p.CountryCode = ""
	if interstatePlaceMatches("Ibadan", p) {
		t.Fatal("unverified country accepted")
	}
	p.CountryCode = "ng"
	p.State = ""
	if interstatePlaceMatches("Ibadan", p) {
		t.Fatal("missing state accepted")
	}
}
func TestInterstateResolveDoesNotTrustPlaceReference(t *testing.T) {
	a := interstateAPI{resolvePlace: func(context.Context, string) (agent.Place, error) {
		return agent.Place{ID: "different", Name: "Gate", State: "Lagos", CountryCode: "ng", Location: agent.Coordinate{Latitude: 6.5, Longitude: 3.4}}, nil
	}}
	if _, err := a.resolvePoint(context.Background(), "Lagos", "submitted"); err == nil {
		t.Fatal("provider returned another place ID")
	}
}

func TestInterstateCustomCityRequiresVerifiedNigerianState(t *testing.T) {
	city := agent.Place{ID: "city", Name: "Abuja", State: "Federal Capital Territory", CountryCode: "ng", Location: agent.Coordinate{Latitude: 9.07, Longitude: 7.39}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(agent.Response{SchemaVersion: 1, State: "clarification", ConfirmationRequired: true, Candidates: []agent.Place{city}})
	}))
	defer srv.Close()
	t.Setenv("RIDE_AGENT_URL", srv.URL)
	t.Setenv("RIDE_AGENT_INTERNAL_TOKEN", strings.Repeat("x", 32))
	t.Setenv("RIDE_AGENT_AUDIENCE", "")
	a := interstateAPI{resolvePlace: func(context.Context, string) (agent.Place, error) {
		return agent.Place{ID: "point", Name: "Jabi Park", State: "Lagos", CountryCode: "ng", Location: agent.Coordinate{Latitude: 6.5, Longitude: 3.4}}, nil
	}}
	area, err := a.cityArea(context.Background(), "Abuja")
	if err != nil || area.State != city.State {
		t.Fatalf("custom city: %v %v", area, err)
	}
	if _, err = a.resolvePoint(context.Background(), "Abuja", "point"); err == nil {
		t.Fatal("custom city accepted wrong-state point")
	}
	city.CountryCode = "gh"
	if _, err = a.cityArea(context.Background(), "Abuja"); err == nil {
		t.Fatal("non-Nigerian city accepted")
	}
}
