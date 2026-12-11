-- KumoMTA policy for Concord (ADR-002, docs/DELIVERABILITY.md §4).
--
-- KumoMTA is the outbound engine only. concord-core has already applied
-- every policy gate and DKIM-signed the message; it injects each recipient
-- through the HTTP API (/api/inject/v1) with a signed VERP envelope sender
-- and three headers this policy turns into routing metadata:
--
--   X-Concord-Tenant  organization ID  -> queue tenant (per-tenant shaping)
--   X-Concord-Pool    probation|tx|mkt|dedicated -> egress pool
--   X-Concord-Stream  transactional|marketing (informational)
--
-- The headers are removed before delivery. Kumo never signs (no DKIM
-- here: re-signing would break alignment with the customer's d=).
--
-- Delivery results (Delivery, TransientFailure, Bounce, Expiration,
-- Feedback) are POSTed as JSON to concord-worker, which relays them to the
-- core (internal/ops/kumoevents).
--
-- Secrets come from the environment, never from this file:
--   KUMO_INJECT_TOKEN   bearer token concord-core presents (CONCORD_KUMOMTA_TOKEN)
--   KUMO_HOOK_URL       concord-worker endpoint, e.g. http://concord-worker:8080/kumomta/events
--   KUMO_HOOK_SECRET    bearer secret for the hook (CONCORD_KUMO_HOOK_SECRET;
--                       during a rotation concord-worker also accepts
--                       CONCORD_KUMO_HOOK_SECRET_PREVIOUS)
-- Optional:
--   KUMO_HTTP_LISTEN    default 0.0.0.0:8000
--   KUMO_HTTP_TLS       "true" to serve the injection API over TLS (production)
--   KUMO_TLS_CERT, KUMO_TLS_KEY  certificate files when KUMO_HTTP_TLS=true
--   KUMO_SMART_HOST     route every message to this host:port (development:
--                       Mailpit, so nothing reaches the internet)
--   KUMO_POLICY_DIR     default /opt/kumomta/etc/policy
--   KUMO_RESOLVER_SERVERS  comma-separated IP:port list of the validating
--                       resolver (Unbound, docs/DNS.md section 9); DNSSEC
--                       answers are validated. Default: the system resolver.
--   KUMO_NODE_NAME      the node this pod runs on. With it set, the egress
--                       sources are read from egress-<node>.toml when that
--                       file exists (a Floating IP is configured on one node
--                       only, so a pod binds only its own node's addresses).
--   KUMO_EGRESS_REQUIRE_NODE_FILE  "true" to refuse to start without
--                       egress-<node>.toml instead of falling back to
--                       egress.toml (the cluster sets it with per-node files).
--   KUMO_LOCAL_LOGS     "false" to skip the local log segments (the cluster:
--                       they have no retention); delivery results still go to
--                       the hook. Default "true".
local kumo = require 'kumo'
local shaping = require 'policy-extras.shaping'
local sources = require 'policy-extras.sources'
local log_hooks = require 'policy-extras.log_hooks'

local function env(name, default)
  local v = os.getenv(name)
  if v == nil or v == '' then
    if default == nil then
      error(name .. ' is required')
    end
    return default
  end
  return v
end

local POLICY_DIR = env('KUMO_POLICY_DIR', '/opt/kumomta/etc/policy')
local INJECT_TOKEN = env 'KUMO_INJECT_TOKEN'
local HOOK_URL = env 'KUMO_HOOK_URL'
local HOOK_SECRET = env 'KUMO_HOOK_SECRET'
local HTTP_LISTEN = env('KUMO_HTTP_LISTEN', '0.0.0.0:8000')
local HTTP_TLS = env('KUMO_HTTP_TLS', 'false') == 'true'
local SMART_HOST = os.getenv 'KUMO_SMART_HOST'
local RESOLVER_SERVERS = os.getenv 'KUMO_RESOLVER_SERVERS'
local NODE_NAME = os.getenv 'KUMO_NODE_NAME'
local REQUIRE_NODE_EGRESS = env('KUMO_EGRESS_REQUIRE_NODE_FILE', 'false') == 'true'
local LOCAL_LOGS = env('KUMO_LOCAL_LOGS', 'true') == 'true'

if #INJECT_TOKEN < 32 or #HOOK_SECRET < 32 then
  error 'KUMO_INJECT_TOKEN and KUMO_HOOK_SECRET must be at least 32 bytes'
end

-- Pools a message may name; anything else falls back to the probation pool
-- (the most restricted one), never to a better reputation.
local POOLS = { probation = true, tx = true, mkt = true }

local function file_exists(path)
  local file = io.open(path, 'r')
  if file == nil then
    return false
  end
  file:close()
  return true
end

-- The egress file of this node: egress-<node>.toml when it exists, else
-- egress.toml, unless the deployment requires a per-node file (then a node
-- nobody generated sources for refuses to start rather than send from the
-- node's own address).
local function egress_file()
  if NODE_NAME ~= nil and NODE_NAME ~= '' then
    local per_node = POLICY_DIR .. '/egress-' .. NODE_NAME .. '.toml'
    if file_exists(per_node) then
      return per_node
    end
  end
  if REQUIRE_NODE_EGRESS then
    error('no egress sources for node ' .. tostring(NODE_NAME) .. ' (egress-<node>.toml)')
  end
  return POLICY_DIR .. '/egress.toml'
end

-- Egress sources and pools (IPs, EHLO names) are generated from
-- deploy/infra into egress.toml; see that file for the format.
sources:setup { egress_file() }

-- Per-ISP shaping: connection, rate and concurrency limits per destination.
local get_shaping_config = shaping:setup { POLICY_DIR .. '/shaping.toml' }
kumo.on('get_egress_path_config', get_shaping_config)

-- Compares two strings in a time that depends only on the expected value's
-- length, never on where they differ (Lua's == stops at the first
-- difference). The core and concord-worker compare secrets the same way.
local function constant_time_equals(given, expected)
  if type(given) ~= 'string' or type(expected) ~= 'string' then
    return false
  end
  local diff = #given ~ #expected
  for i = 1, #expected do
    diff = diff | ((string.byte(given, i) or 0) ~ string.byte(expected, i))
  end
  return diff == 0
end

-- Hook replies after which a record is dropped: concord-worker can never
-- accept it (malformed, too large, wrong content type). Everything else,
-- including 401, 403 and 404 (a secret mismatch during a rotation, or the
-- endpoint disabled by a worker deploy without CONCORD_KUMO_HOOK_SECRET),
-- is a configuration or availability problem: the record is retried for up
-- to max_age, so results are delayed, not lost.
local PERMANENT = { [400] = true, [413] = true, [415] = true }

-- Records the core needs; Reception, rebinds and others are not posted.
local WANTED = {
  Delivery = true,
  TransientFailure = true,
  Bounce = true,
  Expiration = true,
  Feedback = true,
}

log_hooks:new {
  name = 'concord',
  queue_config = {
    retry_interval = '30s',
    max_retry_interval = '10m',
    max_age = '3d',
  },
  -- Returns true to drop a record.
  filter = function(msg, _hook_name)
    local record = msg:get_meta 'log_record'
    return not (record and WANTED[record.type])
  end,
  constructor = function(_domain, _tenant, _campaign)
    local connection = {}
    local client = kumo.http.build_client {}
    function connection:send(message)
      local response = client
        :post(HOOK_URL)
        :header('Content-Type', 'application/json')
        :header('Authorization', 'Bearer ' .. HOOK_SECRET)
        :body(message:get_data())
        :send()
      local status = response:status_code()
      local disposition = string.format('%d %s', status, response:status_reason())
      if response:status_is_success() then
        return disposition
      end
      if PERMANENT[status] then
        -- The record itself is unacceptable; retrying cannot help.
        kumo.reject(500, disposition)
      end
      -- Unavailable or misconfigured (429, 5xx, 401, 403, 404, ...):
      -- retry later.
      kumo.reject(400, disposition)
    end
    function connection:close()
      client:close()
    end
    return connection
  end,
}

kumo.on('init', function()
  if RESOLVER_SERVERS ~= nil and RESOLVER_SERVERS ~= '' then
    local name_servers = {}
    for server in string.gmatch(RESOLVER_SERVERS, '[^,]+') do
      table.insert(name_servers, server)
    end
    -- DNSSEC validation (and so DANE) through the platform's Unbound.
    kumo.dns.configure_resolver {
      name_servers = name_servers,
      options = { validate = true },
    }
  end

  local listener = {
    listen = HTTP_LISTEN,
    -- Only loopback skips authentication; concord-core authenticates.
    trusted_hosts = { '127.0.0.1', '::1' },
    use_tls = HTTP_TLS,
  }
  if HTTP_TLS then
    listener.tls_certificate = env 'KUMO_TLS_CERT'
    listener.tls_private_key = env 'KUMO_TLS_KEY'
  end
  kumo.start_http_listener(listener)

  kumo.define_spool {
    name = 'data',
    path = '/var/spool/kumomta/data',
    kind = 'RocksDB',
  }
  kumo.define_spool {
    name = 'meta',
    path = '/var/spool/kumomta/meta',
    kind = 'RocksDB',
  }
  if LOCAL_LOGS then
    kumo.configure_local_logs {
      log_dir = '/var/log/kumomta',
      max_segment_duration = '1 minute',
      -- Never log message headers or bodies (docs/COMPLIANCE.md).
      headers = {},
    }
  end
end)

-- The injection API accepts only concord-core's bearer token.
kumo.on('http_server_validate_auth_bearer', function(token)
  return constant_time_equals(token, INJECT_TOKEN)
end)

kumo.on('http_server_validate_auth_basic', function(_user, _password)
  return false
end)

-- Turn the routing headers into metadata and remove them. The queue is
-- campaign:tenant@domain, so shaping and suspensions apply per tenant and
-- pool without one tenant's backlog delaying another's.
kumo.on('http_message_generated', function(msg)
  local tenant = msg:get_first_named_header_value 'X-Concord-Tenant'
  local pool = msg:get_first_named_header_value 'X-Concord-Pool'
  for _, name in ipairs { 'X-Concord-Tenant', 'X-Concord-Pool', 'X-Concord-Stream' } do
    msg:remove_all_named_headers(name)
  end
  if not tenant or tenant == '' then
    kumo.reject(550, '5.7.1 missing tenant')
  end
  if pool == 'dedicated' then
    pool = 'ded_' .. tenant
  elseif not POOLS[pool] then
    pool = 'probation'
  end
  msg:set_meta('tenant', tenant)
  msg:set_meta('campaign', pool)
end)

kumo.on('get_queue_config', function(_domain, tenant, campaign, _routing_domain)
  local params = {
    egress_pool = campaign or 'probation',
    retry_interval = '5m',
    max_retry_interval = '1h',
    max_age = '3d',
  }
  if tenant == nil or tenant == '' then
    params.egress_pool = 'probation'
  end
  if SMART_HOST and SMART_HOST ~= '' then
    -- Development: deliver everything to Mailpit.
    params.protocol = { smtp = { mx_list = { SMART_HOST } } }
  end
  return kumo.make_queue_config(params)
end)
