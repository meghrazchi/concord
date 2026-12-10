package httpapi

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/reason"
	"github.com/meghrazchi/concord/internal/webmail"
)

// The webmail JMAP proxy (docs/INBOX.md section 6): the endpoints a webmail
// client uses to read and write one mailbox through Stalwart's JMAP.
//
// A client signs in with HTTP Basic: the mailbox address and an app password
// (docs/INBOX.md section 3). The Mail Core decides whether that is a mailbox
// (CredentialService.AuthenticateMailbox, the call concord-smtp makes for an
// SMTP login); the adapter holds no mailbox state and never decides who may
// open what. It then acts in Stalwart as that mailbox through Stalwart's
// master user ("<address>%<master user>"), which is why every request is
// checked by internal/webmail first: the master credentials can open any
// account, so only the account the core authenticated may be named.
//
// Sending is not handled here. An EmailSubmission makes Stalwart queue the
// message and relay it to concord-smtp (docs/SMTP.md section 9), where the
// Mail Core authorizes the sender and runs every policy gate; Stalwart has no
// other way out (docs/INBOX.md, outbound relay).

// WebmailPrefix is where the JMAP proxy is served.
const WebmailPrefix = "/jmap"

// wellKnownJMAP is the JMAP autodiscovery path (RFC 8620 section 2.2).
const wellKnownJMAP = "/.well-known/jmap"

// Defaults of WebmailOptions.
const (
	// DefaultWebmailTimeout bounds one request to Stalwart.
	DefaultWebmailTimeout = 30 * time.Second
	// DefaultWebmailAuthTTL is how long a verified sign-in is remembered.
	DefaultWebmailAuthTTL = 30 * time.Second
	// DefaultWebmailMaxDownloadBytes bounds one blob download.
	DefaultWebmailMaxDownloadBytes = 64 << 20
	// webmailMaxResponseBytes bounds one JMAP API response.
	webmailMaxResponseBytes = 16 << 20
	// webmailMaxSessionBytes bounds Stalwart's session resource.
	webmailMaxSessionBytes = 1 << 20
	// webmailCacheEntries bounds each in-memory cache.
	webmailCacheEntries = 10000
)

// webmailMailboxRate limits one mailbox's requests, whatever the client
// address: webmail polls, but a runaway client must not load Stalwart.
var webmailMailboxRate = RateLimit{Rate: 20, Burst: 60}

// webmailSignInRate limits the sign-ins one client address makes the core
// verify (a password hash each). A sign-in the proxy remembers costs
// nothing, so a webmail that polls stays far below it; guessing does not.
var webmailSignInRate = RateLimit{Rate: 0.5, Burst: 30}

// webmailAddressPattern is the shape of a mailbox address: the characters of
// model.CanonicalLocalPart and of a domain name. '%' and '@' never appear
// twice, so the master-user login "<address>%<master user>" cannot be
// bent into another account.
var webmailAddressPattern = regexp.MustCompile(`^[a-z0-9._+-]{1,64}@[a-z0-9.-]{3,253}$`)

// WebmailOptions configures the JMAP proxy; Options.Webmail nil turns it off.
type WebmailOptions struct {
	// StalwartURL is Stalwart's JMAP base URL, for example
	// https://stalwart.concord-mail.svc (CONCORD_WEBMAIL_STALWART_URL).
	StalwartURL string
	// MasterUser and MasterSecret are the Stalwart master user the proxy acts
	// as the mailbox through. A user of its own, not the one of
	// concord-inbox, so each can be rotated and revoked alone.
	MasterUser, MasterSecret string
	// PublicURL is the origin the clients reach this API at, for example
	// https://api.example.com; the session resource's URLs are built from it.
	PublicURL string
	// HTTPClient talks to Stalwart; nil uses a client with Timeout.
	HTTPClient *http.Client
	// Timeout bounds each request to Stalwart; zero means DefaultWebmailTimeout.
	Timeout time.Duration
	// Limits bound one API request; zero values mean the webmail defaults.
	Limits webmail.Limits
	// MaxDownloadBytes bounds one blob download; zero means
	// DefaultWebmailMaxDownloadBytes.
	MaxDownloadBytes int64
	// AuthTTL is how long a verified sign-in is remembered, so a client that
	// polls does not cost a password hash per request; zero means
	// DefaultWebmailAuthTTL. A revoked app password stops working within it.
	AuthTTL time.Duration
	// Meter receives the proxy's metrics; nil discards them.
	Meter metric.Meter
}

func (o WebmailOptions) validate() (upstream, public *url.URL, err error) {
	upstream, err = url.Parse(o.StalwartURL)
	if err != nil || (upstream.Scheme != "http" && upstream.Scheme != "https") || upstream.Host == "" || upstream.User != nil {
		return nil, nil, errors.New("httpapi: Webmail.StalwartURL must be an http(s) URL without credentials")
	}
	if o.MasterUser == "" || o.MasterSecret == "" || strings.ContainsAny(o.MasterUser, "%@:") {
		return nil, nil, errors.New("httpapi: Webmail needs a master user (without '%', '@' or ':') and its secret")
	}
	public, err = url.Parse(o.PublicURL)
	if err != nil || !isOrigin(public) {
		return nil, nil, errors.New("httpapi: Webmail.PublicURL must be an origin such as https://api.example.com")
	}
	return upstream, public, nil
}

// isOrigin reports whether u is an http(s) scheme and host alone.
func isOrigin(u *url.URL) bool {
	return (u.Scheme == "https" || u.Scheme == "http") && u.Host != "" && u.Path == "" && u.RawQuery == "" && u.User == nil
}

// webmailMailbox is a mailbox the core authenticated.
type webmailMailbox struct {
	address string
	id      string
	// shared are the shared mailboxes the core granted this mailbox.
	shared []webmail.SharedAccount
}

type webmailProxy struct {
	creds        corev1connect.CredentialServiceClient
	log          *slog.Logger
	upstream     *url.URL
	publicBase   string
	masterUser   string
	masterSecret string
	client       *http.Client
	timeout      time.Duration
	limits       webmail.Limits
	maxDownload  int64
	signIns      *limiter
	perMailbox   *limiter
	logins       *expiringCache[webmailMailbox]
	sessions     *expiringCache[webmail.Session]
	loginKeyMAC  [32]byte
	metrics      webmailMetrics
}

// addWebmail registers the JMAP proxy routes when Options.Webmail is set.
func (a *API) addWebmail(opts Options) error {
	if opts.Webmail == nil {
		return nil
	}
	proxy, err := a.newWebmailProxy(*opts.Webmail, opts.Logger, opts.Now)
	if err != nil {
		return err
	}
	a.routes = append(a.routes, proxy.routes()...)
	return nil
}

func (a *API) newWebmailProxy(opts WebmailOptions, log *slog.Logger, now func() time.Time) (*webmailProxy, error) {
	upstream, public, err := opts.validate()
	if err != nil {
		return nil, err
	}
	proxy := &webmailProxy{
		creds: a.credentials, log: log, upstream: upstream, publicBase: public.String() + WebmailPrefix,
		masterUser: opts.MasterUser, masterSecret: opts.MasterSecret, client: opts.HTTPClient,
		timeout: opts.Timeout, limits: opts.Limits.WithDefaults(), maxDownload: opts.MaxDownloadBytes,
		signIns:    newLimiter(webmailSignInRate, now),
		perMailbox: newLimiter(webmailMailboxRate, now),
	}
	if proxy.timeout <= 0 {
		proxy.timeout = DefaultWebmailTimeout
	}
	if proxy.client == nil {
		proxy.client = &http.Client{Timeout: proxy.timeout}
	}
	if proxy.maxDownload <= 0 {
		proxy.maxDownload = DefaultWebmailMaxDownloadBytes
	}
	ttl := opts.AuthTTL
	if ttl <= 0 {
		ttl = DefaultWebmailAuthTTL
	}
	proxy.logins = newExpiringCache[webmailMailbox](ttl, webmailCacheEntries, now)
	proxy.sessions = newExpiringCache[webmail.Session](ttl, webmailCacheEntries, now)
	if _, err := rand.Read(proxy.loginKeyMAC[:]); err != nil {
		return nil, fmt.Errorf("httpapi: webmail sign-in cache key: %w", err)
	}
	if proxy.metrics, err = newWebmailMetrics(opts.Meter); err != nil {
		return nil, err
	}
	return proxy, nil
}

func (p *webmailProxy) routes() []route {
	return []route{
		{"GET", wellKnownJMAP, p.wellKnown},
		{"GET", WebmailPrefix + webmail.SessionPath, p.session},
		{"POST", WebmailPrefix + webmail.APIPath, p.api},
		{"GET", WebmailPrefix + webmail.DownloadPath + "/{account_id}/{blob_id}/{name}", p.download},
		{"POST", WebmailPrefix + webmail.UploadPath + "/{account_id}", p.upload},
		{"GET", WebmailPrefix + webmail.EventSourcePath, p.notBuilt},
	}
}

// Webmail endpoints, the "endpoint" label of the metrics.
const (
	endpointSession = "session"
	endpointAPI     = "api"
	endpointBlob    = "download"
	endpointUpload  = "upload"
	endpointOther   = "other"
)

// Outcomes of a webmail request, the "outcome" label of the metrics.
const (
	outcomeOK              = "ok"
	outcomeUnauthenticated = "unauthenticated"
	outcomeRateLimited     = "rate_limited"
	outcomeRejected        = "rejected"
	outcomeNotFound        = "not_found"
	outcomeUpstreamError   = "upstream_error"
	outcomeCoreError       = "core_error"
)

func (p *webmailProxy) wellKnown(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, p.publicBase+webmail.SessionPath, http.StatusTemporaryRedirect)
}

// notBuilt answers the JMAP event source URL, which the proxy does not serve
// yet.
func (p *webmailProxy) notBuilt(w http.ResponseWriter, r *http.Request) {
	p.metrics.request(r.Context(), endpointOther, outcomeRejected)
	writeProblem(w, r, http.StatusNotImplemented, reason.InvalidArgument, "The event source is not available through webmail yet.", "", 0)
}

func (p *webmailProxy) session(w http.ResponseWriter, r *http.Request) {
	mailbox, ok := p.signIn(w, r, endpointSession)
	if !ok {
		return
	}
	session, ok := p.sessionOf(w, r, mailbox, endpointSession)
	if !ok {
		return
	}
	p.metrics.request(r.Context(), endpointSession, outcomeOK)
	writeJSONBytes(w, http.StatusOK, session.Body)
}

func (p *webmailProxy) api(w http.ResponseWriter, r *http.Request) {
	mailbox, ok := p.signIn(w, r, endpointAPI)
	if !ok {
		return
	}
	if mediaType, _, _ := strings.Cut(r.Header.Get("Content-Type"), ";"); strings.TrimSpace(strings.ToLower(mediaType)) != "application/json" {
		p.metrics.request(r.Context(), endpointAPI, outcomeRejected)
		writeProblem(w, r, http.StatusUnsupportedMediaType, reason.InvalidArgument, "Send the request as application/json.", "", 0)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, p.limits.MaxRequestBytes))
	if err != nil {
		p.metrics.request(r.Context(), endpointAPI, outcomeRejected)
		p.metrics.rejection(r.Context(), webmail.RejectTooLarge)
		writeProblem(w, r, http.StatusRequestEntityTooLarge, reason.MessageTooLarge, "The request is larger than the limit.", "", 0)
		return
	}
	session, ok := p.sessionOf(w, r, mailbox, endpointAPI)
	if !ok {
		return
	}
	checked, err := webmail.ValidateRequest(body, session.Access(), mailbox.address, p.limits)
	if rejection, isRejection := webmail.AsRejection(err); isRejection {
		p.metrics.request(r.Context(), endpointAPI, outcomeRejected)
		p.metrics.rejection(r.Context(), rejection.Kind)
		writeRejection(w, r, rejection)
		return
	}
	if !p.checkSieveScripts(w, r, mailbox, session, checked) {
		return
	}
	response, ok := p.fetch(w, r, endpointAPI, mailbox, http.MethodPost, p.joinPath(session.APIURL), bytes.NewReader(checked.Body))
	if !ok {
		return
	}
	defer closeQuietly(response.Body)
	payload, err := io.ReadAll(io.LimitReader(response.Body, webmailMaxResponseBytes+1))
	if err != nil || len(payload) > webmailMaxResponseBytes {
		p.upstreamFailed(w, r, endpointAPI, "unreadable_response")
		return
	}
	p.metrics.request(r.Context(), endpointAPI, outcomeOK)
	writeJSONBytes(w, http.StatusOK, payload)
}

func (p *webmailProxy) download(w http.ResponseWriter, r *http.Request) {
	mailbox, ok := p.signIn(w, r, endpointBlob)
	if !ok {
		return
	}
	session, ok := p.sessionOf(w, r, mailbox, endpointBlob)
	if !ok {
		return
	}
	accountID, blobID, name := r.PathValue("account_id"), r.PathValue("blob_id"), r.PathValue("name")
	if _, shared := session.Shared[accountID]; accountID != session.AccountID && !shared {
		p.metrics.request(r.Context(), endpointBlob, outcomeRejected)
		p.metrics.rejection(r.Context(), webmail.RejectWrongAccount)
		writeProblem(w, r, 0, reason.UnauthorizedScope, "That account is not the signed-in mailbox or one shared with it.", "", 0)
		return
	}
	if !webmail.ValidBlobID(blobID) {
		p.metrics.request(r.Context(), endpointBlob, outcomeNotFound)
		writeProblem(w, r, 0, reason.NotFound, "", "", 0)
		return
	}
	fileName := webmail.SafeFileName(name)
	target := strings.NewReplacer(
		"{accountId}", url.PathEscape(accountID), "{blobId}", url.PathEscape(blobID),
		"{type}", url.QueryEscape("application/octet-stream"), "{name}", url.PathEscape(fileName),
	).Replace(session.DownloadURL)
	response, ok := p.fetch(w, r, endpointBlob, mailbox, http.MethodGet, p.joinPath(target), nil)
	if !ok {
		return
	}
	defer closeQuietly(response.Body)
	if response.ContentLength < 0 || response.ContentLength > p.maxDownload {
		p.upstreamFailed(w, r, endpointBlob, "blob_size")
		return
	}
	// Whatever the sender says a part is, it is handed out as a download:
	// the webmail renders mail from the JMAP properties, never from a blob
	// served on this origin.
	header := w.Header()
	header.Set("Content-Type", "application/octet-stream")
	header.Set("Content-Disposition", `attachment; filename="`+fileName+`"`)
	header.Set("Content-Length", strconv.FormatInt(response.ContentLength, 10))
	w.WriteHeader(http.StatusOK)
	if _, err := io.Copy(w, io.LimitReader(response.Body, response.ContentLength)); err != nil {
		p.log.InfoContext(r.Context(), "webmail download interrupted", "request_id", requestIDFrom(r.Context()))
		return
	}
	p.metrics.request(r.Context(), endpointBlob, outcomeOK)
}

// signIn authenticates the request's Basic credentials through the Mail Core
// and applies the per-mailbox limit. On failure it has written the problem.
func (p *webmailProxy) signIn(w http.ResponseWriter, r *http.Request, endpoint string) (webmailMailbox, bool) {
	mailbox, ok := p.authenticate(w, r, endpoint)
	if !ok {
		return webmailMailbox{}, false
	}
	if decision := p.perMailbox.allow(mailbox.id); !decision.allowed {
		p.metrics.request(r.Context(), endpoint, outcomeRateLimited)
		writeProblem(w, r, 0, reason.RateLimited, "Too many requests; slow down.", "", decision.retryAfter)
		return webmailMailbox{}, false
	}
	return mailbox, true
}

func (p *webmailProxy) refuseSignIn(w http.ResponseWriter, r *http.Request, endpoint string) {
	p.metrics.request(r.Context(), endpoint, outcomeUnauthenticated)
	w.Header().Set("WWW-Authenticate", `Basic realm="concord-webmail", charset="UTF-8"`)
	writeProblem(w, r, 0, reason.Unauthenticated, "Sign in with the mailbox address and an app password.", "", 0)
}

// authenticate resolves the Basic credentials to a mailbox, asking the core
// unless the same sign-in was verified within the cache's lifetime. Every
// check the core is asked for counts against the client's address, and a
// client over the limit is refused before the core is asked, so guessing
// costs the core nothing.
func (p *webmailProxy) authenticate(w http.ResponseWriter, r *http.Request, endpoint string) (webmailMailbox, bool) {
	user, secret, found := r.BasicAuth()
	address := strings.ToLower(strings.TrimSpace(user))
	if !found || !webmailAddressPattern.MatchString(address) || strings.Count(address, "@") != 1 || !authn.ValidAppPassword(secret) {
		p.refuseSignIn(w, r, endpoint)
		return webmailMailbox{}, false
	}
	key := p.loginKey(address, secret)
	if mailbox, cached := p.logins.get(key); cached {
		return mailbox, true
	}
	if decision := p.signIns.allow(remoteHost(r)); !decision.allowed {
		p.metrics.request(r.Context(), endpoint, outcomeRateLimited)
		writeProblem(w, r, 0, reason.RateLimited, "Too many sign-in attempts; try again later.", "", decision.retryAfter)
		return webmailMailbox{}, false
	}
	mailbox, err := p.askCore(r.Context(), address, secret)
	switch {
	case err == nil:
		p.logins.put(key, mailbox)
		return mailbox, true
	case connect.CodeOf(err) == connect.CodeUnauthenticated:
		p.refuseSignIn(w, r, endpoint)
	default:
		p.metrics.request(r.Context(), endpoint, outcomeCoreError)
		p.log.WarnContext(r.Context(), "webmail sign-in could not be checked", "request_id", requestIDFrom(r.Context()))
		writeProblem(w, r, 0, reason.Unavailable, "Sign-in is unavailable; try again shortly.", "", 0)
	}
	return webmailMailbox{}, false
}

// loginKey identifies one verified sign-in in the cache without keeping the
// app password: an HMAC under a random key that exists only in this process,
// so the cache holds nothing that can be checked against a guessed password
// outside it.
func (p *webmailProxy) loginKey(address, secret string) string {
	digest := hmac.New(sha256.New, p.loginKeyMAC[:])
	digest.Write([]byte(address))
	digest.Write([]byte{0})
	digest.Write([]byte(secret))
	return hex.EncodeToString(digest.Sum(nil))
}

// askCore is the one place that decides a mailbox may be opened: the core
// verifies the app password and returns a principal of kind mailbox.
func (p *webmailProxy) askCore(ctx context.Context, address, secret string) (webmailMailbox, error) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	req := connect.NewRequest(&corev1.AuthenticateMailboxRequest{})
	authn.SetBearerToken(req.Header(), authn.MailboxBearer(address, secret))
	req.Header().Set(requestIDHeader, requestIDFrom(ctx))
	res, err := p.creds.AuthenticateMailbox(ctx, req)
	if err != nil {
		return webmailMailbox{}, fmt.Errorf("webmail: authenticating the mailbox: %w", err)
	}
	principal := res.Msg.GetPrincipal()
	if principal.GetKind() != corev1.CredentialKind_CREDENTIAL_KIND_MAILBOX || principal.GetOrgId() == "" || principal.GetMailboxId() == "" {
		return webmailMailbox{}, connect.NewError(connect.CodeUnauthenticated, errors.New("not a mailbox principal"))
	}
	shared := make([]webmail.SharedAccount, 0, len(res.Msg.GetSharedAccess()))
	for _, grant := range res.Msg.GetSharedAccess() {
		shared = append(shared, webmail.SharedAccount{Address: grant.GetAddress(), Write: grant.GetWrite()})
	}
	return webmailMailbox{address: address, id: principal.GetMailboxId(), shared: shared}, nil
}

// sessionOf returns the mailbox's rewritten JMAP session, from the cache or
// from Stalwart. On failure it has written the problem.
func (p *webmailProxy) sessionOf(w http.ResponseWriter, r *http.Request, mailbox webmailMailbox, endpoint string) (webmail.Session, bool) {
	// The key includes the grants, so a grant the core revoked (or added)
	// reaches the next request as soon as the sign-in cache entry expires.
	cacheKey := mailbox.address + "|" + webmail.Fingerprint(mailbox.shared)
	if cached, found := p.sessions.get(cacheKey); found {
		return cached, true
	}
	response, ok := p.fetch(w, r, endpoint, mailbox, http.MethodGet, p.upstream.JoinPath(".well-known", "jmap").String(), nil)
	if !ok {
		return webmail.Session{}, false
	}
	defer closeQuietly(response.Body)
	payload, err := io.ReadAll(io.LimitReader(response.Body, webmailMaxSessionBytes+1))
	if err != nil || len(payload) > webmailMaxSessionBytes {
		p.upstreamFailed(w, r, endpoint, "unreadable_session")
		return webmail.Session{}, false
	}
	session, err := webmail.RewriteSession(payload, mailbox.address, p.publicBase, p.limits, mailbox.shared)
	if err != nil {
		p.upstreamFailed(w, r, endpoint, "no_mail_account")
		return webmail.Session{}, false
	}
	p.sessions.put(cacheKey, session)
	return session, true
}

// fetch makes one request to Stalwart as the mailbox. On a 2xx answer the
// caller closes the body; otherwise it has written the problem.
func (p *webmailProxy) fetch(w http.ResponseWriter, r *http.Request, endpoint string, mailbox webmailMailbox, method, target string, body io.Reader) (*http.Response, bool) {
	return p.fetchTyped(w, r, endpoint, mailbox, method, target, body, "application/json")
}

// fetchTyped is fetch with the content type of the body it sends.
func (p *webmailProxy) fetchTyped(w http.ResponseWriter, r *http.Request, endpoint string, mailbox webmailMailbox, method, target string, body io.Reader, contentType string) (*http.Response, bool) {
	response, status, ok := p.send(r.Context(), mailbox, method, target, body, contentType)
	if !ok {
		cause := "transport" // never the error text: it names the URL
		if status != 0 {
			cause = fmt.Sprintf("status_%d", status)
		}
		p.upstreamFailed(w, r, endpoint, cause)
		return nil, false
	}
	return response, true
}

// send makes one request to Stalwart as the mailbox. On a 2xx answer the
// caller closes the body; otherwise status is Stalwart's status, or zero when
// it could not be reached.
func (p *webmailProxy) send(ctx context.Context, mailbox webmailMailbox, method, target string, body io.Reader, contentType string) (response *http.Response, status int, ok bool) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		cancel()
		return nil, 0, false
	}
	req.SetBasicAuth(mailbox.address+"%"+p.masterUser, p.masterSecret)
	if body != nil {
		req.Header.Set("Content-Type", contentType)
	}
	response, err = p.client.Do(req)
	if err != nil {
		cancel()
		return nil, 0, false
	}
	if response.StatusCode/100 != 2 {
		status = response.StatusCode
		closeQuietly(response.Body)
		cancel()
		return nil, status, false
	}
	response.Body = &cancelOnClose{ReadCloser: response.Body, cancel: cancel}
	return response, response.StatusCode, true
}

// upstreamFailed answers a request Stalwart could not serve. cause is a
// fixed code, never upstream text.
func (p *webmailProxy) upstreamFailed(w http.ResponseWriter, r *http.Request, endpoint, cause string) {
	p.metrics.request(r.Context(), endpoint, outcomeUpstreamError)
	p.log.WarnContext(r.Context(), "webmail upstream failed", "endpoint", endpoint, "cause", cause, "request_id", requestIDFrom(r.Context()))
	writeProblem(w, r, http.StatusBadGateway, reason.Unavailable, "The mail server could not answer; try again shortly.", "", 0)
}

// joinPath returns the configured Stalwart address with the path and query
// of a URL Stalwart advertised, so the master credentials only ever reach
// the configured host, whatever the session says.
func (p *webmailProxy) joinPath(advertised string) string {
	parsed, err := url.Parse(advertised)
	if err != nil {
		return p.upstream.String()
	}
	target := *p.upstream
	target.Path, target.RawPath, target.RawQuery = parsed.Path, parsed.RawPath, parsed.RawQuery
	return target.String()
}

// writeRejection answers a request internal/webmail refused.
func writeRejection(w http.ResponseWriter, r *http.Request, rejection *webmail.RejectionError) {
	switch rejection.Kind {
	case webmail.RejectTooLarge:
		writeProblem(w, r, 0, reason.MessageTooLarge, rejection.Detail, "", 0)
	case webmail.RejectWrongAccount, webmail.RejectForeignSender, webmail.RejectReadOnlyAccount, webmail.RejectOwnAccountOnly:
		writeProblem(w, r, 0, reason.UnauthorizedScope, rejection.Detail, "", 0)
	default:
		writeProblem(w, r, 0, reason.InvalidArgument, rejection.Detail, "", 0)
	}
}

func writeJSONBytes(w http.ResponseWriter, status int, payload []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	writeBody(w, payload)
}

func closeQuietly(c io.Closer) { _ = c.Close() } //nolint:gosec // a close error on a read body is not actionable

// cancelOnClose cancels the request context when the body is closed.
type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelOnClose) Close() error {
	defer c.cancel()
	return c.ReadCloser.Close() //nolint:wrapcheck // transparent wrapper
}

// expiringCache is a small bounded map whose entries expire. When it is full
// it drops the expired entries and, if that is not enough, everything: an
// attacker filling it only costs the next requests a lookup.
type expiringCache[V any] struct {
	mu      sync.Mutex
	ttl     time.Duration
	limit   int
	now     func() time.Time
	entries map[string]expiringEntry[V]
}

type expiringEntry[V any] struct {
	value   V
	expires time.Time
}

func newExpiringCache[V any](ttl time.Duration, limit int, now func() time.Time) *expiringCache[V] {
	return &expiringCache[V]{ttl: ttl, limit: limit, now: now, entries: make(map[string]expiringEntry[V])}
}

func (c *expiringCache[V]) get(key string) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, found := c.entries[key]
	if !found || !c.now().Before(entry.expires) {
		delete(c.entries, key)
		var zero V
		return zero, false
	}
	return entry.value, true
}

func (c *expiringCache[V]) put(key string, value V) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if len(c.entries) >= c.limit {
		for k, entry := range c.entries {
			if !now.Before(entry.expires) {
				delete(c.entries, k)
			}
		}
		if len(c.entries) >= c.limit {
			clear(c.entries)
		}
	}
	c.entries[key] = expiringEntry[V]{value: value, expires: now.Add(c.ttl)}
}

// webmailMetrics are the proxy's instruments. Labels are low-cardinality
// only: no address, mailbox, organization or client.
type webmailMetrics struct {
	requests   metric.Int64Counter
	rejections metric.Int64Counter
}

func newWebmailMetrics(meter metric.Meter) (webmailMetrics, error) {
	if meter == nil {
		meter = noop.NewMeterProvider().Meter("webmail")
	}
	requests, err := meter.Int64Counter("concord_webmail_requests_total",
		metric.WithDescription("Webmail JMAP proxy requests by endpoint and outcome."), metric.WithUnit("{request}"))
	if err != nil {
		return webmailMetrics{}, fmt.Errorf("httpapi: webmail metric: %w", err)
	}
	rejections, err := meter.Int64Counter("concord_webmail_rejections_total",
		metric.WithDescription("Webmail JMAP requests refused before reaching the mail server, by kind."), metric.WithUnit("{request}"))
	if err != nil {
		return webmailMetrics{}, fmt.Errorf("httpapi: webmail metric: %w", err)
	}
	return webmailMetrics{requests: requests, rejections: rejections}, nil
}

func (m webmailMetrics) request(ctx context.Context, endpoint, outcome string) {
	m.requests.Add(ctx, 1, metric.WithAttributes(attribute.String("endpoint", endpoint), attribute.String("outcome", outcome)))
}

func (m webmailMetrics) rejection(ctx context.Context, kind webmail.RejectionKind) {
	m.rejections.Add(ctx, 1, metric.WithAttributes(attribute.String("kind", string(kind))))
}
