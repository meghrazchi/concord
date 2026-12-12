package tracking

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/meghrazchi/concord/internal/core/model"
)

// Outcome says what Rewrite did to a message.
type Outcome string

// Rewrite outcomes (the values of the outcome label of
// concord_tracking_rewrites_total).
const (
	// OutcomeRewritten: the HTML now carries tracking links and the pixel.
	OutcomeRewritten Outcome = "rewritten"
	// OutcomeNoHTML: the message has no HTML part; it is sent as it is.
	OutcomeNoHTML Outcome = "no_html"
	// OutcomeSkipped: every HTML part is too large or in a charset the
	// rewrite does not handle; the message is sent as it is.
	OutcomeSkipped Outcome = "skipped"
	// OutcomeMalformed: the HTML could not be parsed or decoded; the
	// message is sent as it is.
	OutcomeMalformed Outcome = "malformed"
)

// DefaultTokenTTL is how long the tokens of a message work: a year, because
// a link in an old message that stops working is a broken link for the
// recipient.
const DefaultTokenTTL = 365 * 24 * time.Hour

// Target names the message copy a rewrite is for.
type Target struct {
	// OrgID is the sending organization.
	OrgID model.OrgID
	// MessageID is the message.
	MessageID model.MessageID
	// Recipient is the recipient's position in the message.
	Recipient int
	// Host is the tracking host of the sending domain, links.<domain>.
	Host string
}

// Result is a rewritten message.
type Result struct {
	// Message is the message to sign and send: the rewritten copy, or the
	// input itself when Outcome is not OutcomeRewritten.
	Message []byte
	// Outcome says what happened.
	Outcome Outcome
	// Links is the number of links that were rewritten.
	Links int
}

// RewriterDeps are the dependencies of a Rewriter; Codec, Now and TokenTTL are
// required.
type RewriterDeps struct {
	// Codec seals the tokens.
	Codec *Codec
	// Now is the clock the token expiry starts from.
	Now func() time.Time
	// TokenTTL is how long a token works; zero means DefaultTokenTTL.
	TokenTTL time.Duration
	// NeverRewrite lists URL prefixes that are never rewritten, such as the
	// platform's unsubscribe base URL.
	NeverRewrite []string
	// Meter records the outcomes; nil records nothing.
	Meter metric.Meter
}

// Rewriter puts click and open tracking into the HTML of a message at
// delivery, after the policy decision and before DKIM signing. It is safe
// for concurrent use.
type Rewriter struct {
	codec    *Codec
	now      func() time.Time
	ttl      time.Duration
	never    []string
	outcomes metric.Int64Counter
	links    metric.Int64Counter
}

// NewRewriter validates deps and returns the rewriter.
func NewRewriter(deps RewriterDeps) (*Rewriter, error) {
	if deps.Codec == nil || deps.Now == nil {
		return nil, errors.New("tracking: the codec and the clock are required")
	}
	if deps.TokenTTL < 0 {
		return nil, errors.New("tracking: the token lifetime must not be negative")
	}
	if deps.TokenTTL == 0 {
		deps.TokenTTL = DefaultTokenTTL
	}
	meter := deps.Meter
	if meter == nil {
		meter = noop.NewMeterProvider().Meter("tracking")
	}
	outcomes, err := meter.Int64Counter("concord_tracking_rewrites_total",
		metric.WithDescription("Messages put through the tracking rewrite by outcome (rewritten, no_html, skipped, malformed)."))
	if err != nil {
		return nil, fmt.Errorf("tracking: metrics: %w", err)
	}
	links, err := meter.Int64Counter("concord_tracking_links_rewritten_total",
		metric.WithDescription("Links replaced by tracking links."))
	if err != nil {
		return nil, fmt.Errorf("tracking: metrics: %w", err)
	}
	return &Rewriter{codec: deps.Codec, now: deps.Now, ttl: deps.TokenTTL, never: deps.NeverRewrite, outcomes: outcomes, links: links}, nil
}

// Rewrite returns msg with the http(s) links of its HTML parts replaced by
// https://<host>/c/<token> and an open pixel https://<host>/o/<token> added
// to the first HTML part. mailto:, tel: and other schemes, links with the
// data-concord-no-track attribute, unsubscribe and preference links (the
// message's own List-Unsubscribe URLs, the NeverRewrite prefixes, and any
// URL that contains "unsubscribe", "opt-out" or "optout"), URLs that are
// too long or not plain ASCII, and the plain-text parts are never touched.
// A message it cannot rewrite safely comes back unchanged with the reason as
// its Outcome; an error is only a malformed Target.
func (r *Rewriter) Rewrite(ctx context.Context, msg []byte, target Target) (Result, error) {
	if target.Host == "" || strings.ContainsAny(target.Host, "/:@ ") {
		return Result{}, model.Invalid("tracking_host", "must be a host name")
	}
	expires := r.now().Add(r.ttl)
	open, err := r.codec.Encode(Token{
		Kind: KindOpen, OrgID: target.OrgID, MessageID: target.MessageID, Recipient: target.Recipient, ExpiresAt: expires,
	})
	if err != nil {
		return Result{}, err
	}
	base := "https://" + target.Host
	listed := listUnsubscribeURLs(msg)
	count := 0
	state := &walk{pixel: base + OpenPath + open}
	state.link = func(destination string) string {
		if count >= MaxLinks || r.leaveAlone(destination, target.Host, listed) {
			return ""
		}
		token, err := r.codec.Encode(Token{
			Kind: KindClick, OrgID: target.OrgID, MessageID: target.MessageID, Recipient: target.Recipient,
			Link: count, ExpiresAt: expires, URL: destination,
		})
		if err != nil {
			return ""
		}
		count++
		return base + ClickPath + token
	}
	out := state.entity(msg, 0)
	result := Result{Message: msg, Outcome: outcomeOf(state)}
	if state.changed {
		result.Message, result.Links = out, count
	}
	r.outcomes.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", string(result.Outcome))))
	r.links.Add(ctx, int64(result.Links))
	return result, nil
}

func outcomeOf(w *walk) Outcome {
	switch {
	case w.changed:
		return OutcomeRewritten
	case w.htmlParts == 0:
		return OutcomeNoHTML
	case w.malformed > 0:
		return OutcomeMalformed
	default:
		return OutcomeSkipped
	}
}

// leaveAlone reports whether a link must keep its own URL.
func (r *Rewriter) leaveAlone(destination, host string, listed []string) bool {
	if !TrackableURL(destination) || optOutLink(destination) {
		return true
	}
	if strings.HasPrefix(destination, "https://"+host+"/") || destination == "https://"+host {
		return true
	}
	for _, prefix := range r.never {
		if strings.HasPrefix(destination, prefix) {
			return true
		}
	}
	for _, url := range listed {
		if destination == url {
			return true
		}
	}
	return false
}

// listUnsubscribeURLs returns the http(s) URLs of the List-Unsubscribe
// header of msg.
func listUnsubscribeURLs(msg []byte) []string {
	head, _, _, ok := splitEntity(msg)
	if !ok {
		return nil
	}
	header, ok := parseHeaders(head)
	if !ok {
		return nil
	}
	var urls []string
	for _, value := range header.Values("List-Unsubscribe") {
		for part := range strings.SplitSeq(value, ",") {
			part = strings.Trim(strings.TrimSpace(part), "<>")
			if strings.HasPrefix(part, "http://") || strings.HasPrefix(part, "https://") {
				urls = append(urls, part)
			}
		}
	}
	return urls
}
