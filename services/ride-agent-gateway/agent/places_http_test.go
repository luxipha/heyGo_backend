package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestGooglePlaceDetailsDoesNotSendGETPayload(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if r.Method != "GET" || len(raw) != 0 {
			t.Errorf("details must use a bodyless GET, got %s %q", r.Method, raw)
		}
		if r.Header.Get("X-Goog-FieldMask") != "id,displayName,formattedAddress,location,addressComponents" {
			t.Error("unexpected billed fields")
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"test-id","displayName":{"text":"Test place"},"location":{"latitude":6.5,"longitude":3.4}}`))
	}))
	defer server.Close()
	p, err := (GooglePlaces{Key: "synthetic-test-key", BaseURL: server.URL, Client: server.Client()}).Resolve(context.Background(), "test-id")
	if err != nil || p.ID != "test-id" {
		t.Fatalf("resolve failed %v", err)
	}
}

func TestGooglePlaceDetailsPreservesDestinationNameAndCoordinates(t *testing.T) {
	for _, tc := range []struct{ displayName, want string }{
		{"Computer Village", "Computer Village"},
		{"", "29"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/places/computer-village" || r.Header.Get("X-Goog-FieldMask") != "id,displayName,formattedAddress,location,addressComponents" {
					t.Error("details request must preserve place ID and request its display name")
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id": "computer-village", "displayName": map[string]string{"text": tc.displayName},
					"formattedAddress": "29, Awolowo Glass House, Ikeja",
					"location":         Coordinate{Latitude: 6.6, Longitude: 3.35},
				})
			}))
			defer server.Close()
			place, err := (GooglePlaces{Key: "synthetic", BaseURL: server.URL, Client: server.Client()}).Resolve(context.Background(), "computer-village")
			if err != nil || place.Name != tc.want || place.ID != "computer-village" || place.Address != "29, Awolowo Glass House, Ikeja" || place.Location != (Coordinate{Latitude: 6.6, Longitude: 3.35}) {
				t.Fatalf("destination details changed: %+v, err=%v", place, err)
			}
		})
	}
}

func TestGoogleCanonicalDetailsKeepSelectedReference(t *testing.T) {
	for _, token := range []string{"", "selection-session-token"} {
		t.Run("session="+token, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/places/selected-allen-reference" || r.URL.Query().Get("sessionToken") != token {
					t.Errorf("selected reference or session changed: %s", r.URL)
				}
				_, _ = io.WriteString(w, `{"id":"canonical-allen-reference","displayName":{"text":"Allen Avenue"},"formattedAddress":"Allen Ave, Allen, Ikeja 101233, Lagos, Nigeria","location":{"latitude":6.6013794,"longitude":3.3521028}}`)
			}))
			defer server.Close()
			g := Gateway{Places: GooglePlaces{Key: "synthetic", BaseURL: server.URL, Client: server.Client()}}
			reply, err := g.Resolve(context.Background(), Request{SchemaVersion: 1, PlaceID: "selected-allen-reference", SessionToken: token})
			if err != nil || reply.State != "resolved" || reply.Place == nil {
				t.Fatalf("canonical details rejected: %+v, %v", reply, err)
			}
			p := reply.Place
			if p.ID != "selected-allen-reference" || p.Name != "Allen Avenue" || p.Address != "Allen Ave, Allen, Ikeja 101233, Lagos, Nigeria" || p.Location != (Coordinate{6.6013794, 3.3521028}) || p.Provider != "google" || len(reply.Candidates) != 1 || reply.Candidates[0].ID != p.ID {
				t.Fatalf("selected details changed: %+v", reply)
			}
		})
	}
}

func TestGoogleDetailsRejectInvalidReturnedReference(t *testing.T) {
	for _, id := range []string{"", "invalid reference"} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "displayName": map[string]string{"text": "Allen Avenue"}})
		}))
		_, err := (GooglePlaces{Key: "synthetic", BaseURL: server.URL, Client: server.Client()}).Resolve(context.Background(), "selected-reference")
		server.Close()
		if err == nil {
			t.Fatalf("invalid provider reference %q accepted", id)
		}
	}
}

func TestGooglePlaceCarriesAdministrativeState(t *testing.T) {
	var result googlePlace
	raw := `{"id":"verified","formattedAddress":"Ojota, Lagos","location":{"latitude":6.5,"longitude":3.4},"addressComponents":[{"longText":"Lagos","types":["administrative_area_level_1"]},{"shortText":"NG","types":["country"]}]}`
	if err := json.Unmarshal([]byte(raw), &result); err != nil {
		t.Fatal(err)
	}
	place := result.public()
	if place.State != "Lagos" || place.CountryCode != "ng" {
		t.Fatalf("state metadata missing: %+v", place)
	}
}
