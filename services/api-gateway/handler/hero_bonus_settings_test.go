package handler

import "testing"

func TestValidHeroesSettings(t *testing.T) {
	ok := heroesSettings{AcceptingNew: true, LiveBonusKobo: 50000, OrdersBonusKobo: 50000, OrdersBonusCount: 5, ReviewHoursMin: 5, ReviewHoursMax: 48,
		XPValues: map[string]int{}, GoalXP: map[string]int{"Easy": 20, "Steady": 50, "Hustle": 100}}
	if !validHeroesSettings(ok) {
		t.Fatal("defaults must be valid")
	}
	bad := map[string]func(*heroesSettings){
		"negative bonus":     func(s *heroesSettings) { s.LiveBonusKobo = -1 },
		"huge bonus":         func(s *heroesSettings) { s.OrdersBonusKobo = 10000001 },
		"zero order count":   func(s *heroesSettings) { s.OrdersBonusCount = 0 },
		"huge order count":   func(s *heroesSettings) { s.OrdersBonusCount = 1001 },
		"min above max":      func(s *heroesSettings) { s.ReviewHoursMin = 49 },
		"max beyond 30 days": func(s *heroesSettings) { s.ReviewHoursMax = 721 },
		"unknown XP event":   func(s *heroesSettings) { s.XPValues = map[string]int{"nudge": 5} },
		"missing goals":      func(s *heroesSettings) { s.GoalXP = map[string]int{"Easy": 20} },
	}
	for name, mutate := range bad {
		s := ok
		mutate(&s)
		if validHeroesSettings(s) {
			t.Errorf("%s: expected rejection", name)
		}
	}
}
