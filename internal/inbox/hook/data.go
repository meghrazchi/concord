package hook

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/inbox/mimeparse"
	"github.com/meghrazchi/concord/internal/inbox/reports"
	"github.com/meghrazchi/concord/internal/inbox/route"
	"github.com/meghrazchi/concord/internal/platform/logging"
)

// rawMessage rebuilds the message from the hook request: the header
// pairs, a blank line and the contents. When there are no header pairs,
// or the contents already start with the first header, the contents are
// the whole message.
func rawMessage(req *request) []byte {
	m := req.Message
	var hdr [][]string
	for _, p := range m.Headers {
		if len(p) == 2 && p[0] != "" {
			hdr = append(hdr, p)
		}
	}
	if len(hdr) == 0 || hasPrefixFold(m.Contents, hdr[0][0]+":") {
		return []byte(m.Contents)
	}
	var b bytes.Buffer
	b.Grow(len(m.Contents) + 4096)
	for _, p := range hdr {
		b.WriteString(p[0])
		b.WriteByte(':')
		b.WriteString(p[1])
		if !strings.HasSuffix(p[1], "\n") {
			b.WriteString("\r\n")
		}
	}
	b.WriteString("\r\n")
	b.WriteString(m.Contents)
	return b.Bytes()
}

func hasPrefixFold(s, prefix string) bool {
	return len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
}

// routeRcpt is a recipient that matched an inbound route.
type routeRcpt struct {
	addr string
	res  *corev1.ResolveRecipientResponse
}

// data decides the DATA stage.
func (h *Handler) data(ctx context.Context, req *request) verdict {
	raw := rawMessage(req)
	if max(int64(len(raw)), req.Message.Size) > h.o.MaxMessageBytes {
		return reject(552, "5.3.4", "Message too big", "too_large")
	}
	v, err := h.o.Scanner.Scan(ctx, bytes.NewReader(raw))
	if err != nil {
		h.o.Logger.WarnContext(ctx, "inbox virus scan failed; deferring the message")
		return tempfail("scan_error")
	}
	infected := v.Infected
	if infected && h.o.VirusAction == VirusReject {
		h.o.Logger.InfoContext(ctx, "inbox message refused: malware", "signature", logging.Line(v.Signature))
		return reject(554, "5.7.1", "Message refused: malware detected", "infected")
	}

	rc, failure := h.classify(ctx, req, infected)
	if failure != "" {
		return tempfail(failure)
	}
	if len(rc.unknown) == len(req.Envelope.To) {
		return reject(550, "5.1.1", "Recipient address rejected: no such user", "unknown")
	}
	if !infected {
		if reason := h.hand(ctx, req, raw, rc); reason != "" {
			return tempfail(reason)
		}
	}
	remove := rc.handled()

	mods := make([]modification, 0, len(remove)+1)
	for _, a := range remove {
		mods = append(mods, modification{Type: "deleteRecipient", Value: a})
	}
	if len(remove) == len(req.Envelope.To) {
		return verdict{resp: response{Action: "discard"}, reason: discardReason(infected)}
	}
	if infected {
		h.o.Logger.InfoContext(ctx, "inbox message quarantined: malware", "signature", logging.Line(v.Signature))
		return verdict{resp: response{Action: "quarantine", Modifications: mods}, reason: "infected"}
	}
	mods = append(mods, modification{Type: "addHeader", Name: "X-Concord-Inbox", Value: "scanned"})
	return accept("delivered", mods...)
}

// recipients sorts a message's envelope recipients.
type recipients struct {
	reports, unknown []string
	routes           []routeRcpt
}

// handled lists the recipients Stalwart must not deliver: reports and
// routes are handled here, unknown addresses are dropped.
func (rc recipients) handled() []string {
	out := make([]string, 0, len(rc.reports)+len(rc.routes)+len(rc.unknown))
	out = append(out, rc.reports...)
	out = append(out, rc.unknown...)
	for _, r := range rc.routes {
		out = append(out, r.addr)
	}
	return out
}

// classify resolves every recipient; a non-empty failure is the tempfail
// reason. An infected (quarantined) message resolves nothing.
func (h *Handler) classify(ctx context.Context, req *request, infected bool) (rc recipients, failure string) {
	for _, to := range req.Envelope.To {
		if h.o.ReportAddresses.Kind(to.Address) != "" {
			rc.reports = append(rc.reports, to.Address)
			continue
		}
		if infected {
			continue
		}
		res, err := h.resolve(ctx, to.Address)
		if err != nil {
			h.o.Logger.WarnContext(ctx, "inbox recipient resolution failed", "recipient", Redact(to.Address), "error_class", coreClass(err))
			return recipients{}, "resolve_error"
		}
		switch res.GetKind() {
		case corev1.RecipientKind_RECIPIENT_KIND_ROUTE:
			if res.GetRoute() != nil {
				rc.routes = append(rc.routes, routeRcpt{addr: to.Address, res: res})
			}
		case corev1.RecipientKind_RECIPIENT_KIND_MAILBOX, corev1.RecipientKind_RECIPIENT_KIND_ALIAS:
		default:
			// Stalwart 0.11 does not call the hook at RCPT, so a domain's
			// catch-all sink accepts unknown addresses there; they are
			// removed here rather than delivered to the sink.
			rc.unknown = append(rc.unknown, to.Address)
		}
	}
	return rc, ""
}

// hand forwards reports and delivers routes; a non-empty result is the
// tempfail reason.
func (h *Handler) hand(ctx context.Context, req *request, raw []byte, rc recipients) string {
	if len(rc.reports) == 0 && len(rc.routes) == 0 {
		return ""
	}
	msg := mimeparse.Parse(raw, h.o.Limits)
	for _, addr := range rc.reports {
		kind := h.o.ReportAddresses.Kind(addr)
		out, err := reports.Forward(ctx, h.o.Ingester, addr, msg)
		h.m.reports.Add(ctx, 1, metric.WithAttributes(attribute.String("kind", kind), attribute.String("outcome", out)))
		if err != nil {
			return "report_retry"
		}
	}
	if len(rc.routes) > 0 {
		return h.deliverRoutes(ctx, req, raw, msg, rc.routes)
	}
	return ""
}

func discardReason(infected bool) string {
	if infected {
		return "infected"
	}
	return "handled"
}

// deliverRoutes posts the event to every route recipient. It returns ""
// when all were delivered, otherwise the failure reason.
func (h *Handler) deliverRoutes(ctx context.Context, req *request, raw []byte, msg *mimeparse.Message, routes []routeRcpt) string {
	urls := map[string]attachmentURL{}
	for _, rc := range routes {
		body, id, err := h.event(ctx, req, raw, msg, rc, urls)
		if err != nil {
			h.o.Logger.WarnContext(ctx, "inbox route attachment upload failed", "recipient", Redact(rc.addr))
			h.m.routes.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", "attachment_failed")))
			return "attachment_error"
		}
		start := time.Now()
		err = h.o.Poster.Post(ctx, rc.res.GetRoute().GetWebhookUrl(), []byte(rc.res.GetRoute().GetSigningSecret()), id, body)
		h.m.routeDur.Record(ctx, time.Since(start).Seconds())
		outcome := route.OutcomeOf(err)
		h.m.routes.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", outcome)))
		if err != nil {
			var re *route.Error
			status := 0
			if errors.As(err, &re) {
				status = re.Status
			}
			h.o.Logger.WarnContext(ctx, "inbox route delivery failed; deferring the message",
				"route_id", rc.res.GetRoute().GetRouteId(), "outcome", outcome, "status", status)
			return "route_failed"
		}
	}
	return ""
}
