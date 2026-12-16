// Platform DNS zone as code (DNSControl, ADR-016, docs/DNS.md section 1).
//
// Nothing here is edited in a provider dashboard. Pull requests run
// `dnscontrol check` (no credentials); merges to main run `preview` and,
// after the dns-prod approval, `push` (.github/workflows/dns.yml).
//
// Inputs, all read from files so that nothing is typed twice:
//   - platform.json (or -v platform=<file>): zone name, addresses of the load
//     balancers and mail nodes (deploy/infra outputs), DKIM keys of the
//     platform's own mail, the MTA-STS policy id, CAA.
//   - each environment's egress inventory (deploy/kumomta/egress-inventory.json
//     for prod): every sending IP gets its forward A record here and its
//     PTR in deploy/infra, and every IP that is not retired is in the
//     environment's SPF record. scripts/check-egress-dns.sh fails when any of
//     the three disagree.
//
// Host names match what the code expects (internal/core/domain DefaultConfig,
// CONCORD_DNS_* in production): the SPF include spf.<zone>, the return-path
// target bounce.<zone>, the MX hosts mx1/mx2.<zone>, the MTA-STS host
// mta-sts.<zone> and the report host dmarc.<zone>
// (CONCORD_DNS_DMARC_RUA=mailto:dmarc@dmarc.<zone>,
// CONCORD_DNS_TLSRPT_RUA=mailto:tlsrpt@dmarc.<zone>).
//
// DNSSEC: signing is switched on once at the DNS provider and the DS record
// is published at the registrar (docs/runbooks/bootstrap.md step 3); DANE
// TLSA records for mx1/mx2 follow when the DNSSEC chain is verified.

var PLATFORM = require(typeof platform !== "undefined" ? platform : "./platform.json");

var REG_NONE = NewRegistrar("none");
var DNS_MAIN = NewDnsProvider("cloudflare");

var ZONE = PLATFORM.zone;
var REPORT_HOST = PLATFORM.report_host + "." + ZONE;

// fqdn returns the absolute name of a label in the zone.
function fqdn(label) {
  return label === "@" ? ZONE + "." : label + "." + ZONE + ".";
}

// under joins a host label and an environment label ("" is the apex).
function under(host, envLabel) {
  if (envLabel === "") {
    return host;
  }
  return host === "@" ? envLabel : host + "." + envLabel;
}

// relative turns a host name inside the zone into a label; it throws for a
// name outside the zone so that a typo never publishes a record elsewhere.
function relative(hostname) {
  var h = hostname.toLowerCase().replace(/\.$/, "");
  var suffix = "." + ZONE;
  if (h.slice(-suffix.length) !== suffix) {
    throw "egress host " + hostname + " is not inside the zone " + ZONE + " (its A record and PTR must be ours)";
  }
  return h.slice(0, h.length - suffix.length);
}

// addresses returns A and AAAA records for a host.
function addresses(label, addr, meta) {
  var out = [A(label, addr.ipv4, meta)];
  if (addr.ipv6) {
    out.push(AAAA(label, addr.ipv6, meta));
  }
  return out;
}

// mailClientSrv returns the SRV records that let a mail client find the
// servers of the environment's own domain (docs/DNS.md "Mail-client
// autoconfig"). Hosts match CONCORD_DNS_IMAP_HOST, _POP3_HOST, _SMTP_HOST and
// _AUTOCONFIG_HOST.
function mailClientSrv(envLabel) {
  function target(host) {
    return fqdn(under(host, envLabel));
  }
  function service(name) {
    return under(name, envLabel);
  }
  return [
    SRV(service("_imaps._tcp"), 0, 1, 993, target("imap")),
    SRV(service("_pop3s._tcp"), 0, 1, 995, target("pop")),
    SRV(service("_submissions._tcp"), 0, 1, 465, target("smtp")),
    SRV(service("_submission._tcp"), 0, 1, 587, target("smtp")),
    SRV(service("_imap._tcp"), 0, 0, 0, "."),
    SRV(service("_pop3._tcp"), 0, 0, 0, "."),
    SRV(service("_autodiscover._tcp"), 0, 1, 443, target("autoconfig")),
  ];
}

// Records of one environment (prod at the apex, staging below "staging").
function environment(name, env) {
  var inventory = require(env.inventory);
  var label = env.label;
  var records = [];
  var spf = [];
  var mxHosts = Object.keys(env.mail_nodes);

  // Inbound mail nodes (Stalwart, hostNetwork): mx1, mx2, imap, pop.
  mxHosts.forEach(function (host) {
    records = records.concat(addresses(under(host, label), env.mail_nodes[host], CF_PROXY_OFF));
    records = records.concat(addresses(under("imap", label), env.mail_nodes[host], CF_PROXY_OFF));
    records = records.concat(addresses(under("pop", label), env.mail_nodes[host], CF_PROXY_OFF));
  });
  function mxSet(at) {
    return mxHosts.map(function (host) {
      return MX(at, env.mail_nodes[host].mx_priority, fqdn(under(host, label)));
    });
  }

  // HTTPS ingress (Hetzner Load Balancer, PROXY protocol). The API, console
  // and MCP hosts are proxied by the CDN/WAF. mta-sts is DNS-only: customer
  // mta-sts.<domain> CNAMEs point at it, and the edge needs one certificate
  // per customer host (HTTP-01), which a proxy in front would break.
  // autoconfig is the same: customer autoconfig.<domain> and
  // autodiscover.<domain> CNAMEs point at it (mail-client autoconfig).
  // track is the target of the optional links.<domain> CNAME of customers
  // that turn on click and open tracking (CONCORD_DNS_TRACKING_HOST); it is
  // DNS-only for the same reason: one certificate per customer host.
  ["api", "console", "mcp", "unsub"].forEach(function (host) {
    records = records.concat(addresses(under(host, label), env.ingress, CF_PROXY_ON));
  });
  records = records.concat(addresses(under("mta-sts", label), env.ingress, CF_PROXY_OFF));
  records = records.concat(addresses(under("autoconfig", label), env.ingress, CF_PROXY_OFF));
  records = records.concat(addresses(under("track", label), env.ingress, CF_PROXY_OFF));

  // Ownership-by-CNAME zone (CONCORD_DNS_OWNERSHIP_ZONE, docs/DNS.md "Domain
  // claiming"): a customer may publish _concord.<domain> CNAME
  // <token>.verify.<zone> instead of the TXT record, for DNS hosts that
  // cannot add a TXT at that name. The core compares only the CNAME target
  // the customer's own zone returns, but a recursive resolver follows it, and
  // an unanswered target would turn a correct record into SERVFAIL or
  // NXDOMAIN. This wildcard answers every <token>.verify.<zone> with the
  // ingress addresses (A/AAAA, never a CNAME, so the resolver's canonical
  // name keeps the token). It is DNS-only and the ingress serves no site for
  // these names.
  records = records.concat(addresses(under("*.verify", label), env.ingress, CF_PROXY_OFF));

  // Mail-client discovery for the environment's own mail domain (RFC 6186,
  // implicit TLS per RFC 8314), the same records the DNS plan gives an inbox
  // customer domain (internal/core/domain mailclient.go). _imap and _pop3
  // point at "." (priority, weight and port 0): no plain-text service is
  // offered, so a client never falls back to ports 143 and 110.
  records = records.concat(mailClientSrv(label));

  // SMTP submission (465/587) through its own load balancer.
  records = records.concat(addresses(under("smtp", label), env.submission, CF_PROXY_OFF));

  // Egress IPs: A for every inventory entry (the PTR names it), SPF for every
  // IP that may still send.
  inventory.ips.forEach(function (ip) {
    records.push(A(relative(ip.hostname), ip.ip, CF_PROXY_OFF));
    if ((ip.status || "warming") !== "retired") {
      spf.push((ip.ip.indexOf(":") >= 0 ? "ip6:" : "ip4:") + ip.ip);
    }
  });
  if (spf.length === 0) {
    throw "environment " + name + " has no sending IP for its SPF record";
  }
  // spf.<zone> (spf.staging.<zone>) is the record customers include
  // (CONCORD_DNS_SPF_INCLUDE). One ip4 term per IP, no lookups.
  records.push(TXT(under("spf", label), "v=spf1 " + spf.join(" ") + " -all"));

  // Return path (CONCORD_DNS_RETURN_PATH_HOST): customer bounce.<domain>
  // CNAMEs resolve here, so SPF of the envelope sender and its MX are ours.
  records = records.concat(mxSet(under("bounce", label)));
  records.push(TXT(under("bounce", label), "v=spf1 include:" + under("spf", label) + "." + ZONE + " -all"));

  // Inbound mail for the environment's own name.
  records = records.concat(mxSet(under("@", label)));
  return { records: records, mx: mxSet };
}

var prod = environment("prod", PLATFORM.environments.prod);
var staging = environment("staging", PLATFORM.environments.staging);

var dkim = PLATFORM.dkim.map(function (key) {
  return TXT(key.selector + "._domainkey", key.value);
});

D(ZONE, REG_NONE, DnsProvider(DNS_MAIN), DefaultTTL(PLATFORM.ttl),
  prod.records,
  staging.records,

  // Platform mail (identity mail, notifications) is sent as the platform
  // organization's verified domain, through the same pools as customers.
  TXT("@", "v=spf1 include:spf." + ZONE + " -all"),
  dkim,
  TXT("_dmarc", PLATFORM.dmarc + "; rua=mailto:dmarc@" + REPORT_HOST + "; ruf=mailto:dmarc@" + REPORT_HOST),

  // DMARC and TLS-RPT report host (docs/DNS.md "Report addresses"): MX to
  // the report mailbox and the RFC 7489 section 7.1 authorization for every
  // customer domain, whose rua is dmarc+<token>@dmarc.<zone>.
  prod.mx(PLATFORM.report_host),
  TXT("*._report._dmarc." + PLATFORM.report_host, "v=DMARC1"),

  // MTA-STS of the platform zone. The id is the edge's policy id
  // (internal/core/domain/mtasts.go): the first 20 hex characters of
  // SHA-256 of the policy text for the MX hosts and mode in platform.json;
  // scripts/check-egress-dns.sh recomputes and compares it.
  TXT("_mta-sts", "v=STSv1; id=" + PLATFORM.mta_sts_id),
  TXT("_smtp._tls", "v=TLSRPTv1; rua=mailto:tlsrpt@" + REPORT_HOST),

  // The _dk subzones hold the DKIM keys of customers' CNAME-delegated
  // domains (docs/DNS.md "CNAME-delegated DKIM"). The Mail Core writes and
  // rotates them, per domain, through the provider API
  // (CONCORD_DNS_DKIM_ZONE): DNSControl must never delete or overwrite
  // them, so every TXT record below _dk (prod) and _dk.staging is ignored.
  // Only the core's own credential writes there.
  IGNORE("*._dk", "TXT"),
  IGNORE("*._dk.staging", "TXT"),

  // Only the listed CAs may issue for the zone; report violations.
  CAA_BUILDER({
    label: "@",
    iodef: PLATFORM.caa.iodef,
    iodef_critical: false,
    issue: PLATFORM.caa.issue,
    issuewild: "none",
  })
);
