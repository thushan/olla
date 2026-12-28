package routing

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
)

type stubDiscoveryService struct {
	healthyEndpoints []*domain.Endpoint
	healthyErr       error
	refreshFn        func(ctx context.Context) error
	refreshCalls     int
}

func (s *stubDiscoveryService) GetEndpoints(_ context.Context) ([]*domain.Endpoint, error) {
	return s.healthyEndpoints, nil
}

func (s *stubDiscoveryService) GetHealthyEndpoints(_ context.Context) ([]*domain.Endpoint, error) {
	if s.healthyErr != nil {
		return nil, s.healthyErr
	}
	return s.healthyEndpoints, nil
}

func (s *stubDiscoveryService) RefreshEndpoints(ctx context.Context) error {
	s.refreshCalls++
	if s.refreshFn != nil {
		return s.refreshFn(ctx)
	}
	return nil
}

func (s *stubDiscoveryService) UpdateEndpointStatus(_ context.Context, _ *domain.Endpoint) error {
	return nil
}

func TestDiscoveryStrategy_NilDiscoveryDoesNotPanic(t *testing.T) {
	ctx := t.Context()
	log := createTestLogger()

	healthy := []*domain.Endpoint{
		{Name: "ollama-1", URLString: "http://ollama-1:11434", Status: domain.StatusHealthy},
		{Name: "ollama-2", URLString: "http://ollama-2:11434", Status: domain.StatusHealthy},
	}

	cases := []struct {
		name           string
		fallback       string
		wantAction     string
		wantReason     string
		wantErr        bool
		wantEndpointsN int
	}{
		{
			name:           "none rejects without panic",
			fallback:       constants.FallbackBehaviorNone,
			wantAction:     ports.RoutingActionRejected,
			wantReason:     constants.RoutingReasonDiscoveryFailedNoFallback,
			wantErr:        true,
			wantEndpointsN: 0,
		},
		{
			name:           "compatible_only rejects without panic",
			fallback:       constants.FallbackBehaviorCompatibleOnly,
			wantAction:     ports.RoutingActionRejected,
			wantReason:     constants.RoutingReasonDiscoveryFailedCompatibleOnly,
			wantErr:        true,
			wantEndpointsN: 0,
		},
		{
			name:           "all falls back to healthy endpoints without panic",
			fallback:       constants.FallbackBehaviorAll,
			wantAction:     ports.RoutingActionFallback,
			wantReason:     constants.RoutingReasonDiscoveryFailedAllFallback,
			wantErr:        false,
			wantEndpointsN: len(healthy),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			strategy := NewDiscoveryStrategy(nil, config.ModelRoutingStrategyOptions{
				FallbackBehavior:       tc.fallback,
				DiscoveryRefreshOnMiss: true,
				DiscoveryTimeout:       time.Second,
			}, log)

			var (
				got      []*domain.Endpoint
				decision *domain.ModelRoutingDecision
				err      error
			)
			require.NotPanics(t, func() {
				got, decision, err = strategy.GetRoutableEndpoints(ctx, "qwen3:0.6b", healthy, nil)
			})

			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.NotNil(t, decision)
			assert.Equal(t, tc.wantAction, decision.Action)
			assert.Equal(t, tc.wantReason, decision.Reason)
			assert.Len(t, got, tc.wantEndpointsN)
		})
	}
}

func TestDiscoveryStrategy_RefreshOnMissFindsNewModel(t *testing.T) {
	ctx := t.Context()
	log := createTestLogger()

	ep1 := &domain.Endpoint{Name: "ollama-1", URLString: "http://ollama-1:11434", Status: domain.StatusHealthy}
	ep2 := &domain.Endpoint{Name: "ollama-2", URLString: "http://ollama-2:11434", Status: domain.StatusHealthy}
	healthy := []*domain.Endpoint{ep1, ep2}

	for _, fallback := range []string{
		constants.FallbackBehaviorNone,
		constants.FallbackBehaviorCompatibleOnly,
		constants.FallbackBehaviorAll,
	} {
		t.Run("fallback="+fallback, func(t *testing.T) {
			var known []string
			disc := &stubDiscoveryService{
				healthyEndpoints: healthy,
				refreshFn: func(_ context.Context) error {
					known = []string{ep2.URLString}
					return nil
				},
			}
			strategy := NewDiscoveryStrategy(disc, config.ModelRoutingStrategyOptions{
				FallbackBehavior:       fallback,
				DiscoveryRefreshOnMiss: true,
				DiscoveryTimeout:       time.Second,
			}, log)
			strategy.SetModelLookup(func(_ context.Context, _ string) ([]string, error) {
				return known, nil
			})

			got, decision, err := strategy.GetRoutableEndpoints(ctx, "qwen3:0.6b", healthy, nil)
			require.NoError(t, err)
			require.NotNil(t, decision)
			assert.Equal(t, 1, disc.refreshCalls)
			assert.Equal(t, ports.RoutingActionRouted, decision.Action)
			assert.Equal(t, constants.RoutingReasonModelFound, decision.Reason)
			assert.Equal(t, []*domain.Endpoint{ep2}, got)
		})
	}
}

func TestDiscoveryStrategy_RefreshPreservesCandidateScope(t *testing.T) {
	ctx := t.Context()
	log := createTestLogger()

	ollama1 := &domain.Endpoint{Name: "ollama-1", URLString: "http://ollama-1:11434", Type: domain.ProfileOllama, Status: domain.StatusHealthy}
	ollama2 := &domain.Endpoint{Name: "ollama-2", URLString: "http://ollama-2:11434", Type: domain.ProfileOllama, Status: domain.StatusHealthy}
	vllm1 := &domain.Endpoint{Name: "vllm-1", URLString: "http://vllm-1:8000", Type: domain.ProfileVLLM, Status: domain.StatusHealthy}

	// Simulate a provider-scoped request (only Ollama endpoints passed in) while
	// global discovery knows about an additional healthy vLLM endpoint.
	disc := &stubDiscoveryService{
		healthyEndpoints: []*domain.Endpoint{ollama1, ollama2, vllm1},
	}

	t.Run("all fallback does not leak out-of-scope endpoints", func(t *testing.T) {
		strategy := NewDiscoveryStrategy(disc, config.ModelRoutingStrategyOptions{
			FallbackBehavior:       constants.FallbackBehaviorAll,
			DiscoveryRefreshOnMiss: true,
			DiscoveryTimeout:       time.Second,
		}, log)

		got, decision, err := strategy.GetRoutableEndpoints(ctx, "qwen3:0.6b", []*domain.Endpoint{ollama1, ollama2}, nil)
		require.NoError(t, err)
		require.NotNil(t, decision)
		assert.Equal(t, ports.RoutingActionFallback, decision.Action)
		assert.Equal(t, []*domain.Endpoint{ollama1, ollama2}, got)
	})

	t.Run("model discovered only on out-of-scope endpoint is not routed", func(t *testing.T) {
		strategy := NewDiscoveryStrategy(disc, config.ModelRoutingStrategyOptions{
			FallbackBehavior:       constants.FallbackBehaviorNone,
			DiscoveryRefreshOnMiss: true,
			DiscoveryTimeout:       time.Second,
		}, log)
		strategy.SetModelLookup(func(_ context.Context, _ string) ([]string, error) {
			return []string{vllm1.URLString}, nil
		})

		got, decision, err := strategy.GetRoutableEndpoints(ctx, "qwen3:0.6b", []*domain.Endpoint{ollama1, ollama2}, nil)
		require.Error(t, err)
		assert.Empty(t, got)
		require.NotNil(t, decision)
		assert.Equal(t, ports.RoutingActionRejected, decision.Action)
		assert.Equal(t, constants.RoutingReasonModelUnavailableAfterDiscovery, decision.Reason)
	})
}

func TestDiscoveryStrategy_PartialRefreshFailureAndLookupErrors(t *testing.T) {
	ctx := t.Context()
	log := createTestLogger()

	ep1 := &domain.Endpoint{Name: "ollama-1", URLString: "http://ollama-1:11434", Status: domain.StatusHealthy}
	ep2 := &domain.Endpoint{Name: "ollama-2", URLString: "http://ollama-2:11434", Status: domain.StatusHealthy}
	healthy := []*domain.Endpoint{ep1, ep2}

	t.Run("partial refresh failure still routes when healthy candidate gained model", func(t *testing.T) {
		var known []string
		disc := &stubDiscoveryService{
			healthyEndpoints: healthy,
			refreshFn: func(_ context.Context) error {
				known = []string{ep1.URLString}
				return errors.New("ollama-2 unreachable")
			},
		}
		strategy := NewDiscoveryStrategy(disc, config.ModelRoutingStrategyOptions{
			FallbackBehavior:       constants.FallbackBehaviorNone,
			DiscoveryRefreshOnMiss: true,
			DiscoveryTimeout:       time.Second,
		}, log)
		strategy.SetModelLookup(func(_ context.Context, _ string) ([]string, error) {
			return known, nil
		})

		got, decision, err := strategy.GetRoutableEndpoints(ctx, "qwen3:0.6b", healthy, nil)
		require.NoError(t, err)
		require.NotNil(t, decision)
		assert.Equal(t, ports.RoutingActionRouted, decision.Action)
		assert.Equal(t, constants.RoutingReasonModelFound, decision.Reason)
		assert.Equal(t, []*domain.Endpoint{ep1}, got)
	})

	t.Run("refresh failure with still-missing model respects fallback", func(t *testing.T) {
		disc := &stubDiscoveryService{
			healthyEndpoints: healthy,
			refreshFn: func(_ context.Context) error {
				return errors.New("backend unreachable")
			},
		}
		strategy := NewDiscoveryStrategy(disc, config.ModelRoutingStrategyOptions{
			FallbackBehavior:       constants.FallbackBehaviorNone,
			DiscoveryRefreshOnMiss: true,
			DiscoveryTimeout:       time.Second,
		}, log)
		strategy.SetModelLookup(func(_ context.Context, _ string) ([]string, error) {
			return nil, nil
		})

		got, decision, err := strategy.GetRoutableEndpoints(ctx, "qwen3:0.6b", healthy, nil)
		require.Error(t, err)
		assert.Empty(t, got)
		require.NotNil(t, decision)
		assert.Equal(t, ports.RoutingActionRejected, decision.Action)
		assert.Equal(t, constants.RoutingReasonDiscoveryFailedNoFallback, decision.Reason)
	})

	t.Run("cancelled context does not recover from refresh failure", func(t *testing.T) {
		cancelledCtx, cancel := context.WithCancel(ctx)
		cancel()

		disc := &stubDiscoveryService{
			healthyEndpoints: healthy,
			refreshFn: func(c context.Context) error {
				return c.Err()
			},
		}
		strategy := NewDiscoveryStrategy(disc, config.ModelRoutingStrategyOptions{
			FallbackBehavior:       constants.FallbackBehaviorNone,
			DiscoveryRefreshOnMiss: true,
			DiscoveryTimeout:       time.Second,
		}, log)
		strategy.SetModelLookup(func(_ context.Context, _ string) ([]string, error) {
			return []string{ep1.URLString}, nil
		})

		got, decision, err := strategy.GetRoutableEndpoints(cancelledCtx, "qwen3:0.6b", healthy, nil)
		require.Error(t, err)
		assert.Empty(t, got)
		require.NotNil(t, decision)
		assert.Equal(t, ports.RoutingActionRejected, decision.Action)
		assert.Equal(t, constants.RoutingReasonDiscoveryFailedNoFallback, decision.Reason)
	})

	t.Run("GetHealthyEndpoints error respects fallback_behavior none", func(t *testing.T) {
		disc := &stubDiscoveryService{
			healthyErr: errors.New("repo unavailable"),
		}
		strategy := NewDiscoveryStrategy(disc, config.ModelRoutingStrategyOptions{
			FallbackBehavior:       constants.FallbackBehaviorNone,
			DiscoveryRefreshOnMiss: true,
			DiscoveryTimeout:       time.Second,
		}, log)
		strategy.SetModelLookup(func(_ context.Context, _ string) ([]string, error) {
			return nil, nil
		})

		got, decision, err := strategy.GetRoutableEndpoints(ctx, "qwen3:0.6b", healthy, nil)
		require.Error(t, err)
		assert.Empty(t, got)
		require.NotNil(t, decision)
		assert.Equal(t, ports.RoutingActionRejected, decision.Action)
		assert.Equal(t, constants.RoutingReasonDiscoveryError, decision.Reason)
	})

	t.Run("GetHealthyEndpoints error respects fallback_behavior all", func(t *testing.T) {
		disc := &stubDiscoveryService{
			healthyErr: errors.New("repo unavailable"),
		}
		strategy := NewDiscoveryStrategy(disc, config.ModelRoutingStrategyOptions{
			FallbackBehavior:       constants.FallbackBehaviorAll,
			DiscoveryRefreshOnMiss: true,
			DiscoveryTimeout:       time.Second,
		}, log)

		got, decision, err := strategy.GetRoutableEndpoints(ctx, "qwen3:0.6b", healthy, nil)
		require.NoError(t, err)
		assert.Equal(t, healthy, got)
		require.NotNil(t, decision)
		assert.Equal(t, ports.RoutingActionFallback, decision.Action)
		assert.Equal(t, constants.RoutingReasonDiscoveryErrorFallback, decision.Reason)
	})
}
