package handler

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/luxipha/heyGo_backend/services/ride-agent-gateway/agent"
)

type interstateCityArea struct {
	State  string
	Center agent.Coordinate
}

var interstateAreas = map[string]interstateCityArea{
	"Ijebu Ode":  {State: "Ogun"},
	"Benin City": {State: "Edo"},
	"Akure":      {State: "Ondo"},
	"Ekiti":      {State: "Ekiti"},
	"Onitsha":    {State: "Anambra"},
	"Lagos":      {"Lagos", agent.Coordinate{Latitude: 6.5244, Longitude: 3.3792}},
	"Enugu":      {"Enugu", agent.Coordinate{Latitude: 6.4483, Longitude: 7.5139}},
	"Benin":      {"Edo", agent.Coordinate{Latitude: 6.335, Longitude: 5.6037}},
	"Owerri":     {"Imo", agent.Coordinate{Latitude: 5.4891, Longitude: 7.0176}},
	"Ibadan":     {"Oyo", agent.Coordinate{Latitude: 7.3775, Longitude: 3.947}},
	"Abeokuta":   {"Ogun", agent.Coordinate{Latitude: 7.1475, Longitude: 3.3619}},
}

func interstatePlaceMatches(city string, p agent.Place) bool {
	area, ok := interstateAreas[city]
	return ok && interstatePlaceMatchesArea(area, p)
}
func interstatePlaceMatchesArea(area interstateCityArea, p agent.Place) bool {
	norm := func(s string) string {
		return strings.TrimSpace(strings.TrimSuffix(strings.ToLower(strings.TrimSpace(s)), " state"))
	}
	return strings.EqualFold(p.CountryCode, "ng") && norm(p.State) == norm(area.State) && agent.ValidLocation(p.Location) && p.ID != "" && validInterstatePoint(p.Name)
}
func (a *interstateAPI) cityArea(ctx context.Context, city string) (interstateCityArea, error) {
	if area, ok := interstateAreas[city]; ok {
		return area, nil
	}
	reply, err := callRideAgent(ctx, agent.Request{SchemaVersion: 1, Message: city + ", Nigeria"})
	if err == nil {
		for _, p := range reply.Candidates {
			if strings.EqualFold(strings.TrimSpace(p.Name), strings.TrimSpace(city)) && strings.EqualFold(p.CountryCode, "ng") && p.State != "" && agent.ValidLocation(p.Location) {
				return interstateCityArea{State: p.State, Center: p.Location}, nil
			}
		}
	}
	return interstateCityArea{}, &interstateProblem{400, "invalid_interstate_city", "Choose a Nigerian city from the search results."}
}

// meetingPoint resolves the map place the Driver chose. When no place was
// chosen (the map search found nothing or was unavailable), it accepts the
// spot the Driver typed; that point has no map place and is not saved to the
// Driver's previously used places.
func (a *interstateAPI) meetingPoint(ctx context.Context, city, id, typed, area string) (agent.Place, error) {
	if strings.TrimSpace(id) == "" {
		typed = strings.TrimSpace(typed)
		if !validInterstatePoint(typed) {
			return agent.Place{}, &interstateProblem{400, "invalid_interstate_points", "Add a pickup and drop-off point riders can find."}
		}
		area = strings.TrimSpace(area)
		if len([]rune(area)) > 120 {
			area = string([]rune(area)[:120])
		}
		return agent.Place{Name: typed, Address: area}, nil
	}
	return a.resolvePoint(ctx, city, id)
}

// interstatePlaceJSON is the stored map place, or NULL for a typed point.
func interstatePlaceJSON(p agent.Place) any {
	if p.ID == "" {
		return nil
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return nil
	}
	return raw
}

func (a *interstateAPI) resolvePoint(ctx context.Context, city, id string) (agent.Place, error) {
	var p agent.Place
	if id == "" || len(id) > 256 {
		return p, &interstateProblem{400, "interstate_place_required", "Choose an address from the search results."}
	}
	if a.resolvePlace != nil {
		var err error
		p, err = a.resolvePlace(ctx, id)
		if err != nil {
			return p, err
		}
	} else {
		reply, err := callRideAgent(ctx, agent.Request{SchemaVersion: 1, PlaceID: id})
		if err != nil || reply.Place == nil || reply.State != "resolved" {
			return p, &interstateProblem{503, "interstate_places_unavailable", "This address could not be checked. Please try again."}
		}
		p = *reply.Place
	}
	if city == "" {
		if p.ID == id && strings.EqualFold(p.CountryCode, "ng") && p.State != "" && agent.ValidLocation(p.Location) {
			return p, nil
		}
		return p, &interstateProblem{400, "invalid_interstate_city", "Choose a Nigerian city from the search results."}
	}
	area, err := a.cityArea(ctx, city)
	if err != nil {
		return p, err
	}
	if p.ID != id || !interstatePlaceMatchesArea(area, p) {
		return p, &interstateProblem{400, "interstate_place_outside_area", "Choose an address in the selected departure or destination state."}
	}
	return p, nil
}
func (a *interstateAPI) placeConfig(c *gin.Context) {
	p, err := readInterstatePolicy(c.Request.Context(), a.pool)
	if err != nil {
		interstateFail(c, err)
		return
	}
	cities := []gin.H{}
	for _, city := range interstateCities {
		v := interstateAreas[city]
		cities = append(cities, gin.H{"name": city, "state": v.State, "center": v.Center})
	}
	c.Header("Cache-Control", "private, no-store")
	heroData(c, gin.H{"cities": cities, "minNoticeMinutes": p.MinNotice, "maxAdvanceDays": 60, "serverTime": a.clock(), "enabled": p.Enabled})
}
func (a *interstateAPI) places(c *gin.Context) {
	city, ok := interstateCity(c.Query("city"))
	if !ok && c.Query("city") != "" {
		driverError(c, 400, "invalid_interstate_city", "Choose a supported city.")
		return
	}
	ctx := c.Request.Context()
	q := strings.TrimSpace(c.Query("q"))
	var area interstateCityArea
	if city != "" {
		var err error
		area, err = a.cityArea(ctx, city)
		if err != nil {
			interstateFail(c, err)
			return
		}
	}
	if q == "" && city == "" {
		driverError(c, 400, "invalid_interstate_search", "Enter a city to search.")
		return
	}
	if q == "" {
		rows, err := a.pool.Query(ctx, `SELECT place FROM driver_interstate_places WHERE driver_id=$1::uuid AND city=$2 ORDER BY used_at DESC LIMIT 8`, driverID(c), city)
		if err != nil {
			interstateFail(c, err)
			return
		}
		defer rows.Close()
		out := []agent.Place{}
		for rows.Next() {
			var raw []byte
			var p agent.Place
			if err = rows.Scan(&raw); err != nil {
				interstateFail(c, err)
				return
			}
			if json.Unmarshal(raw, &p) == nil && interstatePlaceMatchesArea(area, p) {
				out = append(out, p)
			}
		}
		if err = rows.Err(); err != nil {
			interstateFail(c, err)
			return
		}
		heroData(c, gin.H{"places": out})
		return
	}
	if len([]rune(q)) < 3 || len(q) > 120 {
		driverError(c, 400, "invalid_interstate_search", "Enter at least 3 characters to search.")
		return
	}
	var bias *agent.Coordinate
	if agent.ValidLocation(area.Center) {
		bias = &area.Center
	}
	query := q + ", " + city + ", " + area.State + ", Nigeria"
	if city == "" {
		query = q + ", Nigeria"
	}
	reply, err := callRideAgent(ctx, agent.Request{SchemaVersion: 1, Message: query, Bias: bias})
	if err != nil {
		driverError(c, 503, "interstate_places_unavailable", "Address search is unavailable. Please try again.")
		return
	}
	out := []agent.Place{}
	for _, p := range reply.Candidates {
		if (city == "" && strings.EqualFold(p.CountryCode, "ng") && p.State != "" && agent.ValidLocation(p.Location)) || (city != "" && interstatePlaceMatchesArea(area, p)) {
			out = append(out, p)
		}
	}
	c.Header("Cache-Control", "private, no-store")
	heroData(c, gin.H{"places": out})
}
func (a *interstateAPI) resolvePlacePoint(c *gin.Context) {
	var b struct {
		City    string `json:"city"`
		PlaceID string `json:"placeId"`
	}
	if c.ShouldBindJSON(&b) != nil {
		driverError(c, 400, "invalid_interstate_place", "Choose an address.")
		return
	}
	city, ok := interstateCity(b.City)
	if !ok && b.City != "" {
		driverError(c, 400, "invalid_interstate_city", "Choose a supported city.")
		return
	}
	p, err := a.resolvePoint(c.Request.Context(), city, b.PlaceID)
	if err != nil {
		interstateFail(c, err)
		return
	}
	heroData(c, p)
}
func saveInterstatePlace(ctx context.Context, tx pgx.Tx, driver, city string, p agent.Place) error {
	if p.ID == "" {
		return nil
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO driver_interstate_places(driver_id,city,place_id,place)VALUES($1::uuid,$2,$3,$4) ON CONFLICT(driver_id,city,place_id) DO UPDATE SET place=EXCLUDED.place,used_at=NOW()`, driver, city, p.ID, raw)
	return err
}
