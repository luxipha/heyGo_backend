package logistics

import "testing"

func TestProfileValidation(t *testing.T) {
	base := Profile{WheelType: "car", Purpose: "rides_and_packages", Carrier: "boot", MaxWeightGrams: 10000, PackageSlots: 3, Sizes: []string{"small"}, WithPassengers: true}
	tests := []struct {
		name   string
		change func(*Profile)
		valid  bool
	}{
		{"car both", func(p *Profile) {}, true},
		{"car rides only", func(p *Profile) { *p = Profile{WheelType: "car", Purpose: "rides"} }, true},
		{"motorcycle", func(p *Profile) {
			p.WheelType = "motorcycle"
			p.Purpose = "packages"
			p.Carrier = "box"
			p.WithPassengers = false
		}, true},
		{"bicycle", func(p *Profile) {
			p.WheelType = "bicycle"
			p.Purpose = "packages"
			p.Carrier = "backpack"
			p.WithPassengers = false
		}, true},
		{"unknown wheels", func(p *Profile) { p.WheelType = "truck" }, false},
		{"two wheel passenger", func(p *Profile) { p.WheelType = "motorcycle"; p.Carrier = "box" }, false},
		{"zero weight", func(p *Profile) { p.MaxWeightGrams = 0 }, false},
		{"overweight", func(p *Profile) { p.MaxWeightGrams = 100001 }, false},
		{"no capacity", func(p *Profile) { p.PackageSlots = 0 }, false},
		{"too many slots", func(p *Profile) { p.PackageSlots = 21 }, false},
		{"empty sizes", func(p *Profile) { p.Sizes = nil }, false},
		{"duplicate sizes", func(p *Profile) { p.Sizes = []string{"small", "small"} }, false},
		{"unknown size", func(p *Profile) { p.Sizes = []string{"huge"} }, false},
		{"invalid carrier", func(p *Profile) { p.Carrier = "box" }, false},
		{"stale invalid version", func(p *Profile) { p.Version = -1 }, false},
		{"ride only capacity", func(p *Profile) { p.Purpose = "rides" }, false},
		{"two wheel large", func(p *Profile) {
			p.WheelType = "bicycle"
			p.Purpose = "packages"
			p.Carrier = "box"
			p.WithPassengers = false
			p.Sizes = []string{"large"}
		}, false},
		{"backpack medium", func(p *Profile) {
			p.WheelType = "bicycle"
			p.Purpose = "packages"
			p.Carrier = "backpack"
			p.WithPassengers = false
			p.Sizes = []string{"medium"}
		}, false},
		{"packages passenger toggle", func(p *Profile) { p.Purpose = "packages" }, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := base
			tt.change(&p)
			if err := p.Validate(); (err == nil) != tt.valid {
				t.Fatalf("valid=%v err=%v", tt.valid, err)
			}
		})
	}
}
