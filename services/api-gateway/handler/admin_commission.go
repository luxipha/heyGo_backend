package handler

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"regexp"
	"strings"
)

type commissionPolicy struct {
	ID           string `json:"id"`
	Version      int64  `json:"version"`
	Service      string `json:"service"`
	Market       string `json:"marketCode"`
	Enabled      bool   `json:"enabled"`
	Rate         int    `json:"commissionBps"`
	BeforePickup int    `json:"cancellationBeforePickupBps"`
	ReturnFare   int    `json:"returnFareBps"`
	Reason       string `json:"reason"`
}

func (p *commissionPolicy) UnmarshalJSON(data []byte) error {
	type plain commissionPolicy
	var value plain
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if e := decoder.Decode(&value); e != nil {
		return e
	}
	var fields map[string]json.RawMessage
	if e := json.Unmarshal(data, &fields); e != nil {
		return e
	}
	for _, key := range []string{"commissionBps", "cancellationBeforePickupBps", "returnFareBps", "enabled"} {
		raw, ok := fields[key]
		if !ok || string(raw) == "null" {
			return fmt.Errorf("%s is required", key)
		}
	}
	*p = commissionPolicy(value)
	return nil
}

func validCommissionPolicy(p commissionPolicy) bool {
	return regexp.MustCompile(`^[a-z][a-z0-9_.-]{0,63}$`).MatchString(p.Service) && len(p.Market) > 0 && len(p.Market) <= 64 && p.Rate >= 0 && p.Rate <= 10000 && p.BeforePickup == 0 && p.ReturnFare >= 0 && p.ReturnFare <= 10000 && len(strings.TrimSpace(p.Reason)) > 0 && len(p.Reason) <= 500
}
func (a *adminAPI) commissionPolicies(c *gin.Context) {
	rows, e := a.pool.Query(c.Request.Context(), `SELECT id::text,version,service,market_code,enabled,commission_bps,cancellation_before_pickup_bps,return_fare_bps,reason FROM service_commission_policies ORDER BY service,market_code,version DESC`)
	if e != nil {
		deliveryResult(c, nil, e)
		return
	}
	defer rows.Close()
	items := []commissionPolicy{}
	for rows.Next() {
		var p commissionPolicy
		if e = rows.Scan(&p.ID, &p.Version, &p.Service, &p.Market, &p.Enabled, &p.Rate, &p.BeforePickup, &p.ReturnFare, &p.Reason); e != nil {
			deliveryResult(c, nil, e)
			return
		}
		items = append(items, p)
	}
	if e = rows.Err(); e != nil {
		deliveryResult(c, nil, e)
		return
	}
	heroData(c, items)
}
func (a *adminAPI) saveCommissionPolicy(c *gin.Context) {
	var p commissionPolicy
	if !deliveryBody(c, &p) {
		return
	}
	if !validCommissionPolicy(p) {
		driverError(c, 400, "invalid_commission_policy", "Check the commission and return policy.")
		return
	}
	ctx := c.Request.Context()
	tx, e := a.pool.Begin(ctx)
	if e != nil {
		deliveryResult(c, nil, e)
		return
	}
	defer tx.Rollback(ctx)
	if _, e = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "commission-policy:"+p.Service+":"+p.Market); e != nil {
		deliveryResult(c, nil, e)
		return
	}
	var current int64
	e = tx.QueryRow(ctx, `SELECT version FROM service_commission_policies WHERE service=$1 AND market_code=$2 ORDER BY version DESC LIMIT 1`, p.Service, p.Market).Scan(&current)
	if e != nil && !errors.Is(e, pgx.ErrNoRows) {
		deliveryResult(c, nil, e)
		return
	}
	if current != p.Version {
		driverError(c, 409, "commission_policy_changed", "Refresh before saving the commission policy.")
		return
	}
	p.ID = uuid.NewString()
	e = tx.QueryRow(ctx, `INSERT INTO service_commission_policies(id,service,market_code,enabled,commission_bps,cancellation_before_pickup_bps,return_fare_bps,reason,created_by)VALUES($1::uuid,$2,$3,$4,$5,$6,$7,$8,$9::uuid)RETURNING version`, p.ID, p.Service, p.Market, p.Enabled, p.Rate, p.BeforePickup, p.ReturnFare, p.Reason, currentAdmin(c).ID).Scan(&p.Version)
	if e == nil {
		e = adminAudit(c, tx, "commission.policy", "", gin.H{"policyId": p.ID, "service": p.Service, "market": p.Market, "version": p.Version, "reason": p.Reason})
	}
	if e == nil {
		e = tx.Commit(ctx)
	}
	if e != nil {
		deliveryResult(c, nil, e)
		return
	}
	heroData(c, p)
}
