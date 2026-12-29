package services

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/thushan/olla/internal/adapter/discovery"
	"github.com/thushan/olla/internal/adapter/factory"
	"github.com/thushan/olla/internal/adapter/health"
	"github.com/thushan/olla/internal/adapter/registry"
	"github.com/thushan/olla/internal/adapter/registry/profile"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
	"github.com/thushan/olla/internal/logger"
)

// DiscoveryService orchestrates endpoint discovery, health monitoring, and model
// cataloguing. It runs initial health checks during startup to ensure endpoints
// are validated before the proxy accepts traffic, preventing "no healthy endpoints"
// errors during the critical startup phase.
type DiscoveryService struct {
	config         *config.DiscoveryConfig
	registryConfig *config.ModelRegistryConfig
	healthChecker  *health.HTTPHealthChecker
	statsCollector ports.StatsCollector
	statsService   *StatsService
	logger         logger.StyledLogger
	modelDiscovery *discovery.ModelDiscoveryService
	registry       domain.ModelRegistry
	endpointRepo   domain.EndpointRepository
	// purgeDeadFn, when set, is called with the current routable endpoint list
	// whenever a backend transitions to unhealthy. Wired by the proxy layer so sticky
	// session entries for dead backends are evicted promptly rather than waiting for TTL.
	// Stored atomically because SetPurgeDeadEndpointsFn is called from the main goroutine
	// while the health-check goroutine may concurrently invoke the callback.
	purgeDeadFn  atomic.Pointer[func([]*domain.Endpoint)]
	stopCh       chan struct{}
	refreshGroup singleflight.Group
	stopOnce     sync.Once
}

// unificationWaiter is implemented by registries that unify newly registered
// models asynchronously and expose a barrier for read-your-writes callers.
type unificationWaiter interface {
	WaitForUnification()
}

// NewDiscoveryService creates a new discovery service
func NewDiscoveryService(
	config *config.DiscoveryConfig,
	registryConfig *config.ModelRegistryConfig,
	statsCollector ports.StatsCollector,
	logger logger.StyledLogger,
) *DiscoveryService {
	return &DiscoveryService{
		config:         config,
		registryConfig: registryConfig,
		statsCollector: statsCollector,
		logger:         logger,
		stopCh:         make(chan struct{}),
	}
}

// Name returns the service name
func (s *DiscoveryService) Name() string {
	return "discovery"
}

// Start initialises discovery components
func (s *DiscoveryService) Start(ctx context.Context) error {
	s.logger.Info("Initialising discovery service")

	if s.statsService != nil {
		collector, err := s.statsService.GetCollector()
		if err != nil {
			return fmt.Errorf("failed to get stats collector: %w", err)
		}
		s.statsCollector = collector
	}

	// Create model registry using factory with configuration
	if s.registryConfig == nil {
		// Fallback to default if no config provided
		s.registry = registry.NewMemoryModelRegistry(s.logger)
	} else {
		registryConfig := registry.RegistryConfig{
			// Discovery must be wired into the registry so the discovery routing
			// strategy can refresh models on a miss instead of dereferencing nil.
			Discovery:       s,
			Type:            s.registryConfig.Type,
			EnableUnifier:   s.registryConfig.EnableUnifier,
			UnificationConf: &s.registryConfig.Unification,
			// Routing strategy must be forwarded so the configured type (strict,
			// optimistic, discovery) takes effect. Without this, registries fall
			// back to strict regardless of what the operator configured.
			RoutingStrategy: &s.registryConfig.RoutingStrategy,
		}
		var err error
		s.registry, err = registry.NewModelRegistry(registryConfig, s.logger)
		if err != nil {
			return fmt.Errorf("failed to create model registry: %w", err)
		}
	}

	switch s.config.Type {
	case "static":
		staticRepo := discovery.NewStaticEndpointRepository()
		staticRepo.SetLogger(s.logger)
		if err := staticRepo.LoadFromConfig(ctx, s.config.Static.Endpoints); err != nil {
			return fmt.Errorf("failed to load endpoints from config: %w", err)
		}
		s.endpointRepo = staticRepo
	default:
		return fmt.Errorf("unsupported discovery type: %s", s.config.Type)
	}

	s.healthChecker = health.NewHTTPHealthCheckerWithDefaults(s.endpointRepo, s.logger)

	// Purge sticky session entries for any backend that goes offline. The purgeFn is
	// nil when sticky sessions are disabled, making this callback a cheap no-op then.
	s.healthChecker.SetUnhealthyCallback(health.UnhealthyCallbackFunc(func(ctx context.Context, _ *domain.Endpoint) {
		fn := s.purgeDeadFn.Load()
		if fn == nil {
			return
		}
		routable, err := s.endpointRepo.GetRoutable(ctx)
		if err != nil {
			s.logger.Warn("Failed to fetch routable endpoints for sticky session purge", "error", err)
			return
		}
		(*fn)(routable)
	}))

	if err := s.healthChecker.StartChecking(ctx); err != nil {
		return fmt.Errorf("failed to start health checker: %w", err)
	}

	// Critical: Run initial health check to validate endpoints immediately.
	// This prevents the proxy from starting with no healthy endpoints.
	if err := s.healthChecker.RunHealthCheck(ctx, true); err != nil {
		s.logger.Warn("Failed to force initial health check", "error", err)
	}

	endpoints, err := s.endpointRepo.GetAll(ctx)
	if err != nil {
		return fmt.Errorf("failed to get endpoints: %w", err)
	}

	for _, endpoint := range endpoints {
		s.logger.Info("Endpoint registered",
			"name", endpoint.Name,
			"url", endpoint.URLString,
			"priority", endpoint.Priority)
	}

	if s.config.ModelDiscovery.Enabled {
		httpClient := newDiscoveryHTTPClient(s.config.ModelDiscovery.Timeout)
		profileFactory, err := profile.NewFactoryWithDefaults()
		if err != nil {
			return fmt.Errorf("failed to create profile factory: %w", err)
		}
		client := discovery.NewHTTPModelDiscoveryClient(profileFactory, s.logger, httpClient)
		discoveryConfig := discovery.DiscoveryConfig{
			Interval:          s.config.ModelDiscovery.Interval,
			Timeout:           s.config.ModelDiscovery.Timeout,
			ConcurrentWorkers: s.config.ModelDiscovery.ConcurrentWorkers,
			RetryAttempts:     s.config.ModelDiscovery.RetryAttempts,
			RetryBackoff:      s.config.ModelDiscovery.RetryBackoff,
		}
		s.modelDiscovery = discovery.NewModelDiscoveryService(client, s.endpointRepo, s.registry, discoveryConfig, s.logger)

		// Set up recovery callback to trigger model discovery when endpoints recover
		s.healthChecker.SetRecoveryCallback(health.RecoveryCallbackFunc(func(ctx context.Context, endpoint *domain.Endpoint) error {
			s.logger.Info("Triggering model discovery for recovered endpoint",
				"endpoint", endpoint.Name,
				"url", endpoint.GetURLString())

			// Discover models for the recovered endpoint
			if err := s.modelDiscovery.DiscoverEndpoint(ctx, endpoint); err != nil {
				s.logger.Warn("Failed to discover models for recovered endpoint",
					"endpoint", endpoint.Name,
					"error", err)
				return err
			}

			s.logger.Info("Successfully refreshed models for recovered endpoint",
				"endpoint", endpoint.Name)
			return nil
		}))

		if err := s.modelDiscovery.Start(ctx); err != nil {
			return fmt.Errorf("failed to start model discovery: %w", err)
		}

		// Run initial model discovery to populate the catalogue immediately
		if err := s.modelDiscovery.DiscoverAll(ctx); err != nil {
			s.logger.Warn("Initial model discovery failed", "error", err)
		}
	}

	s.logger.Info("Discovery service initialised",
		"type", s.config.Type,
		"endpoints", len(endpoints))

	return nil
}

// Stop gracefully shuts down discovery components
func (s *DiscoveryService) Stop(ctx context.Context) error {
	s.logger.Info(" Stopping discovery service")

	defer func() {
		s.logger.ResetLine()
		s.logger.InfoWithStatus("Stopping discovery service", "OK")
	}()
	if s.stopCh != nil {
		s.stopOnce.Do(func() {
			close(s.stopCh)
		})
	}
	if s.healthChecker != nil {
		if err := s.healthChecker.StopChecking(ctx); err != nil {
			s.logger.Warn("  Failed to stop health checker", "error", err)
		}
	}

	if s.modelDiscovery != nil {
		if err := s.modelDiscovery.Stop(ctx); err != nil {
			s.logger.Warn("  Failed to stop model discovery", "error", err)
		}
	}
	return nil
}

// Dependencies returns service dependencies
func (s *DiscoveryService) Dependencies() []string {
	return []string{"stats"}
}

// GetRegistry returns the model registry
func (s *DiscoveryService) GetRegistry() (domain.ModelRegistry, error) {
	if s.registry == nil {
		return nil, errors.New("model registry not initialised")
	}
	return s.registry, nil
}

// GetEndpointRepository returns the endpoint repository
func (s *DiscoveryService) GetEndpointRepository() (domain.EndpointRepository, error) {
	if s.endpointRepo == nil {
		return nil, errors.New("endpoint repository not initialised")
	}
	return s.endpointRepo, nil
}

// GetHealthChecker returns the health checker
func (s *DiscoveryService) GetHealthChecker() (*health.HTTPHealthChecker, error) {
	if s.healthChecker == nil {
		return nil, errors.New("health checker not initialised")
	}
	return s.healthChecker, nil
}

// GetDiscoveryService returns itself as a ports.DiscoveryService
func (s *DiscoveryService) GetDiscoveryService() (ports.DiscoveryService, error) {
	if s.registry == nil || s.endpointRepo == nil {
		return nil, errors.New("discovery service not fully initialised")
	}
	return s, nil
}

// GetHealthyEndpoints implements ports.DiscoveryService
func (s *DiscoveryService) GetHealthyEndpoints(ctx context.Context) ([]*domain.Endpoint, error) {
	if s.endpointRepo == nil {
		return nil, errors.New("endpoint repository not initialized")
	}
	return s.endpointRepo.GetHealthy(ctx)
}

// GetEndpoints implements ports.DiscoveryService
func (s *DiscoveryService) GetEndpoints(ctx context.Context) ([]*domain.Endpoint, error) {
	if s.endpointRepo == nil {
		return nil, errors.New("endpoint repository not initialized")
	}
	return s.endpointRepo.GetAll(ctx)
}

// RefreshEndpoints implements ports.DiscoveryService by triggering an on-demand
// model discovery pass across healthy endpoints. Concurrent misses coalesce through
// singleflight so a burst of requests for an unknown model does not stampede backends.
func (s *DiscoveryService) RefreshEndpoints(ctx context.Context) error {
	if s.modelDiscovery == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	timeout := s.refreshTimeout(ctx)
	stopCh := s.stopCh

	ch := s.refreshGroup.DoChan("models", func() (any, error) {
		runCtx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()

		if stopCh != nil {
			done := make(chan struct{})
			defer close(done)
			go func() {
				select {
				case <-stopCh:
					cancel()
				case <-done:
				}
			}()
		}

		err := s.modelDiscovery.DiscoverAll(runCtx)
		// Wait for asynchronous model unification to publish newly discovered
		// models before callers immediately re-query the registry.
		if waiter, ok := s.registry.(unificationWaiter); ok {
			waiter.WaitForUnification()
		}
		return nil, err
	})

	select {
	case res := <-ch:
		return res.Err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *DiscoveryService) refreshTimeout(ctx context.Context) time.Duration {
	perEndpoint := discovery.DefaultTimeout
	if s.config != nil && s.config.ModelDiscovery.Timeout > 0 {
		perEndpoint = s.config.ModelDiscovery.Timeout
	} else if deadline, ok := ctx.Deadline(); ok {
		if remaining := time.Until(deadline); remaining > 0 {
			return remaining
		}
	}

	// Each endpoint's fetchModelsWithRetry call already bounds all attempts and
	// backoffs to perEndpoint. Scale the overall pass budget by the number of
	// concurrent worker waves so slow endpoints in earlier waves cannot expire
	// the pass before queued endpoints are reached.
	waves := s.refreshWaveCount(ctx)
	if waves <= 1 {
		return perEndpoint
	}
	if perEndpoint > math.MaxInt64/time.Duration(waves) {
		return math.MaxInt64
	}
	return perEndpoint * time.Duration(waves)
}

func (s *DiscoveryService) refreshWaveCount(ctx context.Context) int {
	endpointCount := 0
	if s.endpointRepo != nil {
		if healthy, err := s.endpointRepo.GetHealthy(ctx); err == nil {
			endpointCount = len(healthy)
		}
	}
	if endpointCount == 0 && s.config != nil {
		endpointCount = len(s.config.Static.Endpoints)
	}
	if endpointCount <= 1 {
		return 1
	}

	workers := 1
	if s.config != nil && s.config.ModelDiscovery.ConcurrentWorkers > 0 {
		workers = s.config.ModelDiscovery.ConcurrentWorkers
	}
	return (endpointCount + workers - 1) / workers
}

// SetStatsService sets the stats service dependency
func (s *DiscoveryService) SetStatsService(statsService *StatsService) {
	s.statsService = statsService
}

// SetPurgeDeadEndpointsFn registers a function to call with the current routable
// endpoint list whenever a backend transitions to unhealthy. Used by the proxy layer
// to evict sticky session entries for dead backends without waiting for TTL expiry.
func (s *DiscoveryService) SetPurgeDeadEndpointsFn(fn func([]*domain.Endpoint)) {
	s.purgeDeadFn.Store(&fn)
}

// UpdateEndpointStatus updates the status of an endpoint in the repository
func (s *DiscoveryService) UpdateEndpointStatus(ctx context.Context, endpoint *domain.Endpoint) error {
	if s.endpointRepo == nil {
		return errors.New("endpoint repository not initialized")
	}
	return s.endpointRepo.UpdateEndpoint(ctx, endpoint)
}

// newDiscoveryHTTPClient builds the client model discovery uses. Discovery sends
// the endpoint's auth and custom headers, so it must not route through an
// environment proxy or follow a redirect to another host; both come from the
// shared backend constructor. Timeout is the configured per-request budget.
func newDiscoveryHTTPClient(timeout time.Duration) *http.Client {
	return factory.NewBackendHTTPClient(factory.BackendClientOptions{
		Timeout:             timeout,
		MaxIdleConns:        discovery.DefaultMaxIdleConnections,
		MaxIdleConnsPerHost: discovery.DefaultMaxIdleConnectionsPerHost,
		IdleConnTimeout:     discovery.DefaultIdleConnTimeout,
		TLSHandshakeTimeout: 10 * time.Second,
	})
}
