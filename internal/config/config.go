package config

import (
	"errors"
	"fmt"
	"log"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/thushan/olla/internal/core/constants"

	"github.com/thushan/olla/internal/util"

	"github.com/docker/go-units"
	"gopkg.in/yaml.v3"
)

const (
	DefaultPort              = 40114
	DefaultHost              = "localhost"
	DefaultAllHost           = "0.0.0.0" // local dev may use this
	DefaultProxyProfile      = constants.ConfigurationProxyProfileAuto
	DefaultProxyEngine       = "olla"
	DefaultLoadBalancer      = "least-connections"
	DefaultModelRegistryType = "memory"
	DefaultDiscoveryType     = "static"
)

var DefaultLocalNetworkTrustedCIDRs = []string{
	"127.0.0.0/8",
	"10.0.0.0/8",
	"172.16.0.0/12",
	"192.168.0.0/16",
}

func DefaultConfig() *Config {
	return &Config{
		Server: ServerConfig{
			Host:            DefaultHost,
			Port:            DefaultPort,
			ReadTimeout:     30 * time.Second,
			WriteTimeout:    0, // No timeout for proxies
			ShutdownTimeout: 10 * time.Second,
			RequestLogging:  true,
			RequestLimits: ServerRequestLimits{
				MaxBodySize:   100 * 1024 * 1024,
				MaxHeaderSize: 1024 * 1024,
			},
			RateLimits: ServerRateLimits{
				GlobalRequestsPerMinute: 1000,
				PerIPRequestsPerMinute:  100,
				BurstSize:               50,
				HealthRequestsPerMinute: 1000,
				CleanupInterval:         5 * time.Minute,
				TrustProxyHeaders:       false,
				TrustedProxyCIDRs:       DefaultLocalNetworkTrustedCIDRs,
				TrustedProxyCIDRsParsed: nil, // Will be parsed later
			},
			// CORS is off by default; operators opt-in when browser clients need access.
			// ExposedHeaders is empty here — the middleware phase populates the X-Olla-* set.
			Cors: CorsConfig{
				Enabled:          false,
				AllowedOrigins:   []string{"*"},
				AllowedMethods:   []string{"GET", "POST", "OPTIONS"},
				AllowedHeaders:   []string{"*"},
				ExposedHeaders:   nil,
				AllowCredentials: false,
				MaxAge:           300,
			},
		},
		Proxy: ProxyConfig{
			Engine:       DefaultProxyEngine,
			LoadBalancer: DefaultLoadBalancer,
			Profile:      DefaultProxyProfile,
			// StreamBufferSize is deliberately left at zero here: each proxy
			// engine defaults it differently (Olla 64KiB, Sherpa 8KiB) via its
			// own zero-check further down the chain. Hardcoding a value here
			// would defeat that - see factory.go's raw (zero-preserving) copy.
			ConnectionTimeout: 60 * time.Second,
			ResponseTimeout:   15 * time.Minute,
			ReadTimeout:       10 * time.Minute,
			// Zero, not the old 3 and 500ms: both are deprecated and unused, and a
			// non-zero default would make "operator set it" undetectable for the
			// startup warning.
			Retry: RetryConfig{Enabled: true, NonIdempotent: true},
			StickySessions: StickySessionConfig{
				Enabled:         false,
				IdleTTLSeconds:  600,
				MaxSessions:     10000,
				KeySources:      []string{"session_header", "prefix_hash", "auth_header"},
				PrefixHashBytes: 512,
			},
		},
		Discovery: DiscoveryConfig{
			Type:            DefaultDiscoveryType,
			RefreshInterval: 30 * time.Second,
			Static: StaticDiscoveryConfig{
				Endpoints: []EndpointConfig{
					{
						URL:            "http://localhost:11434",
						Name:           "localhost",
						Type:           "ollama",
						Priority:       new(100),
						HealthCheckURL: "/health",
						ModelURL:       "/api/tags",
						CheckInterval:  5 * time.Second,
						CheckTimeout:   2 * time.Second,
					},
				},
			},
			ModelDiscovery: ModelDiscoveryConfig{
				Enabled:           true,
				Interval:          5 * time.Minute,
				Timeout:           30 * time.Second,
				ConcurrentWorkers: 5,
				RetryAttempts:     3,
				RetryBackoff:      1 * time.Second,
			},
		},
		ModelRegistry: ModelRegistryConfig{
			Type:          DefaultModelRegistryType,
			EnableUnifier: true,
			RoutingStrategy: ModelRoutingStrategy{
				Type: "strict", // default to strict for predictable behavior
				Options: ModelRoutingStrategyOptions{
					DiscoveryRefreshOnMiss: false,
					DiscoveryTimeout:       2 * time.Second,
					FallbackBehavior:       constants.FallbackBehaviorCompatibleOnly,
				},
			},
			Unification: UnificationConfig{
				// Mirror config.yaml so a no-config-file run prunes on the same cadence
				// as the shipped config. These are honoured by the unifier (via
				// CreateWithConfig), so the values genuinely take effect.
				StaleThreshold:  24 * time.Hour,
				CleanupInterval: 10 * time.Minute,
			},
		},
		Logging: LoggingConfig{
			Level:  "info",
			Format: "json",
			Output: "stdout",
		},
		Engineering: EngineeringConfig{
			ShowNerdStats: false,
		},
		Dashboard: DashboardConfig{
			Enabled: true,
			AccessPolicy: AccessPolicyConfig{
				AllowedCIDRs: []string{"127.0.0.0/8", "::1/128"},
				// "localhost" is a hostname, not an IP literal, so the
				// auto-accept for IP-literal Hosts does not cover it. DefaultHost
				// is itself "localhost", so a no-config-file startup (go install,
				// curl installer) serving on 0.0.0.0 must not 403 its own default.
				AllowedHosts: []string{"localhost"},
			},
			// Inert for now: the GateInternalAPI wrapping is not implemented yet.
			// The field ships now so a later change needs no config migration.
			GateInternalAPI: false,
		},
		Translators: TranslatorsConfig{
			Anthropic: AnthropicTranslatorConfig{
				Enabled:            true,
				PassthroughEnabled: true,
				MaxMessageSize:     10 << 20, // 10MB - Anthropic API limit,
				Inspector: InspectorConfig{
					Enabled:       false,
					OutputDir:     "logs/inspector/anthropic",
					SessionHeader: "X-Session-ID",
				},
			},
		},
	}
}

// Validate checks for dangerous zero/empty values that would cause panics or
// silent failures at runtime. It is called after all config sources (file, env
// overrides) have been applied, so the final merged state is what's checked.
func (c *Config) Validate() error {
	if c.Discovery.Type == "" {
		return errors.New("discovery.type must not be empty (e.g. \"static\")")
	}
	if c.Proxy.Engine == "" {
		return errors.New("proxy.engine must not be empty (e.g. \"sherpa\" or \"olla\")")
	}
	if c.Proxy.LoadBalancer == "" {
		return errors.New("proxy.load_balancer must not be empty (e.g. \"priority\")")
	}
	if c.Proxy.PriorityBusyThreshold < 0 {
		return fmt.Errorf("proxy.priority_busy_threshold must be >= 0, got %d", c.Proxy.PriorityBusyThreshold)
	}
	if c.Proxy.Retry.MaxAttempts < 0 {
		return fmt.Errorf("proxy.retry.max_attempts must be >= 0 (0 = every eligible endpoint once), got %d", c.Proxy.Retry.MaxAttempts)
	}
	if c.Server.Port <= 0 || c.Server.Port > 65535 {
		return fmt.Errorf("server.port must be between 1 and 65535, got %d", c.Server.Port)
	}

	if c.Discovery.ModelDiscovery.Enabled {
		md := c.Discovery.ModelDiscovery
		if md.Interval <= 0 {
			return errors.New("discovery.model_discovery.interval must be > 0 when model discovery is enabled (prevents ticker panic)")
		}
		if md.ConcurrentWorkers <= 0 {
			return errors.New("discovery.model_discovery.concurrent_workers must be > 0 when model discovery is enabled (prevents errgroup panic)")
		}
		if md.Timeout <= 0 {
			return errors.New("discovery.model_discovery.timeout must be > 0 when model discovery is enabled (prevents immediate context expiry)")
		}
		// Zero is valid (retry immediately); a negative value would only ever be a typo.
		if md.RetryBackoff < 0 {
			return errors.New("discovery.model_discovery.retry_backoff must be >= 0")
		}
	}

	// A burst size of zero throttles all traffic immediately — warn rather than
	// error since zero is technically valid in some rate-limiter implementations.
	if c.Server.RateLimits.BurstSize == 0 {
		log.Printf("WARNING: server.rate_limits.burst_size is 0 — all requests will be throttled immediately")
	}

	if err := c.Translators.Validate(); err != nil {
		return fmt.Errorf("translators config invalid: %w", err)
	}

	if err := c.Server.Cors.Validate(); err != nil {
		return fmt.Errorf("server.cors config invalid: %w", err)
	}

	if err := c.Dashboard.Validate(); err != nil {
		return err
	}

	return nil
}

func Load(flagConfigFile ...string) (*Config, error) {
	config := DefaultConfig()

	// Simple config file loading - check a few standard locations
	configPaths := []string{"config/config.local.yaml", "config/config.yaml", "config.yaml", "default.yaml"}

	// Priority: flag > environment variable > default paths
	if len(flagConfigFile) > 0 && flagConfigFile[0] != "" {
		configPaths = []string{flagConfigFile[0]}
	} else if configFile := os.Getenv("OLLA_CONFIG_FILE"); configFile != "" {
		configPaths = []string{configFile}
	}

	var configLoaded bool
	var configFilename string

	for _, path := range configPaths {
		if data, err := os.ReadFile(path); err == nil {
			if err := yaml.Unmarshal(data, config); err != nil {
				return nil, fmt.Errorf("failed to parse %s: %w", path, err)
			}
			configLoaded = true
			configFilename = path
			// Lax decoding is kept so old configs still load; the unknown keys
			// are surfaced to the operator instead of failing the load.
			config.UnknownKeys = FindUnknownKeys(data)
			// Cache any settings so we don't reparse etc
			ApplyConfigCaches(config)
			break
		}
	}

	if !configLoaded {
		if len(flagConfigFile) > 0 && flagConfigFile[0] != "" {
			return nil, fmt.Errorf("specified config file not found: %s", flagConfigFile[0])
		} else if configFile := os.Getenv("OLLA_CONFIG_FILE"); configFile != "" {
			return nil, fmt.Errorf("specified config file not found: %s", configFile)
		}
	}

	// Apply essential environment overrides only
	applyEnvOverrides(config)
	config.Filename = configFilename

	if err := config.Validate(); err != nil {
		return nil, fmt.Errorf("configuration validation failed: %w", err)
	}

	return config, nil
}

func ApplyConfigCaches(config *Config) {
	if val := config.Server.RateLimits.TrustedProxyCIDRs; len(val) > 0 {
		if trustedCIDRs, err := util.ParseTrustedCIDRs(val); err == nil {
			config.Server.RateLimits.TrustedProxyCIDRs = val
			config.Server.RateLimits.TrustedProxyCIDRsParsed = trustedCIDRs
		} else {
			config.Server.RateLimits.TrustedProxyCIDRsParsed = nil // fallback to empty if parsing fails
		}
	}

	CheckFallbackCIDRs(config)
}

func CheckFallbackCIDRs(config *Config) {
	if config.Server.RateLimits.TrustedProxyCIDRsParsed == nil {
		if localCIDRs, err := util.ParseTrustedCIDRs(DefaultLocalNetworkTrustedCIDRs); err == nil {
			config.Server.RateLimits.TrustedProxyCIDRs = DefaultLocalNetworkTrustedCIDRs
			config.Server.RateLimits.TrustedProxyCIDRsParsed = localCIDRs
		} else {
			slog.Error("BUGCHECK: Failed to parse trusted local proxy CIDRs, please file a bug report")
		}
	}
}

//nolint:gocognit // flat env parsing logic, intentionally verbose
func applyEnvOverrides(config *Config) {
	if val := os.Getenv("OLLA_SERVER_HOST"); val != "" {
		config.Server.Host = val
	}
	if val := os.Getenv("OLLA_SERVER_PORT"); val != "" {
		if port, err := strconv.Atoi(val); err == nil {
			config.Server.Port = port
		}
	}
	if val := os.Getenv("OLLA_SERVER_READ_TIMEOUT"); val != "" {
		if duration, err := time.ParseDuration(val); err == nil {
			config.Server.ReadTimeout = duration
		}
	}
	if val := os.Getenv("OLLA_SERVER_WRITE_TIMEOUT"); val != "" {
		if duration, err := time.ParseDuration(val); err == nil {
			config.Server.WriteTimeout = duration
		}
	}
	if val := os.Getenv("OLLA_SERVER_MAX_BODY_SIZE"); val != "" {
		if size, err := parseByteSize(val); err == nil {
			config.Server.RequestLimits.MaxBodySize = size
		}
	}
	if val := os.Getenv("OLLA_SERVER_MAX_HEADER_SIZE"); val != "" {
		if size, err := parseByteSize(val); err == nil {
			config.Server.RequestLimits.MaxHeaderSize = size
		}
	}

	if val := os.Getenv("OLLA_SERVER_GLOBAL_RATE_LIMIT"); val != "" {
		if limit, err := strconv.Atoi(val); err == nil {
			config.Server.RateLimits.GlobalRequestsPerMinute = limit
		}
	}
	if val := os.Getenv("OLLA_SERVER_PER_IP_RATE_LIMIT"); val != "" {
		if limit, err := strconv.Atoi(val); err == nil {
			config.Server.RateLimits.PerIPRequestsPerMinute = limit
		}
	}
	if val := os.Getenv("OLLA_SERVER_RATE_BURST_SIZE"); val != "" {
		if burst, err := strconv.Atoi(val); err == nil {
			config.Server.RateLimits.BurstSize = burst
		}
	}
	if val := os.Getenv("OLLA_SERVER_HEALTH_RATE_LIMIT"); val != "" {
		if limit, err := strconv.Atoi(val); err == nil {
			config.Server.RateLimits.HealthRequestsPerMinute = limit
		}
	}
	if val := os.Getenv("OLLA_SERVER_RATE_CLEANUP_INTERVAL"); val != "" {
		if interval, err := time.ParseDuration(val); err == nil {
			config.Server.RateLimits.CleanupInterval = interval
		}
	}
	if val := os.Getenv("OLLA_SERVER_TRUST_PROXY_HEADERS"); val != "" {
		if trust, err := strconv.ParseBool(val); err == nil {
			config.Server.RateLimits.TrustProxyHeaders = trust
		}
	}
	if val := os.Getenv("OLLA_SERVER_TRUSTED_PROXY_CIDRS"); val != "" {
		cidrs := strings.Split(val, ",")
		if trustedCIDRs, err := util.ParseTrustedCIDRs(cidrs); err == nil {
			config.Server.RateLimits.TrustedProxyCIDRs = cidrs
			config.Server.RateLimits.TrustedProxyCIDRsParsed = trustedCIDRs
		} else {
			CheckFallbackCIDRs(config)
		}
	}

	if val := os.Getenv("OLLA_PROXY_ENGINE"); val != "" {
		config.Proxy.Engine = val
	}
	if val := os.Getenv("OLLA_PROXY_RESPONSE_TIMEOUT"); val != "" {
		if duration, err := time.ParseDuration(val); err == nil {
			config.Proxy.ResponseTimeout = duration
		}
	}
	if val := os.Getenv("OLLA_PROXY_READ_TIMEOUT"); val != "" {
		if duration, err := time.ParseDuration(val); err == nil {
			config.Proxy.ReadTimeout = duration
		}
	}
	if val := os.Getenv("OLLA_PROXY_RESPONSE_HEADER_TIMEOUT"); val != "" {
		if duration, err := time.ParseDuration(val); err == nil {
			config.Proxy.ResponseHeaderTimeout = duration
		}
	}
	if val := os.Getenv("OLLA_PROXY_TLS_HANDSHAKE_TIMEOUT"); val != "" {
		if duration, err := time.ParseDuration(val); err == nil {
			config.Proxy.TLSHandshakeTimeout = duration
		}
	}
	if val := os.Getenv("OLLA_PROXY_CONNECTION_KEEP_ALIVE"); val != "" {
		if duration, err := time.ParseDuration(val); err == nil {
			config.Proxy.ConnectionKeepAlive = duration
		}
	}
	if val := os.Getenv("OLLA_SERVER_READ_HEADER_TIMEOUT"); val != "" {
		if duration, err := time.ParseDuration(val); err == nil {
			config.Server.ReadHeaderTimeout = duration
		}
	}
	if val := os.Getenv("OLLA_PROXY_LOAD_BALANCER"); val != "" {
		config.Proxy.LoadBalancer = val
	}
	if val := os.Getenv("OLLA_PROXY_PRIORITY_BUSY_THRESHOLD"); val != "" {
		if n, err := strconv.Atoi(val); err == nil {
			config.Proxy.PriorityBusyThreshold = n
		}
	}
	if val := os.Getenv("OLLA_PROXY_PROFILE"); val != "" {
		config.Proxy.Profile = val
	}
	if val := os.Getenv("OLLA_PROXY_STICKY_SESSIONS_ENABLED"); val != "" {
		if enabled, err := strconv.ParseBool(val); err == nil {
			config.Proxy.StickySessions.Enabled = enabled
		}
	}
	if val := os.Getenv("OLLA_PROXY_RETRY_ENABLED"); val != "" {
		if enabled, err := strconv.ParseBool(val); err == nil {
			config.Proxy.Retry.Enabled = enabled
		}
	}
	if val := os.Getenv("OLLA_PROXY_RETRY_MAX_ATTEMPTS"); val != "" {
		if n, err := strconv.Atoi(val); err == nil {
			config.Proxy.Retry.MaxAttempts = n
		}
	}
	if val := os.Getenv("OLLA_PROXY_RETRY_NON_IDEMPOTENT"); val != "" {
		if allowed, err := strconv.ParseBool(val); err == nil {
			config.Proxy.Retry.NonIdempotent = allowed
		}
	}
	if val := os.Getenv("OLLA_LOGGING_LEVEL"); val != "" {
		config.Logging.Level = val
	}
	if val := os.Getenv("OLLA_LOGGING_FORMAT"); val != "" {
		config.Logging.Format = val
	}

	if val := os.Getenv("OLLA_SHOW_NERD_STATS"); val != "" {
		if enabled, err := strconv.ParseBool(val); err == nil {
			config.Engineering.ShowNerdStats = enabled
		}
	}
	if val := os.Getenv("OLLA_MODEL_REGISTRY_TYPE"); val != "" {
		config.ModelRegistry.Type = val
	}

	// OLLA_MODEL_UNIFIER_ENABLED controls EnableUnifier, the real toggle. It
	// used to also write into the now-deleted (dead) Unification.Enabled field.
	if val := os.Getenv("OLLA_MODEL_UNIFIER_ENABLED"); val != "" {
		if enabled, err := strconv.ParseBool(val); err == nil {
			config.ModelRegistry.EnableUnifier = enabled
		}
	}

	// config for request size limits + streaming
	if val := os.Getenv("OLLA_TRANSLATORS_ANTHROPIC_ENABLED"); val != "" {
		if enabled, err := strconv.ParseBool(val); err == nil {
			config.Translators.Anthropic.Enabled = enabled
		}
	}
	if val := os.Getenv("OLLA_TRANSLATORS_ANTHROPIC_MAX_MESSAGE_SIZE"); val != "" {
		if size, err := strconv.ParseInt(val, 10, 64); err == nil {
			config.Translators.Anthropic.MaxMessageSize = size
		}
	}
	if val := os.Getenv("OLLA_TRANSLATORS_ANTHROPIC_PASSTHROUGH_ENABLED"); val != "" {
		if enabled, err := strconv.ParseBool(val); err == nil {
			config.Translators.Anthropic.PassthroughEnabled = enabled
		}
	}

	// CORS overrides — only relevant for browser-based clients; no-op for everything else.
	if val := os.Getenv("OLLA_SERVER_CORS_ENABLED"); val != "" {
		if enabled, err := strconv.ParseBool(val); err == nil {
			config.Server.Cors.Enabled = enabled
		}
	}
	if val := os.Getenv("OLLA_SERVER_CORS_ALLOWED_ORIGINS"); val != "" {
		config.Server.Cors.AllowedOrigins = strings.Split(val, ",")
	}
	if val := os.Getenv("OLLA_SERVER_CORS_ALLOWED_METHODS"); val != "" {
		config.Server.Cors.AllowedMethods = strings.Split(val, ",")
	}
	if val := os.Getenv("OLLA_SERVER_CORS_ALLOWED_HEADERS"); val != "" {
		config.Server.Cors.AllowedHeaders = strings.Split(val, ",")
	}
	if val := os.Getenv("OLLA_SERVER_CORS_EXPOSED_HEADERS"); val != "" {
		config.Server.Cors.ExposedHeaders = strings.Split(val, ",")
	}
	if val := os.Getenv("OLLA_SERVER_CORS_ALLOW_CREDENTIALS"); val != "" {
		if allow, err := strconv.ParseBool(val); err == nil {
			config.Server.Cors.AllowCredentials = allow
		}
	}
	if val := os.Getenv("OLLA_SERVER_CORS_MAX_AGE"); val != "" {
		if age, err := strconv.Atoi(val); err == nil {
			config.Server.Cors.MaxAge = age
		}
	}
}

// parseByteSize parses human-readable byte sizes like "100MB", "1GB"
// Uses binary units (1KB = 1024 bytes) for consistency with memory/storage
func parseByteSize(s string) (int64, error) {
	if s == "" {
		return 0, errors.New("empty byte size")
	}

	s = strings.TrimSpace(s)

	size, err := units.RAMInBytes(s)
	if err != nil {
		return 0, fmt.Errorf("invalid byte size format: %s", s)
	}

	return size, nil
}
