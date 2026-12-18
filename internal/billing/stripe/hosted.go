package stripe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/meghrazchi/concord/internal/billing"
)

// ConfigurationPrefix names the payment method configuration of a plan at
// Stripe: "concord-<plan>". The name is how the driver finds it again, so
// Concord stores no Stripe configuration ID.
const ConfigurationPrefix = "concord-"

// Catalog payment method names (settings catalog, billing.payment_methods).
const (
	methodCard        = "card"
	methodSEPA        = "sepa_debit"
	methodACH         = "us_bank_account"
	methodBankTransfr = "bank_transfer"
	methodPayPal      = "paypal"
	methodInvoice     = "invoice"
)

// stripeTypesByMethod maps a catalog method to the Stripe payment method
// types it switches. Card covers the wallets and Link, which Stripe keeps
// as separate types. An invoice with net terms is not a payment method
// type: it is the collection method of a subscription, which staff set up,
// so it switches nothing in a configuration.
var stripeTypesByMethod = map[string][]string{
	methodCard:        {"card", "apple_pay", "google_pay", "link"},
	methodSEPA:        {"sepa_debit"},
	methodACH:         {"us_bank_account"},
	methodBankTransfr: {"customer_balance"},
	methodPayPal:      {"paypal"},
	methodInvoice:     nil,
}

// allStripeTypes is every Stripe type a configuration sets, sorted.
func allStripeTypes() []string {
	var all []string
	for _, types := range stripeTypesByMethod {
		all = append(all, types...)
	}
	sort.Strings(all)
	return all
}

// wantedPreferences returns, for every Stripe type the driver manages,
// whether the configuration should offer it ("on") or not ("off").
func wantedPreferences(methods []string) map[string]string {
	preferences := map[string]string{}
	for _, stripeType := range allStripeTypes() {
		preferences[stripeType] = "off"
	}
	for _, method := range methods {
		for _, stripeType := range stripeTypesByMethod[method] {
			preferences[stripeType] = "on"
		}
	}
	return preferences
}

// CreateCheckoutURL implements billing.HostedPages: a Checkout Session in
// subscription mode. With explicit payment methods (an organization whose
// methods differ from its plan's) they are passed as payment_method_types;
// otherwise the plan's payment method configuration decides.
func (p *Provider) CreateCheckoutURL(ctx context.Context, request billing.CheckoutRequest) (string, error) {
	if request.CustomerRef == "" || request.PriceKey == "" || request.SuccessURL == "" || request.CancelURL == "" {
		return "", errors.New("stripe: a checkout needs a customer, a price key and both return URLs")
	}
	keys := []string{request.PriceKey}
	if request.UsagePriceKey != "" {
		keys = append(keys, request.UsagePriceKey)
	}
	priceIDs, err := p.priceIDs(ctx, keys...)
	if err != nil {
		return "", err
	}
	form := url.Values{}
	form.Set("mode", "subscription")
	form.Set("customer", request.CustomerRef)
	form.Set("success_url", request.SuccessURL)
	form.Set("cancel_url", request.CancelURL)
	form.Set("client_reference_id", request.CustomerRef)
	form.Set("line_items[0][price]", priceIDs[request.PriceKey])
	form.Set("line_items[0][quantity]", "1")
	if request.UsagePriceKey != "" {
		form.Set("line_items[1][price]", priceIDs[request.UsagePriceKey])
	}
	if len(request.PaymentMethods) > 0 {
		if err := setExplicitMethods(form, request.PaymentMethods, p.cfg.BankTransferType); err != nil {
			return "", err
		}
	} else {
		id, err := p.configurationID(ctx, request.Plan)
		if err != nil {
			return "", err
		}
		form.Set("payment_method_configuration", id)
	}
	var out struct {
		URL string `json:"url"`
	}
	if err := p.call(ctx, http.MethodPost, "/v1/checkout/sessions", form, "", &out); err != nil {
		return "", err
	}
	return hostedURL(out.URL)
}

// setExplicitMethods passes the methods one by one. The invoice method
// cannot be paid for on a Checkout page, so it is left out; an organization
// whose only method is the invoice has nothing to pay with there.
func setExplicitMethods(form url.Values, methods []string, bankTransferType string) error {
	index := 0
	for _, method := range methods {
		types, known := stripeTypesByMethod[method]
		if !known {
			return fmt.Errorf("stripe: unknown payment method %q", method)
		}
		for _, stripeType := range types {
			if stripeType == "apple_pay" || stripeType == "google_pay" || stripeType == "link" {
				continue // wallets ride on card; Checkout takes the type "card" only
			}
			form.Set(fmt.Sprintf("payment_method_types[%d]", index), stripeType)
			index++
			if stripeType == "customer_balance" {
				form.Set("payment_method_options[customer_balance][funding_type]", "bank_transfer")
				form.Set("payment_method_options[customer_balance][bank_transfer][type]", bankTransferType)
			}
		}
	}
	if index == 0 {
		return errors.New("stripe: none of the payment methods can be paid on a checkout page")
	}
	return nil
}

// CreatePortalURL implements billing.HostedPages: a Customer Portal session,
// where the customer adds and removes saved methods and picks the default.
func (p *Provider) CreatePortalURL(ctx context.Context, customerRef, returnURL string) (string, error) {
	if customerRef == "" || returnURL == "" {
		return "", errors.New("stripe: a portal session needs a customer and a return URL")
	}
	form := url.Values{}
	form.Set("customer", customerRef)
	form.Set("return_url", returnURL)
	var out struct {
		URL string `json:"url"`
	}
	if err := p.call(ctx, http.MethodPost, "/v1/billing_portal/sessions", form, "", &out); err != nil {
		return "", err
	}
	return hostedURL(out.URL)
}

// hostedURL accepts only an https URL from Stripe, because the console
// redirects the customer to it.
func hostedURL(raw string) (string, error) {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
		return "", errors.New("stripe: the hosted page answer holds no https URL")
	}
	return raw, nil
}

// configuration is the part of a payment method configuration the driver
// reads: its ID, its name and, per Stripe type, the effective preference.
type configuration struct {
	ID          string
	Name        string
	Preferences map[string]string
}

// UnmarshalJSON reads the fixed fields and the display preference of every
// type the driver manages.
func (c *configuration) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("stripe: decode configuration: %w", err)
	}
	c.Preferences = map[string]string{}
	if err := json.Unmarshal(raw["id"], &c.ID); err != nil {
		return fmt.Errorf("stripe: decode configuration id: %w", err)
	}
	if err := json.Unmarshal(raw["name"], &c.Name); err != nil {
		return fmt.Errorf("stripe: decode configuration name: %w", err)
	}
	for _, stripeType := range allStripeTypes() {
		var section struct {
			DisplayPreference struct {
				Value string `json:"value"`
			} `json:"display_preference"`
		}
		if json.Unmarshal(raw[stripeType], &section) == nil {
			c.Preferences[stripeType] = section.DisplayPreference.Value
		}
	}
	return nil
}

// listConfigurations returns every payment method configuration, following
// the pagination.
func (p *Provider) listConfigurations(ctx context.Context) ([]configuration, error) {
	var all []configuration
	after := ""
	for range 20 { // 20 pages of 100: far more than one configuration per plan
		query := url.Values{}
		query.Set("limit", "100")
		if after != "" {
			query.Set("starting_after", after)
		}
		var page struct {
			Data    []configuration `json:"data"`
			HasMore bool            `json:"has_more"`
		}
		if err := p.call(ctx, http.MethodGet, "/v1/payment_method_configurations", query, "", &page); err != nil {
			return nil, err
		}
		all = append(all, page.Data...)
		if !page.HasMore || len(page.Data) == 0 {
			return all, nil
		}
		after = page.Data[len(page.Data)-1].ID
	}
	return nil, errors.New("stripe: too many payment method configurations")
}

// configurationID returns the ID of the plan's configuration.
func (p *Provider) configurationID(ctx context.Context, plan string) (string, error) {
	all, err := p.listConfigurations(ctx)
	if err != nil {
		return "", err
	}
	for _, found := range all {
		if found.Name == ConfigurationPrefix+plan {
			return found.ID, nil
		}
	}
	return "", fmt.Errorf("stripe: plan %q has no payment method configuration: %w", plan, billing.ErrNotConfigured)
}

// SyncPaymentMethods implements billing.HostedPages: one configuration per
// plan, named concord-<plan>, whose Stripe types are on or off as the
// catalog says. A configuration missing at Stripe is created and one that
// differs is updated, unless dryRun; either way the difference is returned.
// Configurations of other names (the dashboard's default) are left alone.
func (p *Provider) SyncPaymentMethods(ctx context.Context, configs []billing.PaymentMethodConfig, dryRun bool) ([]billing.Drift, error) {
	existing, err := p.listConfigurations(ctx)
	if err != nil {
		return nil, err
	}
	byName := map[string]configuration{}
	for _, found := range existing {
		byName[found.Name] = found
	}
	var drift []billing.Drift
	for _, config := range configs {
		wanted := wantedPreferences(config.Methods)
		name := ConfigurationPrefix + config.Plan
		have, found := byName[name]
		var detail billing.Drift
		var form url.Values
		switch {
		case !found:
			detail = billing.Drift{Plan: config.Plan, Kind: billing.DriftMissing, Detail: "no configuration named " + name}
			form = preferenceForm(wanted, nil)
			form.Set("name", name)
		default:
			differences := differingTypes(wanted, have.Preferences)
			if len(differences) == 0 {
				continue
			}
			detail = billing.Drift{Plan: config.Plan, Kind: billing.DriftChanged, Detail: strings.Join(differences, "; ")}
			form = preferenceForm(wanted, have.Preferences)
		}
		drift = append(drift, detail)
		if dryRun {
			continue
		}
		path := "/v1/payment_method_configurations"
		if found {
			path += "/" + url.PathEscape(have.ID)
		}
		if err := p.call(ctx, http.MethodPost, path, form, "", nil); err != nil {
			return drift, err
		}
	}
	return drift, nil
}

// differingTypes lists "type: want on, have off" for every managed type
// whose preference differs, sorted.
func differingTypes(wanted, have map[string]string) []string {
	var out []string
	for _, stripeType := range allStripeTypes() {
		if have[stripeType] != wanted[stripeType] {
			out = append(out, fmt.Sprintf("%s: want %s, have %s", stripeType, wanted[stripeType], orNone(have[stripeType])))
		}
	}
	return out
}

func orNone(value string) string {
	if value == "" {
		return "none"
	}
	return value
}

// preferenceForm sets the preference of every managed type; with have, only
// the types that differ.
func preferenceForm(wanted, have map[string]string) url.Values {
	form := url.Values{}
	types := allStripeTypes()
	slices.Sort(types)
	for _, stripeType := range types {
		if have != nil && have[stripeType] == wanted[stripeType] {
			continue
		}
		form.Set(stripeType+"[display_preference][preference]", wanted[stripeType])
	}
	return form
}

// CreateCreditCheckoutURL implements billing.CreditPages: a Checkout Session
// in payment mode with one inline line item. One credit is one smallest
// currency unit, so the unit amount is the credit count. The payment
// intent carries the credit-purchase metadata the webhook keys on, and the
// organization's methods are passed explicitly.
func (p *Provider) CreateCreditCheckoutURL(ctx context.Context, request billing.CreditCheckoutRequest) (string, error) {
	if request.CustomerRef == "" || request.Amount <= 0 || request.Currency == "" || request.SuccessURL == "" || request.CancelURL == "" {
		return "", errors.New("stripe: a credit checkout needs a customer, an amount, a currency and both return URLs")
	}
	form := url.Values{}
	form.Set("mode", "payment")
	form.Set("customer", request.CustomerRef)
	form.Set("success_url", request.SuccessURL)
	form.Set("cancel_url", request.CancelURL)
	form.Set("client_reference_id", request.CustomerRef)
	form.Set("line_items[0][quantity]", "1")
	form.Set("line_items[0][price_data][currency]", request.Currency)
	form.Set("line_items[0][price_data][unit_amount]", strconv.FormatInt(request.Amount, 10))
	form.Set("line_items[0][price_data][product_data][name]", "Concord credits")
	form.Set("payment_intent_data[metadata]["+billing.CreditPurposeKey+"]", billing.CreditPurposeValue)
	if err := setExplicitMethods(form, request.PaymentMethods, p.cfg.BankTransferType); err != nil {
		return "", err
	}
	var out struct {
		URL string `json:"url"`
	}
	if err := p.call(ctx, http.MethodPost, "/v1/checkout/sessions", form, "", &out); err != nil {
		return "", err
	}
	return hostedURL(out.URL)
}
