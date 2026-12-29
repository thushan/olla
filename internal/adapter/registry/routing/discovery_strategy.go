package routing

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
	"github.com/thushan/olla/internal/logger"
)

// DiscoveryStrategy refreshes model discovery before deciding
type DiscoveryStrategy struct {
	discovery      ports.DiscoveryService
	logger         logger.StyledLogger
	modelLookup    func(ctx context.Context, modelName string) ([]string, error)
	strictFallback *StrictStrategy // use strict strategy after discovery
	options        config.ModelRoutingStrategyOptions
}

// NewDiscoveryStrategy creates a new discovery routing strategy
func NewDiscoveryStrategy(discovery ports.DiscoveryService, options config.ModelRoutingStrategyOptions, logger logger.StyledLogger) *DiscoveryStrategy {
	return &DiscoveryStrategy{
		discovery:      discovery,
		options:        options,
		logger:         logger,
		strictFallback: NewStrictStrategy(logger),
	}
}

// SetModelLookup wires a registry lookup callback so GetRoutableEndpoints can
// re-check which endpoints serve a model after triggering a discovery refresh.
func (s *DiscoveryStrategy) SetModelLookup(fn func(ctx context.Context, modelName string) ([]string, error)) {
	s.modelLookup = fn
}

// Name returns the strategy name
func (s *DiscoveryStrategy) Name() string {
	return StrategyDiscovery
}

// GetRoutableEndpoints refreshes discovery then routes based on updated model information
func (s *DiscoveryStrategy) GetRoutableEndpoints(
	ctx context.Context,
	modelName string,
	healthyEndpoints []*domain.Endpoint,
	modelEndpoints []string,
) ([]*domain.Endpoint, *domain.ModelRoutingDecision, error) {
	// first check if we already have healthy endpoints with the model
	currentlyRoutable := matchModelEndpoints(healthyEndpoints, modelEndpoints)

	// if we already have routable endpoints, use them
	if len(currentlyRoutable) > 0 {
		s.logger.Debug("Discovery strategy found existing endpoints with model",
			"model", modelName,
			"routable", len(currentlyRoutable))

		return currentlyRoutable, ports.NewRoutingDecision(
			s.Name(),
			ports.RoutingActionRouted,
			constants.RoutingReasonModelFoundNoRefresh,
		), nil
	}

	// no healthy endpoints have the model - trigger discovery refresh if configured
	if !s.options.DiscoveryRefreshOnMiss {
		s.logger.Debug("Discovery refresh disabled, rejecting request",
			"model", modelName)

		return nil, ports.NewRoutingDecision(
				s.Name(),
				ports.RoutingActionRejected,
				constants.RoutingReasonModelUnavailableNoRefresh,
			), domain.NewModelRoutingError(
				modelName,
				s.Name(),
				"rejected",
				len(healthyEndpoints),
				modelEndpoints,
				fmt.Errorf("model %s not available and discovery refresh disabled", modelName),
			)
	}

	if s.discovery == nil {
		s.logger.Warn("Discovery service not configured, cannot refresh endpoints",
			"model", modelName)
		return s.handleDiscoveryFailure(modelName, healthyEndpoints, modelEndpoints, errors.New("discovery service not configured"))
	}

	discoveryTimeout := s.options.DiscoveryTimeout
	// Guard against a zero timeout from user config overrides - context.WithTimeout(ctx, 0) expires immediately.
	if discoveryTimeout <= 0 {
		s.logger.Warn("DiscoveryTimeout is zero or negative, defaulting to 2 seconds", "configured", discoveryTimeout)
		discoveryTimeout = 2 * time.Second
	}

	s.logger.Info("Triggering discovery refresh for model",
		"model", modelName,
		"timeout", discoveryTimeout)

	// create timeout context for discovery
	discoveryCtx, cancel := context.WithTimeout(ctx, discoveryTimeout)
	defer cancel()

	// trigger discovery refresh
	startTime := time.Now()
	if refreshErr := s.discovery.RefreshEndpoints(discoveryCtx); refreshErr != nil {
		s.logger.Warn("Discovery refresh failed",
			"model", modelName,
			"error", refreshErr,
			"duration", time.Since(startTime))

		// A partial refresh (e.g. one peer errored while another succeeded) may have
		// already registered the requested model on a healthy candidate endpoint.
		if routable, decision, ok := s.tryPartialRefreshRecovery(ctx, modelName, healthyEndpoints); ok {
			return routable, decision, nil
		}

		return s.handleDiscoveryFailure(modelName, healthyEndpoints, modelEndpoints, refreshErr)
	}

	s.logger.Debug("Discovery refresh completed",
		"model", modelName,
		"duration", time.Since(startTime))

	// get updated endpoints after discovery
	updatedHealthy, err := s.discovery.GetHealthyEndpoints(ctx)
	if err != nil {
		s.logger.Error("Failed to get endpoints after discovery",
			"model", modelName,
			"error", err)

		if routable, decision, ok := s.lookupRoutableAfterRefresh(ctx, modelName, healthyEndpoints); ok {
			return routable, decision, nil
		}

		return s.handleDiscoveryLookupError(modelName, healthyEndpoints, modelEndpoints, err)
	}

	// Preserve any platform or provider filtering already applied to healthyEndpoints
	// so a discovery refresh never widens a provider-scoped route to other backend types.
	candidates := scopeToCandidates(updatedHealthy, healthyEndpoints)

	if len(candidates) == 0 {
		return nil, ports.NewRoutingDecision(
				s.Name(),
				ports.RoutingActionRejected,
				constants.RoutingReasonNoHealthyAfterDiscovery,
			), domain.NewModelRoutingError(
				modelName,
				s.Name(),
				"rejected",
				0,
				modelEndpoints,
				errors.New("no healthy endpoints after discovery refresh"),
			)
	}

	// Re-query the registry now that discovery has updated the catalogue.
	if refreshed, ok := s.refreshModelEndpoints(ctx, modelName); ok {
		modelEndpoints = refreshed
		if routable := matchModelEndpoints(candidates, refreshed); len(routable) > 0 {
			s.logger.Debug("Discovery refresh found endpoints with model",
				"model", modelName,
				"routable", len(routable))
			return routable, ports.NewRoutingDecision(
				s.Name(),
				ports.RoutingActionRouted,
				constants.RoutingReasonModelFound,
			), nil
		}
	}

	s.logger.Info("Discovery refresh completed, model not found on healthy candidates",
		"model", modelName,
		"updated_healthy", len(candidates),
		"original_healthy", len(healthyEndpoints))

	return s.applyPostDiscoveryFallback(modelName, candidates, modelEndpoints)
}

func (s *DiscoveryStrategy) tryPartialRefreshRecovery(
	ctx context.Context,
	modelName string,
	healthyEndpoints []*domain.Endpoint,
) ([]*domain.Endpoint, *domain.ModelRoutingDecision, bool) {
	if ctx.Err() != nil || s.modelLookup == nil {
		return nil, nil, false
	}
	candidates := healthyEndpoints
	if updatedHealthy, err := s.discovery.GetHealthyEndpoints(ctx); err == nil {
		candidates = scopeToCandidates(updatedHealthy, healthyEndpoints)
	}
	return s.lookupRoutableAfterRefresh(ctx, modelName, candidates)
}

func (s *DiscoveryStrategy) lookupRoutableAfterRefresh(
	ctx context.Context,
	modelName string,
	candidates []*domain.Endpoint,
) ([]*domain.Endpoint, *domain.ModelRoutingDecision, bool) {
	refreshed, ok := s.refreshModelEndpoints(ctx, modelName)
	if !ok {
		return nil, nil, false
	}
	routable := matchModelEndpoints(candidates, refreshed)
	if len(routable) == 0 {
		return nil, nil, false
	}
	s.logger.Debug("Discovery refresh found endpoints with model",
		"model", modelName,
		"routable", len(routable))
	return routable, ports.NewRoutingDecision(
		s.Name(),
		ports.RoutingActionRouted,
		constants.RoutingReasonModelFound,
	), true
}

func (s *DiscoveryStrategy) refreshModelEndpoints(ctx context.Context, modelName string) ([]string, bool) {
	if s.modelLookup == nil {
		return nil, false
	}
	refreshed, err := s.modelLookup(ctx, modelName)
	if err != nil {
		s.logger.Warn("Failed to re-check model endpoints after discovery refresh",
			"model", modelName,
			"error", err)
		return nil, false
	}
	return refreshed, true
}

func (s *DiscoveryStrategy) applyPostDiscoveryFallback(
	modelName string,
	candidates []*domain.Endpoint,
	modelEndpoints []string,
) ([]*domain.Endpoint, *domain.ModelRoutingDecision, error) {
	// After discovery, we still don't have the model on any healthy endpoints
	// Apply fallback behaviour
	switch s.options.FallbackBehavior {
	case constants.FallbackBehaviorNone, constants.FallbackBehaviorCompatibleOnly:
		// For compatible_only and none, reject if model not found
		return nil, ports.NewRoutingDecision(
				s.Name(),
				ports.RoutingActionRejected,
				constants.RoutingReasonModelUnavailableAfterDiscovery,
			), domain.NewModelRoutingError(
				modelName,
				s.Name(),
				"rejected",
				len(candidates),
				modelEndpoints,
				fmt.Errorf("model %s not found after discovery refresh", modelName),
			)
	default:
		// "all" - return candidate healthy endpoints as fallback
		return candidates, ports.NewRoutingDecision(
			s.Name(),
			ports.RoutingActionFallback,
			constants.RoutingReasonAllHealthyAfterDiscovery,
		), nil
	}
}

func (s *DiscoveryStrategy) handleDiscoveryFailure(
	modelName string,
	healthyEndpoints []*domain.Endpoint,
	modelEndpoints []string,
	err error,
) ([]*domain.Endpoint, *domain.ModelRoutingDecision, error) {
	switch s.options.FallbackBehavior {
	case constants.FallbackBehaviorNone:
		return nil, ports.NewRoutingDecision(
				s.Name(),
				ports.RoutingActionRejected,
				constants.RoutingReasonDiscoveryFailedNoFallback,
			), domain.NewModelRoutingError(
				modelName,
				s.Name(),
				"rejected",
				len(healthyEndpoints),
				modelEndpoints,
				fmt.Errorf("discovery refresh failed: %w", err),
			)
	case constants.FallbackBehaviorCompatibleOnly:
		// For compatible_only on discovery failure, we can't determine compatibility
		// because discovery failed, so we reject the request
		return nil, ports.NewRoutingDecision(
				s.Name(),
				ports.RoutingActionRejected,
				constants.RoutingReasonDiscoveryFailedCompatibleOnly,
			), domain.NewModelRoutingError(
				modelName,
				s.Name(),
				"rejected",
				len(healthyEndpoints),
				modelEndpoints,
				fmt.Errorf("discovery refresh failed and compatible_only prevents fallback: %w", err),
			)
	default:
		// "all" or any other value - return all healthy on discovery failure
		return healthyEndpoints, ports.NewRoutingDecision(
			s.Name(),
			ports.RoutingActionFallback,
			constants.RoutingReasonDiscoveryFailedAllFallback,
		), nil
	}
}

func (s *DiscoveryStrategy) handleDiscoveryLookupError(
	modelName string,
	healthyEndpoints []*domain.Endpoint,
	modelEndpoints []string,
	err error,
) ([]*domain.Endpoint, *domain.ModelRoutingDecision, error) {
	switch s.options.FallbackBehavior {
	case constants.FallbackBehaviorNone, constants.FallbackBehaviorCompatibleOnly:
		return nil, ports.NewRoutingDecision(
				s.Name(),
				ports.RoutingActionRejected,
				constants.RoutingReasonDiscoveryError,
			), domain.NewModelRoutingError(
				modelName,
				s.Name(),
				"rejected",
				len(healthyEndpoints),
				modelEndpoints,
				fmt.Errorf("failed to get healthy endpoints after discovery: %w", err),
			)
	default:
		return healthyEndpoints, ports.NewRoutingDecision(
			s.Name(),
			ports.RoutingActionFallback,
			constants.RoutingReasonDiscoveryErrorFallback,
		), nil
	}
}

func matchModelEndpoints(endpoints []*domain.Endpoint, modelEndpoints []string) []*domain.Endpoint {
	if len(endpoints) == 0 || len(modelEndpoints) == 0 {
		return nil
	}
	modelEndpointMap := make(map[string]struct{}, len(modelEndpoints))
	for _, u := range modelEndpoints {
		modelEndpointMap[u] = struct{}{}
	}
	var matched []*domain.Endpoint
	for _, endpoint := range endpoints {
		if _, ok := modelEndpointMap[endpoint.URLString]; ok {
			matched = append(matched, endpoint)
		}
	}
	return matched
}

// scopeToCandidates intersects updatedHealthy with the caller-supplied candidates
// when candidates is non-empty, preserving earlier platform/provider filtering while
// dropping endpoints that became unhealthy during refresh.
func scopeToCandidates(updatedHealthy, candidates []*domain.Endpoint) []*domain.Endpoint {
	if len(candidates) == 0 {
		return updatedHealthy
	}
	allowed := make(map[string]struct{}, len(candidates))
	for _, ep := range candidates {
		allowed[ep.URLString] = struct{}{}
	}
	scoped := make([]*domain.Endpoint, 0, min(len(updatedHealthy), len(candidates)))
	for _, ep := range updatedHealthy {
		if _, ok := allowed[ep.URLString]; ok {
			scoped = append(scoped, ep)
		}
	}
	return scoped
}
