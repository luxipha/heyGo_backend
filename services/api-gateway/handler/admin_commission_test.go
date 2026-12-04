package handler

import (
	"encoding/json"
	"testing"
)

func TestCommissionPolicyRequiresExplicitFinancialTerms(t *testing.T) {
	for _, body := range []string{
		`{"service":"logistics.express","marketCode":"TEST","enabled":true,"commissionBps":1500,"cancellationBeforePickupBps":0,"returnFareBps":2500,"reason":"Test"}`,
		`{"service":"rides","marketCode":"TEST","enabled":false,"commissionBps":2000,"cancellationBeforePickupBps":0,"returnFareBps":0,"reason":"Test"}`,
	} {
		var p commissionPolicy
		if e := json.Unmarshal([]byte(body), &p); e != nil || !validCommissionPolicy(p) {
			t.Fatalf("valid explicit policy rejected %v", e)
		}
	}
	for _, body := range []string{
		`{"service":"logistics.express","marketCode":"TEST","enabled":true,"reason":"No rates"}`,
		`{"service":"logistics.express","marketCode":"TEST","enabled":true,"commissionBps":null,"cancellationBeforePickupBps":0,"returnFareBps":2500,"reason":"Test"}`,
		`{"service":"logistics.express","marketCode":"TEST","enabled":true,"commissionBps":10001,"cancellationBeforePickupBps":0,"returnFareBps":2500,"reason":"Test"}`,
		`{"service":"logistics.express","marketCode":"TEST","enabled":true,"commissionBps":1500,"cancellationBeforePickupBps":100,"returnFareBps":2500,"reason":"Test"}`,
	} {
		var p commissionPolicy
		if e := json.Unmarshal([]byte(body), &p); e == nil && validCommissionPolicy(p) {
			t.Fatal("invalid or implicit policy accepted")
		}
	}
}
