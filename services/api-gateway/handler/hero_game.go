package handler

import (
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
)

// Heroes Game layer, slice 1. XP is never money and never promotes a rank; points per
// event are Admin settings (heroes_settings.xp_values) and start at 0.

var heroXPEvents = []string{"venue_listed", "owner_claimed", "venue_live", "venue_orders", "driver_signed_up", "driver_first_online"}
var heroGoalNames = []string{"Easy", "Steady", "Hustle"}

type heroGamePrefs struct {
	Onboarded    bool            `json:"onboarded"`
	Area         string          `json:"area"`
	Goal         string          `json:"goal"`
	Reminders    map[string]bool `json:"reminders"`
	ReminderTime string          `json:"reminderTime"`
	ShowOnLeague bool            `json:"showOnLeague"`
}

type heroXPEntry struct {
	XP   int       `json:"xp"`
	Text string    `json:"text"`
	Kind string    `json:"kind"`
	At   time.Time `json:"at"`
}

func heroXPKind(event string) string {
	if strings.HasPrefix(event, "driver_") {
		return "Drivers"
	}
	return "Venues"
}

func defaultHeroGamePrefs() heroGamePrefs {
	return heroGamePrefs{Goal: "Steady", Reminders: map[string]bool{"streak": true, "venue": true, "league": true, "tips": false, "drivers": true, "earnings": true}, ReminderTime: "6 pm", ShowOnLeague: true}
}

func (a *heroesAPI) readGamePrefs(c *gin.Context) (heroGamePrefs, bool, error) {
	p := defaultHeroGamePrefs()
	var reminders []byte
	err := a.pool.QueryRow(c.Request.Context(), `SELECT onboarded,area,goal,reminders,reminder_time,show_on_league FROM hero_game_prefs WHERE hero_id=$1::uuid`, heroID(c)).
		Scan(&p.Onboarded, &p.Area, &p.Goal, &reminders, &p.ReminderTime, &p.ShowOnLeague)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, false, nil
	}
	if err == nil {
		err = json.Unmarshal(reminders, &p.Reminders)
	}
	return p, true, err
}

// GET /heroes/game: records any new XP events, then returns today's progress,
// the last 90 days, days won and the XP history.
func (a *heroesAPI) game(c *gin.Context) {
	ctx, hero := c.Request.Context(), heroID(c)
	if _, err := a.pool.Exec(ctx, `SELECT sync_hero_xp($1::uuid)`, hero); err != nil {
		heroFailure(c)
		return
	}
	prefs, prefsSaved, err := a.readGamePrefs(c)
	if err != nil {
		heroFailure(c)
		return
	}
	var todayGoal string
	if err = a.pool.QueryRow(ctx, `SELECT COALESCE((SELECT CASE WHEN goal_from>(now() AT TIME ZONE 'Africa/Lagos')::date AND previous_goal IS NOT NULL THEN previous_goal ELSE goal END FROM hero_game_prefs WHERE hero_id=$1::uuid),'Steady')`, hero).Scan(&todayGoal); err != nil {
		heroFailure(c)
		return
	}
	var goalsRaw []byte
	var xpToday, xp90 int
	var wonToday bool
	err = a.pool.QueryRow(ctx, `SELECT s.goal_xp,
 COALESCE((SELECT sum(points) FROM hero_xp_ledger WHERE hero_id=$1::uuid AND (occurred_at AT TIME ZONE 'Africa/Lagos')::date=(now() AT TIME ZONE 'Africa/Lagos')::date),0),
 COALESCE((SELECT sum(points) FROM hero_xp_ledger WHERE hero_id=$1::uuid AND occurred_at>now()-interval '90 days'),0),
 EXISTS(SELECT 1 FROM hero_days_won WHERE hero_id=$1::uuid AND day=(now() AT TIME ZONE 'Africa/Lagos')::date)
 FROM heroes_settings s WHERE s.id=1`, hero).Scan(&goalsRaw, &xpToday, &xp90, &wonToday)
	if err != nil {
		heroFailure(c)
		return
	}
	goals := map[string]int{}
	if json.Unmarshal(goalsRaw, &goals) != nil {
		heroFailure(c)
		return
	}
	daysWon := []string{}
	rows, err := a.pool.Query(ctx, `SELECT to_char(day,'YYYY-MM-DD') FROM hero_days_won WHERE hero_id=$1::uuid AND day>(now() AT TIME ZONE 'Africa/Lagos')::date-90 ORDER BY day`, hero)
	if err != nil {
		heroFailure(c)
		return
	}
	for rows.Next() {
		var d string
		if err = rows.Scan(&d); err != nil {
			break
		}
		daysWon = append(daysWon, d)
	}
	rows.Close()
	if err != nil || rows.Err() != nil {
		heroFailure(c)
		return
	}
	// Streaks over the Hero's whole history: runs of consecutive days won. The current streak
	// ends today or yesterday, so it stays alive until today's goal is missed at midnight.
	var streak, bestStreak int
	if err = a.pool.QueryRow(ctx, `WITH d AS (
 SELECT day, day-(row_number() OVER (ORDER BY day))::int AS grp FROM hero_days_won WHERE hero_id=$1::uuid),
 runs AS (SELECT max(day) AS last, count(*)::int AS n FROM d GROUP BY grp)
SELECT COALESCE((SELECT n FROM runs WHERE last>=(now() AT TIME ZONE 'Africa/Lagos')::date-1),0), COALESCE((SELECT max(n) FROM runs),0)`, hero).Scan(&streak, &bestStreak); err != nil {
		heroFailure(c)
		return
	}
	// Events recorded before Admin set a value carry 0 points and are left out of the history.
	history := []heroXPEntry{}
	rows, err = a.pool.Query(ctx, `SELECT points,label,event,occurred_at FROM hero_xp_ledger WHERE hero_id=$1::uuid AND points<>0 ORDER BY occurred_at DESC,id DESC LIMIT 100`, hero)
	if err != nil {
		heroFailure(c)
		return
	}
	for rows.Next() {
		var e heroXPEntry
		var event string
		if err = rows.Scan(&e.XP, &e.Text, &event, &e.At); err != nil {
			break
		}
		e.Kind = heroXPKind(event)
		history = append(history, e)
	}
	rows.Close()
	if err != nil || rows.Err() != nil {
		heroFailure(c)
		return
	}
	heroData(c, gin.H{
		"xpToday": xpToday, "xp90": xp90, "goals": goals,
		"goal":   gin.H{"name": todayGoal, "xp": goals[todayGoal]},
		"dayWon": wonToday, "daysWon": daysWon, "streak": streak, "bestStreak": bestStreak,
		"history": history, "prefs": prefs, "prefsSaved": prefsSaved,
		"timezone": "Africa/Lagos",
	})
}

// GET /heroes/zones: the approved regions drivers choose their working areas from
// (same source as driver ride preferences), so Heroes and drivers share one map.
func (a *heroesAPI) zones(c *gin.Context) {
	rows, err := a.pool.Query(c.Request.Context(), `SELECT DISTINCT code,name FROM trip_geofences WHERE kind='region' AND status='approved' AND effective_from<=NOW() AND (effective_until IS NULL OR effective_until>NOW()) ORDER BY name,code`)
	if err != nil {
		heroFailure(c)
		return
	}
	defer rows.Close()
	type zone struct {
		Code string `json:"code"`
		Name string `json:"name"`
	}
	out := []zone{}
	for rows.Next() {
		var z zone
		if err = rows.Scan(&z.Code, &z.Name); err != nil {
			heroFailure(c)
			return
		}
		out = append(out, z)
	}
	if rows.Err() != nil {
		heroFailure(c)
		return
	}
	heroData(c, out)
}

// POST /heroes/game/prefs: fields left out keep their current value. area is a zone code from /heroes/zones.
func (a *heroesAPI) saveGamePrefs(c *gin.Context) {
	var b struct {
		Onboarded    *bool           `json:"onboarded"`
		Area         *string         `json:"area"`
		Goal         *string         `json:"goal"`
		Reminders    map[string]bool `json:"reminders"`
		ReminderTime *string         `json:"reminderTime"`
		ShowOnLeague *bool           `json:"showOnLeague"`
	}
	if c.ShouldBindJSON(&b) != nil {
		driverError(c, 400, "invalid_prefs", "Check your Game settings and try again")
		return
	}
	p, _, err := a.readGamePrefs(c)
	if err != nil {
		heroFailure(c)
		return
	}
	if b.Onboarded != nil {
		p.Onboarded = *b.Onboarded
	}
	if b.Area != nil {
		p.Area = strings.TrimSpace(*b.Area)
	}
	if b.Goal != nil {
		p.Goal = *b.Goal
	}
	for k, v := range b.Reminders {
		if k != "streak" && k != "venue" && k != "league" && k != "tips" && k != "drivers" && k != "earnings" {
			driverError(c, 400, "invalid_prefs", "Unknown reminder")
			return
		}
		p.Reminders[k] = v
	}
	if b.ReminderTime != nil {
		p.ReminderTime = *b.ReminderTime
	}
	if b.ShowOnLeague != nil {
		p.ShowOnLeague = *b.ShowOnLeague
	}
	if len([]rune(p.Area)) > 60 || !heroOneOf(heroGoalNames, p.Goal) || !heroOneOf([]string{"12 pm", "4 pm", "6 pm"}, p.ReminderTime) {
		driverError(c, 400, "invalid_prefs", "Choose a goal of Easy, Steady or Hustle and a reminder time of 12 pm, 4 pm or 6 pm")
		return
	}
	if b.Area != nil && p.Area != "" {
		var known bool
		if err = a.pool.QueryRow(c.Request.Context(), `SELECT EXISTS(SELECT 1 FROM trip_geofences WHERE kind='region' AND code=$1 AND status='approved' AND effective_from<=NOW() AND (effective_until IS NULL OR effective_until>NOW()))`, p.Area).Scan(&known); err != nil {
			heroFailure(c)
			return
		}
		if !known {
			driverError(c, 400, "invalid_zone", "Choose one of the available zones")
			return
		}
	}
	reminders, _ := json.Marshal(p.Reminders)
	// A goal chosen during onboarding applies today; a later change starts tomorrow (Lagos),
	// keeping the goal today began with as previous_goal.
	if _, err = a.pool.Exec(c.Request.Context(), `INSERT INTO hero_game_prefs(hero_id,onboarded,area,goal,reminders,reminder_time,show_on_league,updated_at)VALUES($1::uuid,$2,$3,$4,$5,$6,$7,now())
ON CONFLICT(hero_id)DO UPDATE SET onboarded=EXCLUDED.onboarded,area=EXCLUDED.area,goal=EXCLUDED.goal,reminders=EXCLUDED.reminders,reminder_time=EXCLUDED.reminder_time,show_on_league=EXCLUDED.show_on_league,updated_at=now(),
 previous_goal=CASE WHEN EXCLUDED.goal=hero_game_prefs.goal THEN hero_game_prefs.previous_goal WHEN NOT hero_game_prefs.onboarded THEN NULL
  WHEN hero_game_prefs.goal_from>(now() AT TIME ZONE 'Africa/Lagos')::date THEN hero_game_prefs.previous_goal ELSE hero_game_prefs.goal END,
 goal_from=CASE WHEN EXCLUDED.goal=hero_game_prefs.goal THEN hero_game_prefs.goal_from WHEN NOT hero_game_prefs.onboarded THEN NULL ELSE (now() AT TIME ZONE 'Africa/Lagos')::date+1 END`,
		heroID(c), p.Onboarded, p.Area, p.Goal, reminders, p.ReminderTime, p.ShowOnLeague); err != nil {
		heroFailure(c)
		return
	}
	heroData(c, p)
}

func heroOneOf(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// validHeroGameSettings checks Admin XP values (known events, 0 to 1,000) and goals (1 to 10,000).
func validHeroGameSettings(xp, goals map[string]int) bool {
	for k, v := range xp {
		if !heroOneOf(heroXPEvents, k) || v < 0 || v > 1000 {
			return false
		}
	}
	for _, k := range heroGoalNames {
		if v, ok := goals[k]; !ok || v < 1 || v > 10000 {
			return false
		}
	}
	return len(goals) == len(heroGoalNames)
}
