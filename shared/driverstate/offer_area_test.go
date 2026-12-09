package driverstate

import (
	"encoding/json"
	"testing"
)

func TestDeliveryOfferAreaKeepsOnlyTheArea(t *testing.T) {
	cases := map[string]string{
		`{"address":"12 Allen Avenue, Ikeja","landmark":"Opposite the bank","latitude":6.6018,"longitude":3.3515}`: `{"address":"Ikeja"}`,
		`{"address":"Computer Village, Ikeja , "}`:           `{"address":"Ikeja"}`,
		`{"address":"Plot 4, Admiralty Way, Lekki Phase 1"}`: `{"address":"Lekki Phase 1"}`,
		`{"address":"Ikeja"}`:                                ``,
		`{"latitude":6.6}`:                                   ``,
		``:                                                   ``,
	}
	for in, want := range cases {
		got := DeliveryOfferArea(json.RawMessage(in))
		if string(got) != want {
			t.Errorf("DeliveryOfferArea(%s) = %s, want %s", in, got, want)
		}
	}
}
