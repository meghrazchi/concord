package libdnszone

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/digitalocean/godo"
	"github.com/libdns/digitalocean"
	"github.com/libdns/libdns"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// DigitalOcean is the DigitalOcean DNS provider (api.digitalocean.com). The
// customer creates a personal access token with custom scopes (domain:read,
// domain:create, domain:update, domain:delete); DigitalOcean cannot limit a
// token to one domain.
//
// libdns/digitalocean has three gaps that this driver closes:
//
//   - It deletes by record ID and the IDs come only from GetRecords, so
//     digitalOceanProvider finds the matching records first and deletes those.
//   - It drops the priority, weight and port of MX and SRV records on both
//     reads and writes, so those types are never written (UnwritableTypes) and
//     their reads carry no priority.
//   - It returns a CNAME target as DigitalOcean stores it, relative to the
//     zone unless it ends in a dot, so reads make it absolute.
func DigitalOcean() Factory {
	return Factory{
		Info: ports.DNSProviderInfo{
			Name: "digitalocean", Title: "DigitalOcean",
			Fields: []ports.DNSCredentialField{{
				Name: "api_token", Required: true,
				Description: "A DigitalOcean personal access token with the custom scopes domain:read, domain:create, domain:update and domain:delete.",
			}},
		},
		UnwritableTypes: []model.DNSRecordType{model.DNSTypeMX, model.DNSTypeSRV},
		New: func(c map[string]string, _ *http.Client) (Provider, error) {
			if c["api_token"] == "" {
				return nil, errors.New("digitalocean: api_token is required")
			}
			return &digitalOceanProvider{inner: &digitalocean.Provider{APIToken: c["api_token"]}}, nil
		},
		Classify: classifyDigitalOcean,
	}
}

// digitalOceanProvider adds ID-based deletes and absolute CNAME targets to
// the libdns/digitalocean provider.
type digitalOceanProvider struct {
	inner Provider
}

// GetRecords implements libdns.RecordGetter.
func (p *digitalOceanProvider) GetRecords(ctx context.Context, zone string) ([]libdns.Record, error) {
	records, err := p.inner.GetRecords(ctx, zone)
	if err != nil {
		return nil, err //nolint:wrapcheck // classified by the registry
	}
	for i, record := range records {
		if entry, ok := record.(digitalocean.DNS); ok && strings.EqualFold(entry.Record.Type, "CNAME") {
			entry.Record.Data = libdns.AbsoluteName(entry.Record.Data, zone)
			records[i] = entry
		}
	}
	return records, nil
}

// AppendRecords implements libdns.RecordAppender.
func (p *digitalOceanProvider) AppendRecords(ctx context.Context, zone string, records []libdns.Record) ([]libdns.Record, error) {
	return p.inner.AppendRecords(ctx, zone, records) //nolint:wrapcheck // classified by the registry
}

// DeleteRecords implements libdns.RecordDeleter: it deletes the records of
// the zone that equal one of records in name, type and data. Records the
// zone does not have are ignored.
func (p *digitalOceanProvider) DeleteRecords(ctx context.Context, zone string, records []libdns.Record) ([]libdns.Record, error) {
	existing, err := p.GetRecords(ctx, zone)
	if err != nil {
		return nil, err
	}
	var withIDs []libdns.Record
	for _, have := range existing {
		if containsSameRecord(records, have) {
			withIDs = append(withIDs, have)
		}
	}
	if len(withIDs) == 0 {
		return nil, nil
	}
	return p.inner.DeleteRecords(ctx, zone, withIDs) //nolint:wrapcheck // classified by the registry
}

// containsSameRecord reports whether records has one with the name, type and
// data of target, compared without case and without a trailing dot.
func containsSameRecord(records []libdns.Record, target libdns.Record) bool {
	want := target.RR()
	for _, record := range records {
		got := record.RR()
		if strings.EqualFold(got.Name, want.Name) && strings.EqualFold(got.Type, want.Type) &&
			sameRecordData(got.Type, got.Data, want.Data) {
			return true
		}
	}
	return false
}

func sameRecordData(recordType, a, b string) bool {
	if strings.EqualFold(recordType, "TXT") {
		return a == b
	}
	return strings.EqualFold(strings.TrimSuffix(a, "."), strings.TrimSuffix(b, "."))
}

// classifyDigitalOcean classifies by the HTTP status of the API error.
func classifyDigitalOcean(err error) (model.DNSProviderErrorCode, bool) {
	var apiErr *godo.ErrorResponse
	if errors.As(err, &apiErr) && apiErr.Response != nil {
		return ByStatus(apiErr.Response.StatusCode, false), true
	}
	return "", false
}
