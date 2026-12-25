package concord

import (
	"context"
	"net/http"
)

// PlanLimits are the limits in force for an organization.
type PlanLimits struct {
	// DailySends is the recipients accepted per UTC day, all streams.
	DailySends int64 `json:"daily_sends"`
	// Mailboxes and StorageBytes are 0 when no limit is enforced.
	Mailboxes    int64 `json:"mailboxes"`
	StorageBytes int64 `json:"storage_bytes"`
	// MCPHourlyBudget is the recipients one MCP credential may send to per
	// hour.
	MCPHourlyBudget int64 `json:"mcp_hourly_budget"`
	// MaxBodyRetentionDays bounds the transactional body retention.
	MaxBodyRetentionDays int64 `json:"max_body_retention_days"`
}

// PlanUsage is the use against the limits, as metered so far.
type PlanUsage struct {
	AcceptedToday       int64 `json:"accepted_today"`
	AcceptedMonthToDate int64 `json:"accepted_month_to_date"`
	Mailboxes           int64 `json:"mailboxes"`
}

// Plan is the organization's plan with its limits and use.
type Plan struct {
	// Plan is the plan name; empty for an organization that predates plans.
	Plan   string     `json:"plan"`
	Limits PlanLimits `json:"limits"`
	Usage  PlanUsage  `json:"usage"`
}

// GetPlan returns the organization's plan, limits and use (GET /v1/plan). It
// needs usage:read.
func (c *Client) GetPlan(ctx context.Context) (*Plan, error) {
	var out Plan
	if err := c.do(ctx, http.MethodGet, "/v1/plan", nil, nil, &out, nil); err != nil {
		return nil, err
	}
	return &out, nil
}
