// Package stripetest is a fake Stripe API for tests: an httptest server that
// speaks the few endpoints the driver calls, with Stripe's observable
// behavior that matters here (idempotency keys, customer search by
// metadata, paginated payment method configurations, error bodies). No test
// reaches the real Stripe.
package stripetest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
)

// APIKey is the key the fake accepts.
const APIKey = "sk_test_fake"

// Request is one request the fake received.
type Request struct {
	Method string
	Path   string
	Form   url.Values
	Header http.Header
}

// Customer is a customer the fake holds.
type Customer struct {
	ID    string
	Name  string
	Email string
	OrgID string
}

// Server is the fake.
type Server struct {
	*httptest.Server
	mu           sync.Mutex
	requests     []Request
	customers    map[string]*Customer
	idempotent   map[string]cached
	meterEvents  map[string]url.Values
	configs      []*config
	nextID       int
	fail         map[string]int
	pageSize     int
	checkoutURLs int
	intents      map[string]map[string]any
}

type cached struct {
	status int
	body   []byte
}

type config struct {
	ID          string
	Name        string
	Preferences map[string]string
}

// New starts a fake and stops it when the test ends. The fake lists
// configurations two at a time, so the driver's pagination is exercised.
func New(t *testing.T) *Server {
	t.Helper()
	fake := &Server{
		customers: map[string]*Customer{}, idempotent: map[string]cached{}, meterEvents: map[string]url.Values{},
		fail: map[string]int{}, pageSize: 2, intents: map[string]map[string]any{},
	}
	fake.Server = httptest.NewServer(http.HandlerFunc(fake.serve))
	t.Cleanup(fake.Close)
	return fake
}

// AddPaymentIntent registers a payment intent the driver can read, as the
// payment of a refunded or disputed charge. A credit purchase carries the
// credit-purchase metadata.
func (s *Server) AddPaymentIntent(id, customer string, creditPurchase bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	metadata := map[string]string{}
	if creditPurchase {
		metadata["concord_purpose"] = "credit_purchase"
	}
	s.intents[id] = map[string]any{"id": id, "customer": customer, "metadata": metadata}
}

// FailNext makes the next n requests to path answer with status (429 or a
// 5xx, say).
func (s *Server) FailNext(path string, status, n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fail[path] = status*1000 + n
}

// Requests returns the requests received so far.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Request(nil), s.requests...)
}

// Customers returns the customers held.
func (s *Server) Customers() []Customer {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Customer, 0, len(s.customers))
	for _, customer := range s.customers {
		out = append(out, *customer)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// MeterEventKeys returns the identifiers of the meter events held; an event
// sent twice under one key is held once, as at Stripe.
func (s *Server) MeterEventKeys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := make([]string, 0, len(s.meterEvents))
	for key := range s.meterEvents {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// MeterEvent returns the form of the meter event stored under key.
func (s *Server) MeterEvent(key string) url.Values {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.meterEvents[key]
}

// ChangeConfiguration sets the Stripe types of a plan's configuration on or
// off as a dashboard edit would; methods are Stripe types ("card", ...).
func (s *Server) ChangeConfiguration(plan string, on []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, found := range s.configs {
		if found.Name == "concord-"+plan {
			for stripeType := range found.Preferences {
				found.Preferences[stripeType] = "off"
			}
			for _, stripeType := range on {
				found.Preferences[stripeType] = "on"
			}
		}
	}
}

// Configuration returns the preference of every type of a plan's
// configuration, or nil when there is none.
func (s *Server) Configuration(plan string) map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, found := range s.configs {
		if found.Name == "concord-"+plan {
			out := map[string]string{}
			for k, v := range found.Preferences {
				out[k] = v
			}
			return out
		}
	}
	return nil
}

// AddForeignConfiguration adds a configuration Concord does not manage.
func (s *Server) AddForeignConfiguration(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.configs = append(s.configs, &config{ID: s.newID("pmc"), Name: name, Preferences: map[string]string{"card": "on"}})
}

func (s *Server) newID(prefix string) string {
	s.nextID++
	return fmt.Sprintf("%s_%04d", prefix, s.nextID)
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// The query of a GET and the body of a POST are both a form.
	if err := r.ParseForm(); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "parameter_invalid")
		return
	}
	s.requests = append(s.requests, Request{Method: r.Method, Path: r.URL.Path, Form: cloneValues(r.Form), Header: r.Header.Clone()})
	if r.Header.Get("Authorization") != "Bearer "+APIKey {
		writeError(w, http.StatusUnauthorized, "invalid_request_error", "api_key_invalid")
		return
	}
	if status, n := s.fail[r.URL.Path]/1000, s.fail[r.URL.Path]%1000; n > 0 {
		s.fail[r.URL.Path] = status*1000 + n - 1
		writeError(w, status, "api_error", "")
		return
	}
	key := r.Header.Get("Idempotency-Key")
	if hit, ok := s.idempotent[r.Method+r.URL.Path+key]; ok && key != "" {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Idempotent-Replayed", "true")
		w.WriteHeader(hit.status)
		if _, err := w.Write(hit.body); err != nil {
			return
		}
		return
	}
	status, body := s.route(r)
	raw, err := json.Marshal(body)
	if err != nil {
		status, raw = http.StatusInternalServerError, []byte(`{}`)
	}
	if key != "" && status < 300 {
		s.idempotent[r.Method+r.URL.Path+key] = cached{status: status, body: raw}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if _, err := w.Write(raw); err != nil {
		return
	}
}

var (
	customerPath = regexp.MustCompile(`^/v1/customers/(cus_\d+)$`)
	configPath   = regexp.MustCompile(`^/v1/payment_method_configurations/(pmc_\d+)$`)
	searchQuery  = regexp.MustCompile(`^metadata\['([a-z_]+)'\]:'([^']*)'$`)
)

func (s *Server) route(r *http.Request) (int, any) {
	path := r.URL.Path
	switch {
	case r.Method == http.MethodPost && path == "/v1/billing/meter_events":
		return s.recordMeterEvent(r.Form)
	case r.Method == http.MethodPost && path == "/v1/checkout/sessions":
		return s.createCheckoutSession(r.Form)
	case r.Method == http.MethodPost && path == "/v1/billing_portal/sessions":
		if r.Form.Get("customer") == "" {
			return http.StatusBadRequest, errorBody("invalid_request_error", "parameter_missing")
		}
		return http.StatusOK, map[string]any{"id": s.newID("bps"), "url": "https://billing.stripe.test/p/session/" + r.Form.Get("customer")}
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/v1/payment_intents/"):
		intent, ok := s.intents[strings.TrimPrefix(path, "/v1/payment_intents/")]
		if !ok {
			return http.StatusNotFound, errorBody("invalid_request_error", "resource_missing")
		}
		return http.StatusOK, intent
	case strings.HasPrefix(path, "/v1/customers"):
		return s.routeCustomers(r)
	case strings.HasPrefix(path, "/v1/payment_method_configurations"):
		return s.routeConfigurations(r)
	}
	return http.StatusNotFound, errorBody("invalid_request_error", "resource_missing")
}

// createCheckoutSession answers a Checkout Session of either mode: a
// subscription with a price, or a one-time payment with inline price data.
func (s *Server) createCheckoutSession(form url.Values) (int, any) {
	hasPrice := form.Get("line_items[0][price]") != "" || form.Get("line_items[0][price_data][unit_amount]") != ""
	if form.Get("customer") == "" || !hasPrice {
		return http.StatusBadRequest, errorBody("invalid_request_error", "parameter_missing")
	}
	s.checkoutURLs++
	return http.StatusOK, map[string]any{"id": s.newID("cs"), "url": fmt.Sprintf("https://checkout.stripe.test/c/pay/%d", s.checkoutURLs)}
}

func (s *Server) routeCustomers(r *http.Request) (int, any) {
	path := r.URL.Path
	switch {
	case r.Method == http.MethodPost && path == "/v1/customers":
		customer := &Customer{ID: s.newID("cus")}
		applyCustomer(customer, r.Form)
		s.customers[customer.ID] = customer
		return http.StatusOK, map[string]any{"id": customer.ID}
	case r.Method == http.MethodGet && path == "/v1/customers/search":
		return http.StatusOK, s.searchCustomers(r.Form.Get("query"))
	case r.Method == http.MethodPost && customerPath.MatchString(path):
		customer, ok := s.customers[customerPath.FindStringSubmatch(path)[1]]
		if !ok {
			return http.StatusNotFound, errorBody("invalid_request_error", "resource_missing")
		}
		applyCustomer(customer, r.Form)
		return http.StatusOK, map[string]any{"id": customer.ID}
	}
	return http.StatusNotFound, errorBody("invalid_request_error", "resource_missing")
}

func (s *Server) routeConfigurations(r *http.Request) (int, any) {
	path := r.URL.Path
	switch {
	case r.Method == http.MethodGet && path == "/v1/payment_method_configurations":
		return http.StatusOK, s.listConfigs(r.Form.Get("starting_after"))
	case r.Method == http.MethodPost && path == "/v1/payment_method_configurations":
		created := &config{ID: s.newID("pmc"), Name: r.Form.Get("name"), Preferences: map[string]string{}}
		applyPreferences(created, r.Form)
		s.configs = append(s.configs, created)
		return http.StatusOK, created.json()
	case r.Method == http.MethodPost && configPath.MatchString(path):
		for _, found := range s.configs {
			if found.ID == configPath.FindStringSubmatch(path)[1] {
				applyPreferences(found, r.Form)
				return http.StatusOK, found.json()
			}
		}
	}
	return http.StatusNotFound, errorBody("invalid_request_error", "resource_missing")
}

func applyCustomer(customer *Customer, form url.Values) {
	customer.Name = form.Get("name")
	if email := form.Get("email"); email != "" {
		customer.Email = email
	}
	customer.OrgID = form.Get("metadata[concord_org_id]")
}

func (s *Server) searchCustomers(query string) map[string]any {
	data := []map[string]any{}
	if match := searchQuery.FindStringSubmatch(query); len(match) == 3 && match[1] == "concord_org_id" {
		for _, customer := range s.customers {
			if customer.OrgID == match[2] {
				data = append(data, map[string]any{"id": customer.ID})
			}
		}
	}
	return map[string]any{"data": data, "has_more": false}
}

func (s *Server) recordMeterEvent(form url.Values) (int, any) {
	identifier := form.Get("identifier")
	if identifier == "" || form.Get("event_name") == "" || form.Get("payload[stripe_customer_id]") == "" || form.Get("payload[value]") == "" {
		return http.StatusBadRequest, errorBody("invalid_request_error", "parameter_missing")
	}
	if _, duplicate := s.meterEvents[identifier]; duplicate {
		return http.StatusBadRequest, errorBody("invalid_request_error", "billing_meter_event_duplicate")
	}
	s.meterEvents[identifier] = cloneValues(form)
	return http.StatusOK, map[string]any{"identifier": identifier}
}

func (s *Server) listConfigs(after string) map[string]any {
	start := 0
	if after != "" {
		for i, found := range s.configs {
			if found.ID == after {
				start = i + 1
			}
		}
	}
	end := min(start+s.pageSize, len(s.configs))
	data := make([]any, 0, end-start)
	for _, found := range s.configs[start:end] {
		data = append(data, found.json())
	}
	return map[string]any{"data": data, "has_more": end < len(s.configs)}
}

var preferenceKey = regexp.MustCompile(`^([a-z_]+)\[display_preference\]\[preference\]$`)

func applyPreferences(target *config, form url.Values) {
	for key, values := range form {
		if match := preferenceKey.FindStringSubmatch(key); match != nil {
			target.Preferences[match[1]] = values[0]
		}
	}
}

func (c *config) json() map[string]any {
	out := map[string]any{"id": c.ID, "name": c.Name}
	for stripeType, preference := range c.Preferences {
		out[stripeType] = map[string]any{"display_preference": map[string]any{"preference": preference, "value": preference}}
	}
	return out
}

func errorBody(kind, code string) map[string]any {
	// The message quotes the request, as Stripe's do; the driver must not
	// return it.
	return map[string]any{"error": map[string]any{"type": kind, "code": code, "message": "details that can quote customer data: ada@example.test"}}
}

func writeError(w http.ResponseWriter, status int, kind, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(errorBody(kind, code)); err != nil {
		return
	}
}

func cloneValues(in url.Values) url.Values {
	out := url.Values{}
	for k, v := range in {
		out[k] = append([]string(nil), v...)
	}
	return out
}

// EventBody returns a Stripe event of eventType whose object is object.
func EventBody(id, eventType string, object map[string]any) []byte {
	raw, err := json.Marshal(map[string]any{"id": id, "type": eventType, "object": "event", "data": map[string]any{"object": object}})
	if err != nil {
		return nil // the objects of tests are plain maps; a nil body fails the signature check
	}
	return raw
}
