package handler

import (
	"slices"
	"testing"
)

func TestLogisticsAndPackagesReviewPermissions(t *testing.T) {
	for _, tt := range []struct{ method, path, want string }{
		{"GET", "/admin/drivers/:driverID/logistics-profile", permissionDriverRead},
		{"POST", "/admin/drivers/:driverID/packages-review", permissionDriverWrite},
	} {
		if got := adminRoutePermission(tt.method, tt.path); got != tt.want {
			t.Fatalf("%s %s = %s want %s", tt.method, tt.path, got, tt.want)
		}
	}
}

func TestInspectionRequirementsFollowVehicleType(t *testing.T) {
	for _, tt := range []struct {
		vehicle      string
		angles       []string
		safetyChecks []string
	}{
		{"car", []string{"front", "rear", "left", "right", "front_interior", "rear_interior", "vin"}, []string{"tyres", "brakes", "lights", "seatbelts", "mirrors", "windscreen", "doors"}},
		{"motorcycle", []string{"front", "rear", "left", "right", "plate", "delivery_box"}, []string{"tyres", "brakes", "lights", "mirrors"}},
		{"bicycle", []string{"front", "rear", "left", "right", "delivery_box"}, []string{"tyres", "brakes"}},
	} {
		if got := requiredPhotoAngles(tt.vehicle); !slices.Equal(got, tt.angles) {
			t.Fatalf("%s photos = %v", tt.vehicle, got)
		}
		if got := conditionChecksFor(tt.vehicle); !slices.Equal(got, tt.safetyChecks) {
			t.Fatalf("%s checks = %v", tt.vehicle, got)
		}
	}
	if slices.Contains(allowedPhotoAngles("bicycle"), "vin") || !slices.Contains(allowedPhotoAngles("car"), "vin") {
		t.Fatal("allowed photos do not follow the vehicle type")
	}
}
