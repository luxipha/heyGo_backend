package driverstate

import (
	"encoding/json"
	"strings"
)

// DeliveryOfferArea keeps only the area of a delivery place for a job that is not yet
// accepted: the last comma-separated part of its address ("12 Allen Avenue,
// Ikeja" -> "Ikeja"). Coordinates, landmarks and the street are dropped. Nil
// when the address has no separate area part, so nothing more precise is sent.
func DeliveryOfferArea(raw json.RawMessage) json.RawMessage {
	var place struct {
		Address string `json:"address"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &place) != nil {
		return nil
	}
	var parts []string
	for _, part := range strings.Split(place.Address, ",") {
		if part = strings.TrimSpace(part); part != "" {
			parts = append(parts, part)
		}
	}
	if len(parts) < 2 {
		return nil
	}
	out, err := json.Marshal(map[string]string{"address": parts[len(parts)-1]})
	if err != nil {
		return nil
	}
	return out
}
