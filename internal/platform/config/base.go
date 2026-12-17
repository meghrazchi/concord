package config

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"strings"
	"time"
)

// Environment is the deployment environment.
type Environment string

// Supported environments.
const (
	EnvDev     Environment = "dev"
	EnvStaging Environment = "staging"
	EnvProd    Environment = "prod"
)

// UnmarshalText accepts dev, staging or prod.
func (e *Environment) UnmarshalText(b []byte) error {
	switch v := Environment(strings.TrimSpace(string(b))); v {
	case EnvDev, EnvStaging, EnvProd:
		*e = v
		return nil
	default:
		return fmt.Errorf("must be one of dev, staging, prod (got %q)", string(b))
	}
}

// OTLPProtocol selects the OTLP exporter transport.
type OTLPProtocol string

// Supported OTLP protocols (the names follow OTEL_EXPORTER_OTLP_PROTOCOL).
const (
	OTLPGRPC OTLPProtocol = "grpc"
	OTLPHTTP OTLPProtocol = "http/protobuf"
)

// UnmarshalText accepts grpc or http/protobuf.
func (p *OTLPProtocol) UnmarshalText(b []byte) error {
	switch v := OTLPProtocol(strings.TrimSpace(string(b))); v {
	case OTLPGRPC, OTLPHTTP:
		*p = v
		return nil
	default:
		return fmt.Errorf("must be grpc or http/protobuf (got %q)", string(b))
	}
}

// Base is the configuration every Concord binary shares. Embed it in a
// service-specific struct (without an env tag) to inherit the variables.
type Base struct {
	// Env is the deployment environment (CONCORD_ENV).
	Env Environment `env:"ENV" envDefault:"dev"`
	// ServiceName is the service.name resource attribute and log field
	// (CONCORD_SERVICE_NAME). Each binary supplies a default.
	ServiceName string `env:"SERVICE_NAME"`
	// LogLevel is debug, info, warn or error (CONCORD_LOG_LEVEL).
	LogLevel slog.Level `env:"LOG_LEVEL" envDefault:"info"`
	// HTTPAddr is the public listener (CONCORD_HTTP_ADDR).
	HTTPAddr string `env:"HTTP_ADDR" envDefault:":8080"`
	// AdminAddr serves /livez, /readyz and /metrics (CONCORD_ADMIN_ADDR). It must
	// never be exposed publicly.
	AdminAddr string `env:"ADMIN_ADDR" envDefault:":9090"`
	// OTLPEndpoint enables OTLP export of traces and metrics when set
	// (CONCORD_OTLP_ENDPOINT), for example "otel-collector:4317" for gRPC or
	// "http://otel-collector:4318" for HTTP.
	OTLPEndpoint string `env:"OTLP_ENDPOINT"`
	// OTLPProtocol is grpc or http/protobuf (CONCORD_OTLP_PROTOCOL).
	OTLPProtocol OTLPProtocol `env:"OTLP_PROTOCOL" envDefault:"grpc"`
	// OTLPInsecure disables TLS to the collector (CONCORD_OTLP_INSECURE). Only
	// allowed outside prod.
	OTLPInsecure bool `env:"OTLP_INSECURE" envDefault:"false"`
	// WorkloadTokenFile is the projected service account token this workload
	// presents to the Mail Core (CONCORD_WORKLOAD_TOKEN_FILE; audience
	// concord-core, rotated by kubelet). Empty sends none, as in dev and
	// compose. Read by the services that call the core
	// (internal/platform/workload).
	WorkloadTokenFile string `env:"WORKLOAD_TOKEN_FILE"`
	// ShutdownDrainDelay is how long /readyz reports 503 before listeners stop,
	// so endpoints propagate (CONCORD_SHUTDOWN_DRAIN_DELAY).
	ShutdownDrainDelay time.Duration `env:"SHUTDOWN_DRAIN_DELAY" envDefault:"5s"`
	// ShutdownTimeout is the budget for draining in-flight work and flushing
	// telemetry after the drain delay (CONCORD_SHUTDOWN_TIMEOUT).
	ShutdownTimeout time.Duration `env:"SHUTDOWN_TIMEOUT" envDefault:"30s"`
}

// Validate checks cross-field rules and value ranges.
func (b *Base) Validate() error {
	var errs []error
	if strings.TrimSpace(b.ServiceName) == "" {
		errs = append(errs, Invalid("SERVICE_NAME", "must not be empty"))
	}
	if err := checkAddr(b.HTTPAddr); err != nil {
		errs = append(errs, Invalid("HTTP_ADDR", err.Error()))
	}
	if err := checkAddr(b.AdminAddr); err != nil {
		errs = append(errs, Invalid("ADMIN_ADDR", err.Error()))
	}
	if b.HTTPAddr == b.AdminAddr && !isAnyPort(b.HTTPAddr) {
		errs = append(errs, Invalid("ADMIN_ADDR", "must differ from CONCORD_HTTP_ADDR"))
	}
	errs = append(errs, b.validateOTLP())
	if b.ShutdownDrainDelay < 0 || b.ShutdownDrainDelay > time.Minute {
		errs = append(errs, Invalid("SHUTDOWN_DRAIN_DELAY", "must be between 0s and 1m"))
	}
	if b.ShutdownTimeout <= 0 || b.ShutdownTimeout > 5*time.Minute {
		errs = append(errs, Invalid("SHUTDOWN_TIMEOUT", "must be greater than 0s and at most 5m"))
	}
	return errors.Join(errs...)
}

func (b *Base) validateOTLP() error {
	if b.OTLPInsecure && b.Env == EnvProd {
		return Invalid("OTLP_INSECURE", "must be false in prod")
	}
	if b.OTLPEndpoint == "" {
		return nil
	}
	switch b.OTLPProtocol {
	case OTLPHTTP:
		u, err := url.Parse(b.OTLPEndpoint)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return Invalid("OTLP_ENDPOINT", "must be an http(s) URL when CONCORD_OTLP_PROTOCOL=http/protobuf")
		}
	default:
		if _, _, err := net.SplitHostPort(b.OTLPEndpoint); err != nil || strings.Contains(b.OTLPEndpoint, "/") {
			return Invalid("OTLP_ENDPOINT", "must be host:port when CONCORD_OTLP_PROTOCOL=grpc")
		}
	}
	return nil
}

func checkAddr(addr string) error {
	if _, _, err := net.SplitHostPort(addr); err != nil {
		return errors.New("must be host:port or :port")
	}
	return nil
}

// isAnyPort reports whether addr asks the kernel for a free port (port 0):
// two such listeners never collide, so the same address is allowed twice
// (tests listen on 127.0.0.1:0 without a DNS lookup of localhost).
func isAnyPort(addr string) bool {
	_, port, err := net.SplitHostPort(addr)
	return err == nil && port == "0"
}
