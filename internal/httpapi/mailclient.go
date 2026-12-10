package httpapi

import (
	"encoding/json"
	"encoding/xml"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
)

// Mail-client autoconfig hosts and paths (docs/DNS.md "Mail-client
// autoconfig"). Thunderbird asks autoconfig.<domain>; Outlook asks
// autodiscover.<domain>.
const (
	autoconfigHostPrefix   = "autoconfig."
	autodiscoverHostPrefix = "autodiscover."

	thunderbirdWellKnownPath = "/.well-known/autoconfig/mail/config-v1.1.xml"
	thunderbirdLegacyPath    = "/mail/config-v1.1.xml"
	autodiscoverXMLPath      = "/autodiscover/autodiscover.xml"
	autodiscoverXMLPathCaps  = "/Autodiscover/Autodiscover.xml"
	autodiscoverJSONPath     = "/autodiscover/autodiscover.json/v1.0/{email}"

	autodiscoverV1Protocol = "AutodiscoverV1"
	maxEmailAddressBytes   = 254
	maxLocalPartBytes      = 64
)

// Namespaces of the Outlook (POX) autodiscover documents.
const (
	autodiscoverResponseNamespace = "http://schemas.microsoft.com/exchange/autodiscover/responseschema/2006"
	outlookResponseNamespace      = "http://schemas.microsoft.com/exchange/autodiscover/outlook/responseschema/2006a"
)

// mailClientHostDomain returns the mailbox domain of an autoconfig or
// autodiscover host, and false for any other host.
func mailClientHostDomain(host string) (string, bool) {
	for _, prefix := range []string{autoconfigHostPrefix, autodiscoverHostPrefix} {
		if domain, found := strings.CutPrefix(host, prefix); found && validPolicyDomain(domain) {
			return domain, true
		}
	}
	return "", false
}

// addressDomain returns the lower-cased domain of an email address, and
// false for a string that is not shaped like one.
func addressDomain(address string) (string, bool) {
	address = strings.TrimSpace(address)
	at := strings.LastIndexByte(address, '@')
	if len(address) > maxEmailAddressBytes || at < 1 || at > maxLocalPartBytes || at == len(address)-1 {
		return "", false
	}
	return strings.ToLower(address[at+1:]), true
}

// addressMatchesHost reports whether address belongs to the domain of the
// autoconfig host. A client that asks one domain's host about another
// domain's address is misconfigured or probing, and gets the uniform 404.
func addressMatchesHost(address, hostDomain string) bool {
	domain, ok := addressDomain(address)
	return ok && domain == hostDomain
}

// mailClientServer is one server of a domain's mail-client settings.
type mailClientServer struct {
	protocol corev1.MailClientProtocol
	host     string
	port     uint32
	security corev1.MailClientSecurity
}

// mailClientServers asks the core for the servers of domain. On failure
// it has already answered (404 for a domain without inbound mail) and
// returns false.
func (e *Edge) mailClientServers(w http.ResponseWriter, r *http.Request, domain string) ([]mailClientServer, bool) {
	res, err := edgeCall(e, r, &corev1.GetMailClientConfigRequest{Domain: domain}, e.core.GetMailClientConfig)
	if err != nil {
		e.edgeFailure(w, r, err)
		return nil, false
	}
	servers := make([]mailClientServer, 0, len(res.GetServers()))
	for _, server := range res.GetServers() {
		servers = append(servers, mailClientServer{
			protocol: server.GetProtocol(), host: server.GetHost(), port: server.GetPort(), security: server.GetSecurity(),
		})
	}
	return servers, true
}

// thunderbirdConfig serves the Mozilla autoconfig document
// (config-v1.1.xml). It answers per domain: the optional emailaddress
// query parameter must belong to the host's domain and is otherwise
// ignored, so the answer says nothing about the mailbox.
func (e *Edge) thunderbirdConfig(w http.ResponseWriter, r *http.Request) {
	domain, _ := mailClientHostDomain(normalizeHost(r.Host))
	if address := r.URL.Query().Get("emailaddress"); address != "" && !addressMatchesHost(address, domain) {
		edgeNotFound(w)
		return
	}
	servers, ok := e.mailClientServers(w, r, domain)
	if !ok {
		return
	}
	edgeXML(w, http.StatusOK, "application/xml", thunderbirdDocument(domain, servers))
}

// autodiscoverXML serves Outlook's POX autodiscover (POST with the
// address in the body). The body is capped (MaxEdgeBodyBytes) and parsed
// by encoding/xml, which expands no entity and fetches nothing.
func (e *Edge) autodiscoverXML(w http.ResponseWriter, r *http.Request) {
	address, ok := readAutodiscoverAddress(r)
	if !ok {
		edgeText(w, http.StatusBadRequest, "The request body must be an Autodiscover request with an EMailAddress.\n")
		return
	}
	domain, _ := mailClientHostDomain(normalizeHost(r.Host))
	if !addressMatchesHost(address, domain) {
		edgeNotFound(w)
		return
	}
	servers, found := e.mailClientServers(w, r, domain)
	if !found {
		return
	}
	edgeXML(w, http.StatusOK, "text/xml", outlookDocument(strings.TrimSpace(address), servers))
}

// autodiscoverRequest is the POX request of Outlook.
type autodiscoverRequest struct {
	XMLName xml.Name `xml:"Autodiscover"`
	Request struct {
		EMailAddress string `xml:"EMailAddress"`
	} `xml:"Request"`
}

// readAutodiscoverAddress reads the address of a POX request. It reports
// false for a body that is oversized, not XML, or has no address.
func readAutodiscoverAddress(r *http.Request) (string, bool) {
	var request autodiscoverRequest
	if err := xml.NewDecoder(r.Body).Decode(&request); err != nil {
		return "", false
	}
	address := strings.TrimSpace(request.Request.EMailAddress)
	return address, address != ""
}

// autodiscoverJSONResponse is the answer of the v2 (JSON) protocol: it
// sends the client on to the POX endpoint.
type autodiscoverJSONResponse struct {
	Protocol  string `json:"Protocol,omitempty"`
	URL       string `json:"Url,omitempty"`
	ErrorCode string `json:"ErrorCode,omitempty"`
	Message   string `json:"ErrorMessage,omitempty"`
}

// autodiscoverJSON serves GET /autodiscover/autodiscover.json/v1.0/{email}
// ?Protocol=AutodiscoverV1: the redirect to the POX endpoint of the same
// host, for domains with inbound mail.
func (e *Edge) autodiscoverJSON(w http.ResponseWriter, r *http.Request) {
	domain, _ := mailClientHostDomain(normalizeHost(r.Host))
	address, err := url.PathUnescape(r.PathValue("email"))
	if err != nil || !addressMatchesHost(address, domain) {
		edgeNotFound(w)
		return
	}
	if r.URL.Query().Get("Protocol") != autodiscoverV1Protocol {
		writeAutodiscoverJSON(w, http.StatusBadRequest, autodiscoverJSONResponse{
			ErrorCode: "InvalidProtocol", Message: "The only supported protocol is " + autodiscoverV1Protocol + ".",
		})
		return
	}
	if _, ok := e.mailClientServers(w, r, domain); !ok {
		return
	}
	writeAutodiscoverJSON(w, http.StatusOK, autodiscoverJSONResponse{
		Protocol: autodiscoverV1Protocol, URL: "https://" + autodiscoverHostPrefix + domain + autodiscoverXMLPath,
	})
}

func writeAutodiscoverJSON(w http.ResponseWriter, status int, body autodiscoverJSONResponse) {
	encoded, err := json.Marshal(body)
	if err != nil {
		edgeText(w, http.StatusInternalServerError, "Internal error.\n")
		return
	}
	h := w.Header()
	h.Set("Content-Type", "application/json; charset=utf-8")
	h.Set("Content-Length", strconv.Itoa(len(encoded)))
	w.WriteHeader(status)
	writeBody(w, encoded)
}

// edgeXML writes an XML document with the given media type.
func edgeXML(w http.ResponseWriter, status int, mediaType, document string) {
	h := w.Header()
	h.Set("Content-Type", mediaType+"; charset=utf-8")
	h.Set("Content-Length", strconv.Itoa(len(document)))
	w.WriteHeader(status)
	// The document comes from encoding/xml, which escapes every value
	// (including the client's address); it is served as XML, never HTML.
	if _, err := io.WriteString(w, document); err != nil { //nolint:gosec // G705: escaped XML, see above
		return // the client went away
	}
}

// marshalDocument renders v as an indented XML document. v holds only
// strings and numbers, so marshaling cannot fail; a failure would be a
// programming error and yields an empty document.
func marshalDocument(v any) string {
	body, err := xml.MarshalIndent(v, "", "  ")
	if err != nil {
		return ""
	}
	return xml.Header + string(body) + "\n"
}

// Thunderbird (Mozilla autoconfig v1.1) document.

type thunderbirdServer struct {
	Type           string `xml:"type,attr"`
	Hostname       string `xml:"hostname"`
	Port           uint32 `xml:"port"`
	SocketType     string `xml:"socketType"`
	Authentication string `xml:"authentication"`
	Username       string `xml:"username"`
}

type thunderbirdProvider struct {
	ID               string              `xml:"id,attr"`
	Domain           string              `xml:"domain"`
	DisplayName      string              `xml:"displayName"`
	DisplayShortName string              `xml:"displayShortName"`
	Incoming         []thunderbirdServer `xml:"incomingServer"`
	Outgoing         []thunderbirdServer `xml:"outgoingServer"`
}

type thunderbirdConfigDocument struct {
	XMLName  xml.Name            `xml:"clientConfig"`
	Version  string              `xml:"version,attr"`
	Provider thunderbirdProvider `xml:"emailProvider"`
}

// thunderbirdUsername is Thunderbird's placeholder for the full address.
const thunderbirdUsername = "%EMAILADDRESS%"

func thunderbirdDocument(domain string, servers []mailClientServer) string {
	provider := thunderbirdProvider{ID: domain, Domain: domain, DisplayName: domain, DisplayShortName: domain}
	for _, server := range servers {
		entry := thunderbirdServer{
			Hostname: server.host, Port: server.port, SocketType: thunderbirdSocketType(server.security),
			Authentication: "password-cleartext", Username: thunderbirdUsername,
		}
		switch server.protocol {
		case corev1.MailClientProtocol_MAIL_CLIENT_PROTOCOL_IMAP:
			entry.Type = "imap"
			provider.Incoming = append(provider.Incoming, entry)
		case corev1.MailClientProtocol_MAIL_CLIENT_PROTOCOL_POP3:
			entry.Type = "pop3"
			provider.Incoming = append(provider.Incoming, entry)
		case corev1.MailClientProtocol_MAIL_CLIENT_PROTOCOL_SMTP:
			entry.Type = "smtp"
			provider.Outgoing = append(provider.Outgoing, entry)
		case corev1.MailClientProtocol_MAIL_CLIENT_PROTOCOL_UNSPECIFIED:
			// Not a server a client can use.
		}
	}
	return marshalDocument(thunderbirdConfigDocument{Version: "1.1", Provider: provider})
}

func thunderbirdSocketType(security corev1.MailClientSecurity) string {
	if security == corev1.MailClientSecurity_MAIL_CLIENT_SECURITY_STARTTLS {
		return "STARTTLS"
	}
	return "SSL"
}

// Outlook (POX) document.

type outlookProtocol struct {
	Type           string `xml:"Type"`
	Server         string `xml:"Server"`
	Port           uint32 `xml:"Port"`
	DomainRequired string `xml:"DomainRequired"`
	SPA            string `xml:"SPA"`
	SSL            string `xml:"SSL"`
	Encryption     string `xml:"Encryption"`
	AuthRequired   string `xml:"AuthRequired"`
	LoginName      string `xml:"LoginName"`
}

type outlookAccount struct {
	AccountType string            `xml:"AccountType"`
	Action      string            `xml:"Action"`
	Protocols   []outlookProtocol `xml:"Protocol"`
}

type outlookResponse struct {
	XMLName xml.Name       `xml:"Response"`
	Xmlns   string         `xml:"xmlns,attr"`
	Account outlookAccount `xml:"Account"`
}

type outlookDocumentRoot struct {
	XMLName  xml.Name        `xml:"Autodiscover"`
	Xmlns    string          `xml:"xmlns,attr"`
	Response outlookResponse `xml:"Response"`
}

func outlookDocument(address string, servers []mailClientServer) string {
	account := outlookAccount{AccountType: "email", Action: "settings"}
	for _, server := range servers {
		protocolName, known := outlookProtocolName(server.protocol)
		if !known {
			continue
		}
		account.Protocols = append(account.Protocols, outlookProtocol{
			Type: protocolName, Server: server.host, Port: server.port,
			DomainRequired: "off", SPA: "off", SSL: "on", Encryption: outlookEncryption(server.security),
			AuthRequired: "on", LoginName: address,
		})
	}
	return marshalDocument(outlookDocumentRoot{
		Xmlns:    autodiscoverResponseNamespace,
		Response: outlookResponse{Xmlns: outlookResponseNamespace, Account: account},
	})
}

func outlookProtocolName(protocol corev1.MailClientProtocol) (string, bool) {
	switch protocol {
	case corev1.MailClientProtocol_MAIL_CLIENT_PROTOCOL_IMAP:
		return "IMAP", true
	case corev1.MailClientProtocol_MAIL_CLIENT_PROTOCOL_POP3:
		return "POP3", true
	case corev1.MailClientProtocol_MAIL_CLIENT_PROTOCOL_SMTP:
		return "SMTP", true
	default:
		return "", false
	}
}

func outlookEncryption(security corev1.MailClientSecurity) string {
	if security == corev1.MailClientSecurity_MAIL_CLIENT_SECURITY_STARTTLS {
		return "TLS"
	}
	return "SSL"
}
