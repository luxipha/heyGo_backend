package handler

import (
	"github.com/gin-gonic/gin"
	"net/http/httptest"
	"testing"
)

func TestRiderFilterValidationAndPermissions(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		query, role string
		valid       bool
		code        int
	}{
		{"status=active&minTrips=40", "operations", true, 200},
		{"createdSince=2026-12-01T00:00:00Z&openSupport=true", "support", true, 200},
		{"status=at-risk", "operations", false, 400},
		{"minTrips=-1", "operations", false, 400},
		{"minTrips=5&maxTrips=2", "operations", false, 400},
		{"createdSince=tomorrow", "operations", false, 400},
		{"openSupport=true", "operations", false, 403},
		{"marketCode=LAGOS", "onboarding", false, 403},
	} {
		t.Run(tc.query+tc.role, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest("GET", "/admin/riders?"+tc.query, nil)
			c.Set("admin", adminIdentity{Role: tc.role})
			_, valid := parseStaffRiderFilters(c)
			if valid != tc.valid || (!valid && w.Code != tc.code) {
				t.Fatalf("valid=%v code=%d", valid, w.Code)
			}
		})
	}
}
