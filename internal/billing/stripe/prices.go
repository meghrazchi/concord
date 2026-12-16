package stripe

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/meghrazchi/concord/internal/billing"
)

// DefaultPriceCacheTTL is how long a lookup key resolves to the same price
// ID in memory. A price that changed is therefore used within this time on
// every replica; the old one stays valid for checkout until it is archived,
// and the next sync archives it, so the window is also the longest a
// checkout can name an archived price (it then fails once and recovers).
const DefaultPriceCacheTTL = 5 * time.Minute

const (
	// maxLookupKeysPerRequest is Stripe's limit of lookup_keys on one list.
	maxLookupKeysPerRequest = 10
	// planMetadataKey is the product metadata key that holds the plan name.
	planMetadataKey = "concord_plan"
	// stripeMonthly and stripeYearly are Stripe's recurring intervals.
	stripeMonthly = "month"
	stripeYearly  = "year"
)

var _ billing.PricePages = (*Provider)(nil)

// priceObject is the part of a Stripe price the driver reads.
type priceObject struct {
	ID         string `json:"id"`
	LookupKey  string `json:"lookup_key"`
	UnitAmount *int64 `json:"unit_amount"`
	Currency   string `json:"currency"`
	Recurring  *struct {
		Interval  string `json:"interval"`
		UsageType string `json:"usage_type"`
	} `json:"recurring"`
}

type cachedPrice struct {
	id        string
	expiresAt time.Time
}

// priceIDs resolves lookup keys to the IDs of the active prices that hold
// them (GET /v1/prices?lookup_keys[]=...), caching each for the TTL. A key
// no active price holds is an error that tells staff to run the sync.
func (p *Provider) priceIDs(ctx context.Context, keys ...string) (map[string]string, error) {
	now := p.cfg.Now()
	resolved := make(map[string]string, len(keys))
	var missing []string
	p.priceMu.Lock()
	for _, key := range keys {
		if hit, ok := p.priceCache[key]; ok && now.Before(hit.expiresAt) {
			resolved[key] = hit.id
		} else {
			missing = append(missing, key)
		}
	}
	p.priceMu.Unlock()
	for chunk := range slices.Chunk(missing, maxLookupKeysPerRequest) {
		found, err := p.listPrices(ctx, chunk, "")
		if err != nil {
			return nil, err
		}
		for _, price := range found {
			resolved[price.LookupKey] = price.ID
		}
	}
	p.priceMu.Lock()
	defer p.priceMu.Unlock()
	for _, key := range missing {
		id, ok := resolved[key]
		if !ok {
			return nil, fmt.Errorf("stripe: no active price has the lookup key %q (run concordctl admin billing sync): %w", key, billing.ErrNotConfigured)
		}
		p.priceCache[key] = cachedPrice{id: id, expiresAt: now.Add(p.cfg.PriceCacheTTL)}
	}
	return resolved, nil
}

// forgetPrices drops the cached lookups, so a sync is seen at once by this
// replica.
func (p *Provider) forgetPrices() {
	p.priceMu.Lock()
	defer p.priceMu.Unlock()
	clear(p.priceCache)
}

// listPrices returns the active prices holding any of keys (at most ten) or,
// with productID, every active price of the product.
func (p *Provider) listPrices(ctx context.Context, keys []string, productID string) ([]priceObject, error) {
	query := url.Values{}
	query.Set("active", "true")
	query.Set("limit", "100")
	for _, key := range keys {
		query.Add("lookup_keys[]", key)
	}
	if productID != "" {
		query.Set("product", productID)
	}
	var page struct {
		Data []priceObject `json:"data"`
	}
	if err := p.call(ctx, http.MethodGet, "/v1/prices", query, "", &page); err != nil {
		return nil, err
	}
	return page.Data, nil
}

// SyncPrices implements billing.PricePages. For each plan product it
// creates the product when missing, then compares the product's active
// prices with the wanted ones by lookup key:
//
//   - no price holds the key: a price is created ("missing");
//   - the price differs in amount, currency or interval: a new price is
//     created with transfer_lookup_key, which moves the key to it in one
//     step, and the old price is archived ("changed"). Subscriptions keep
//     the archived price they hold; only new checkouts use the new one;
//   - an active price that holds no wanted key (the old one of an earlier
//     run that stopped half way, or a price removed from plans.yaml) is
//     archived.
//
// The metered usage price needs the meter of MeterEventName, which is
// created when missing. With dryRun nothing is created or archived.
func (p *Provider) SyncPrices(ctx context.Context, specs []billing.PriceSpec, dryRun bool) ([]billing.Drift, error) {
	defer p.forgetPrices()
	var drift []billing.Drift
	meterID := ""
	if slices.ContainsFunc(specs, func(spec billing.PriceSpec) bool { return spec.Metered }) {
		id, meterDrift, err := p.ensureMeter(ctx, dryRun)
		if err != nil {
			return nil, err
		}
		meterID = id
		drift = append(drift, meterDrift...)
	}
	for _, productSpecs := range groupByProduct(specs) {
		productDrift, err := p.syncProductPrices(ctx, productSpecs, meterID, dryRun)
		drift = append(drift, productDrift...)
		if err != nil {
			return drift, err
		}
	}
	return drift, nil
}

// groupByProduct splits specs by product, keeping the order of first
// appearance.
func groupByProduct(specs []billing.PriceSpec) [][]billing.PriceSpec {
	var groups [][]billing.PriceSpec
	index := map[string]int{}
	for _, spec := range specs {
		at, seen := index[spec.ProductID]
		if !seen {
			at = len(groups)
			index[spec.ProductID] = at
			groups = append(groups, nil)
		}
		groups[at] = append(groups[at], spec)
	}
	return groups
}

// ensureMeter returns the ID of the meter of MeterEventName, creating it
// when missing (a dry run reports it and returns no ID).
func (p *Provider) ensureMeter(ctx context.Context, dryRun bool) (string, []billing.Drift, error) {
	query := url.Values{}
	query.Set("status", "active")
	query.Set("limit", "100")
	var page struct {
		Data []struct {
			ID        string `json:"id"`
			EventName string `json:"event_name"`
		} `json:"data"`
	}
	if err := p.call(ctx, http.MethodGet, "/v1/billing/meters", query, "", &page); err != nil {
		return "", nil, err
	}
	for _, found := range page.Data {
		if found.EventName == p.cfg.MeterEventName {
			return found.ID, nil, nil
		}
	}
	drift := []billing.Drift{{Plan: "platform", Kind: billing.DriftMissing, Detail: "meter " + p.cfg.MeterEventName}}
	if dryRun {
		return "", drift, nil
	}
	form := url.Values{}
	form.Set("display_name", "Concord recipients accepted")
	form.Set("event_name", p.cfg.MeterEventName)
	form.Set("default_aggregation[formula]", "sum")
	form.Set("customer_mapping[type]", "by_id")
	form.Set("customer_mapping[event_payload_key]", "stripe_customer_id")
	form.Set("value_settings[event_payload_key]", "value")
	var created struct {
		ID string `json:"id"`
	}
	if err := p.call(ctx, http.MethodPost, "/v1/billing/meters", form, "", &created); err != nil {
		return "", drift, err
	}
	if created.ID == "" {
		return "", drift, errors.New("stripe: the meter answer has no ID")
	}
	return created.ID, drift, nil
}

// syncProductPrices syncs one product and its prices.
func (p *Provider) syncProductPrices(ctx context.Context, specs []billing.PriceSpec, meterID string, dryRun bool) ([]billing.Drift, error) {
	first := specs[0]
	productExists, err := p.productExists(ctx, first.ProductID)
	if err != nil {
		return nil, err
	}
	var drift []billing.Drift
	if !productExists {
		drift = append(drift, billing.Drift{Plan: first.Plan, Kind: billing.DriftMissing, Detail: "product " + first.ProductID})
		if !dryRun {
			if err := p.createProduct(ctx, first); err != nil {
				return drift, err
			}
		}
	}
	var active []priceObject
	if productExists {
		if active, err = p.listPrices(ctx, nil, first.ProductID); err != nil {
			return drift, err
		}
	}
	changes := planPriceChanges(specs, active)
	drift = append(drift, changes.drift...)
	if dryRun {
		return drift, nil
	}
	for _, change := range changes.create {
		if err := p.createPrice(ctx, change.spec, meterID, change.transferKey); err != nil {
			return drift, err
		}
	}
	for _, price := range changes.archive {
		form := url.Values{}
		form.Set("active", "false")
		if err := p.call(ctx, http.MethodPost, "/v1/prices/"+url.PathEscape(price.ID), form, "", nil); err != nil {
			return drift, err
		}
	}
	return drift, nil
}

// priceCreation is one price to create; transferKey moves the lookup key
// from the price that holds it.
type priceCreation struct {
	spec        billing.PriceSpec
	transferKey bool
}

// priceChanges is what a sync of one product does.
type priceChanges struct {
	create  []priceCreation
	archive []priceObject
	drift   []billing.Drift
}

// planPriceChanges compares the product's active prices with the wanted
// ones (see SyncPrices for the rules); it calls nothing.
func planPriceChanges(specs []billing.PriceSpec, active []priceObject) priceChanges {
	var changes priceChanges
	holder := map[string]priceObject{}
	for _, price := range active {
		if price.LookupKey != "" {
			holder[price.LookupKey] = price
		}
	}
	wanted := map[string]bool{}
	for _, spec := range specs {
		wanted[spec.LookupKey] = true
		current, held := holder[spec.LookupKey]
		switch {
		case held && matchesSpec(current, spec):
			continue
		case held:
			changes.archive = append(changes.archive, current)
			changes.drift = append(changes.drift, billing.Drift{
				Plan: spec.Plan, Kind: billing.DriftChanged,
				Detail: "price " + spec.LookupKey + ": have " + describePrice(current) + ", want " + describeAmount(spec.AmountCents, spec.Currency),
			})
		default:
			changes.drift = append(changes.drift, billing.Drift{
				Plan: spec.Plan, Kind: billing.DriftMissing, Detail: "price " + spec.LookupKey + " " + describeAmount(spec.AmountCents, spec.Currency),
			})
		}
		changes.create = append(changes.create, priceCreation{spec: spec, transferKey: held})
	}
	for _, price := range active {
		if !wanted[price.LookupKey] {
			changes.archive = append(changes.archive, price)
			changes.drift = append(changes.drift, billing.Drift{Plan: specs[0].Plan, Kind: billing.DriftChanged, Detail: "archive unused price " + price.ID})
		}
	}
	return changes
}

func (p *Provider) productExists(ctx context.Context, productID string) (bool, error) {
	err := p.call(ctx, http.MethodGet, "/v1/products/"+url.PathEscape(productID), nil, "", nil)
	var refusal *APIError
	if errors.As(err, &refusal) && refusal.Status == http.StatusNotFound {
		return false, nil
	}
	return err == nil, err
}

func (p *Provider) createProduct(ctx context.Context, spec billing.PriceSpec) error {
	form := url.Values{}
	form.Set("id", spec.ProductID)
	form.Set("name", spec.ProductName)
	form.Set("metadata["+planMetadataKey+"]", spec.Plan)
	return p.call(ctx, http.MethodPost, "/v1/products", form, "", nil)
}

// createPrice creates the price of spec. With transferKey the lookup key
// moves from the price that holds it.
func (p *Provider) createPrice(ctx context.Context, spec billing.PriceSpec, meterID string, transferKey bool) error {
	interval, err := stripeInterval(spec.Interval)
	if err != nil {
		return err
	}
	form := url.Values{}
	form.Set("product", spec.ProductID)
	form.Set("currency", spec.Currency)
	form.Set("unit_amount", strconv.FormatInt(spec.AmountCents, 10))
	form.Set("lookup_key", spec.LookupKey)
	form.Set("recurring[interval]", interval)
	if spec.Metered {
		if meterID == "" {
			return errors.New("stripe: a metered price needs the meter")
		}
		form.Set("recurring[usage_type]", "metered")
		form.Set("recurring[meter]", meterID)
	}
	if transferKey {
		form.Set("transfer_lookup_key", "true")
	}
	return p.call(ctx, http.MethodPost, "/v1/prices", form, "", nil)
}

func stripeInterval(interval string) (string, error) {
	switch interval {
	case "monthly":
		return stripeMonthly, nil
	case "yearly":
		return stripeYearly, nil
	}
	return "", fmt.Errorf("stripe: unknown billing interval %q", interval)
}

// matchesSpec reports whether the price is what spec wants.
func matchesSpec(price priceObject, spec billing.PriceSpec) bool {
	interval, err := stripeInterval(spec.Interval)
	return err == nil && price.UnitAmount != nil && *price.UnitAmount == spec.AmountCents &&
		price.Currency == spec.Currency && price.Recurring != nil && price.Recurring.Interval == interval
}

func describePrice(price priceObject) string {
	if price.UnitAmount == nil {
		return "no unit amount"
	}
	return describeAmount(*price.UnitAmount, price.Currency)
}

func describeAmount(cents int64, currency string) string {
	return strconv.FormatInt(cents, 10) + " " + strings.ToLower(currency) + " cents"
}
