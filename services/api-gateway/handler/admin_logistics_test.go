package handler

import "testing"

func TestLogisticsPolicyValidationAndPermissions(t *testing.T) {
	p := logisticsPolicy{MarketCode: "LAGOS", WheelType: "bicycle", Purpose: "packages"}
	if !validLogisticsPolicy(p) {
		t.Fatal("valid bicycle policy rejected")
	}
	p.RequiredDocuments = []string{"driver_license", "driver_license"}
	if validLogisticsPolicy(p) {
		t.Fatal("duplicate documents accepted")
	}
	p.RequiredDocuments = []string{"imaginary_document"}
	if validLogisticsPolicy(p) {
		t.Fatal("unknown document accepted")
	}
	p.RequiredDocuments = nil
	p.Purpose = "rides_and_packages"
	if validLogisticsPolicy(p) {
		t.Fatal("bicycle passenger policy accepted")
	}
	for _, tt := range []struct{ method, path, want string }{
		{"GET", "/admin/driver-requirements/logistics/policies", permissionSettings},
		{"PUT", "/admin/driver-requirements/logistics/policies", permissionSettings},
		{"POST", "/admin/drivers/:driverID/logistics-review", permissionDriverWrite},
		{"GET", "/admin/drivers/:driverID/logistics-profile", permissionDriverRead},
	} {
		if got := adminRoutePermission(tt.method, tt.path); got != tt.want {
			t.Fatalf("%s %s = %s want %s", tt.method, tt.path, got, tt.want)
		}
	}
}
