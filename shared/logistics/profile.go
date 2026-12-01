// Package logistics contains delivery contracts shared by gateway and dispatch.
package logistics

import (
	"errors"
	"slices"
)

// Profile is a partner's declaration, never an approval or permission to dispatch.
// Version is an optimistic concurrency token; zero creates the declaration.
type Profile struct {
	WheelType      string   `json:"wheelType"`
	Purpose        string   `json:"purpose"`
	Carrier        string   `json:"carrier"`
	MaxWeightGrams int      `json:"maxWeightGrams"`
	PackageSlots   int      `json:"packageSlots"`
	Sizes          []string `json:"sizes"`
	WithPassengers bool     `json:"withPassengers"`
	Version        int64    `json:"version"`
}

func (p Profile) Validate() error {
	if !slices.Contains([]string{"car", "motorcycle", "bicycle"}, p.WheelType) {
		return errors.New("Choose car, motorcycle or bicycle")
	}
	if !slices.Contains([]string{"rides", "packages", "rides_and_packages"}, p.Purpose) {
		return errors.New("Choose a supported service purpose")
	}
	if p.WheelType != "car" && p.Purpose != "packages" {
		return errors.New("Two-wheel partners currently support packages only")
	}
	if p.Version < 0 {
		return errors.New("Version cannot be negative")
	}
	if p.Purpose == "rides" {
		if p.Carrier != "" || p.MaxWeightGrams != 0 || p.PackageSlots != 0 || len(p.Sizes) != 0 || p.WithPassengers {
			return errors.New("Ride-only profiles must not include package capacity")
		}
		return nil
	}
	if p.WheelType == "car" {
		if p.Carrier != "boot" {
			return errors.New("Choose boot capacity for a car")
		}
	} else if !slices.Contains([]string{"backpack", "box", "big_box"}, p.Carrier) {
		return errors.New("Choose a backpack, box or big box")
	}
	// Technical bounds, not a statement of safe vehicle loading. Approved capacity
	// must be separately reviewed and capped by the effective market policy.
	if p.MaxWeightGrams < 1 || p.MaxWeightGrams > 100000 || p.PackageSlots < 1 || p.PackageSlots > 20 {
		return errors.New("Package weight or number of slots is outside supported bounds")
	}
	if len(p.Sizes) == 0 || len(p.Sizes) > 4 {
		return errors.New("Choose supported package sizes")
	}
	seen := map[string]bool{}
	for _, s := range p.Sizes {
		if !slices.Contains([]string{"envelope", "small", "medium", "large"}, s) || seen[s] {
			return errors.New("Package sizes must be supported and unique")
		}
		if p.WheelType != "car" && s == "large" {
			return errors.New("Large packages currently require a car")
		}
		if p.WheelType != "car" && p.Carrier == "backpack" && s == "medium" {
			return errors.New("Medium packages require a box")
		}
		seen[s] = true
	}
	if p.WithPassengers && (p.WheelType != "car" || p.Purpose != "rides_and_packages") {
		return errors.New("Carrying packages with passengers requires a car enabled for both services")
	}
	return nil
}
