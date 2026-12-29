package services

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thushan/olla/internal/app/handlers"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
)

type dynamicOllamaServer struct {
	server    *httptest.Server
	name      string
	mu        sync.RWMutex
	models    []string
	tagsDelay time.Duration
	tagsN     atomic.Int32
	chatN     atomic.Int32
}

func newDynamicOllamaServer(t *testing.T, name string, initialModels ...string) *dynamicOllamaServer {
	t.Helper()
	d := &dynamicOllamaServer{
		name:   name,
		models: append([]string(nil), initialModels...),
	}
	d.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/", "/api/version":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"version":"0.6.0"}`))
		case "/api/tags":
			d.mu.RLock()
			delay := d.tagsDelay
			d.mu.RUnlock()
			if delay > 0 {
				timer := time.NewTimer(delay)
				select {
				case <-timer.C:
				case <-r.Context().Done():
					timer.Stop()
					return
				}
			}

			d.tagsN.Add(1)
			d.mu.RLock()
			names := append([]string(nil), d.models...)
			d.mu.RUnlock()

			type ollamaModel struct {
				Name string `json:"name"`
				Size int64  `json:"size"`
			}
			resp := struct {
				Models []ollamaModel `json:"models"`
			}{
				Models: make([]ollamaModel, 0, len(names)),
			}
			for _, modelName := range names {
				resp.Models = append(resp.Models, ollamaModel{Name: modelName, Size: 1024})
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(resp)
		case "/api/chat":
			d.chatN.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"model":"ok","message":{"role":"assistant","content":"from %s"},"done":true}`, d.name)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(d.server.Close)
	return d
}

func (d *dynamicOllamaServer) setModels(models ...string) {
	d.mu.Lock()
	d.models = append([]string(nil), models...)
	d.mu.Unlock()
}

func (d *dynamicOllamaServer) setTagsDelay(delay time.Duration) {
	d.mu.Lock()
	d.tagsDelay = delay
	d.mu.Unlock()
}

func newTestDiscoveryConfig(
	backends []*dynamicOllamaServer,
	enableUnifier bool,
	modelDiscoveryEnabled bool,
	fallbackBehavior string,
) (*config.DiscoveryConfig, *config.ModelRegistryConfig) {
	endpoints := make([]config.EndpointConfig, 0, len(backends))
	for i, b := range backends {
		priority := i + 1
		endpoints = append(endpoints, config.EndpointConfig{
			Name:           b.name,
			URL:            b.server.URL,
			Type:           domain.ProfileOllama,
			Priority:       &priority,
			HealthCheckURL: "/",
			CheckInterval:  time.Minute,
			CheckTimeout:   2 * time.Second,
		})
	}

	discCfg := &config.DiscoveryConfig{
		Type: "static",
		Static: config.StaticDiscoveryConfig{
			Endpoints: endpoints,
		},
		ModelDiscovery: config.ModelDiscoveryConfig{
			Enabled:           modelDiscoveryEnabled,
			Interval:          time.Hour,
			Timeout:           2 * time.Second,
			ConcurrentWorkers: 2,
		},
	}

	regCfg := &config.ModelRegistryConfig{
		Type:          "memory",
		EnableUnifier: enableUnifier,
		RoutingStrategy: config.ModelRoutingStrategy{
			Type: "discovery",
			Options: config.ModelRoutingStrategyOptions{
				FallbackBehavior:       fallbackBehavior,
				DiscoveryRefreshOnMiss: true,
				DiscoveryTimeout:       2 * time.Second,
			},
		},
	}

	return discCfg, regCfg
}

func newTestDiscoveryService(
	t *testing.T,
	backends []*dynamicOllamaServer,
	enableUnifier bool,
	modelDiscoveryEnabled bool,
	fallbackBehavior string,
) *DiscoveryService {
	t.Helper()

	discCfg, regCfg := newTestDiscoveryConfig(backends, enableUnifier, modelDiscoveryEnabled, fallbackBehavior)
	svc := NewDiscoveryService(discCfg, regCfg, nil, discoveryTestLogger(t))
	ctx := t.Context()
	require.NoError(t, svc.Start(ctx))
	cleanupCtx := context.WithoutCancel(ctx)
	t.Cleanup(func() {
		_ = svc.Stop(cleanupCtx)
	})
	return svc
}

func TestDiscoveryService_DiscoveryStrategyRefreshOnMiss(t *testing.T) {
	for _, enableUnifier := range []bool{true, false} {
		name := "unified"
		if !enableUnifier {
			name = "non-unified"
		}
		t.Run(name, func(t *testing.T) {
			ep1 := newDynamicOllamaServer(t, "ollama-1", "llama3:8b")
			ep2 := newDynamicOllamaServer(t, "ollama-2")

			svc := newTestDiscoveryService(t, []*dynamicOllamaServer{ep1, ep2}, enableUnifier, true, constants.FallbackBehaviorNone)

			ctx := t.Context()
			reg, err := svc.GetRegistry()
			require.NoError(t, err)
			healthy, err := svc.GetHealthyEndpoints(ctx)
			require.NoError(t, err)
			require.Len(t, healthy, 2)

			// Known model routes without triggering a discovery refresh.
			tagsBeforeHit := ep1.tagsN.Load() + ep2.tagsN.Load()
			routable, decision, err := reg.GetRoutableEndpointsForModel(ctx, "llama3:8b", healthy)
			require.NoError(t, err)
			require.Len(t, routable, 1)
			assert.Equal(t, ep1.server.URL, routable[0].URLString)
			require.NotNil(t, decision)
			assert.Equal(t, ports.RoutingActionRouted, decision.Action)
			assert.Equal(t, constants.RoutingReasonModelFoundNoRefresh, decision.Reason)
			assert.Equal(t, tagsBeforeHit, ep1.tagsN.Load()+ep2.tagsN.Load(), "known model should not trigger refresh")

			// Pull a new model onto ep2 after startup.
			ep2.setModels("qwen3:0.6b")

			// Requesting the newly pulled model must not panic, must trigger discovery
			// refresh, and must route directly to ep2.
			var (
				missRoutable []*domain.Endpoint
				missDecision *domain.ModelRoutingDecision
				missErr      error
			)
			require.NotPanics(t, func() {
				missRoutable, missDecision, missErr = reg.GetRoutableEndpointsForModel(ctx, "qwen3:0.6b", healthy)
			})
			require.NoError(t, missErr)
			require.Len(t, missRoutable, 1)
			assert.Equal(t, ep2.server.URL, missRoutable[0].URLString)
			require.NotNil(t, missDecision)
			assert.Equal(t, ports.RoutingActionRouted, missDecision.Action)
			assert.Equal(t, constants.RoutingReasonModelFound, missDecision.Reason)
			assert.Greater(t, ep2.tagsN.Load(), int32(1), "refresh-on-miss should re-query endpoint tags")

			// Requesting a model that truly does not exist must refresh and reject cleanly.
			unknownRoutable, unknownDecision, unknownErr := reg.GetRoutableEndpointsForModel(ctx, "does-not-exist:1b", healthy)
			require.Error(t, unknownErr)
			assert.Empty(t, unknownRoutable)
			require.NotNil(t, unknownDecision)
			assert.Equal(t, ports.RoutingActionRejected, unknownDecision.Action)
			assert.Equal(t, constants.RoutingReasonModelUnavailableAfterDiscovery, unknownDecision.Reason)
		})
	}
}

func TestDiscoveryService_DiscoveryStrategyWithModelDiscoveryDisabled(t *testing.T) {
	ep1 := newDynamicOllamaServer(t, "ollama-1", "llama3:8b")
	svc := newTestDiscoveryService(t, []*dynamicOllamaServer{ep1}, true, false, constants.FallbackBehaviorNone)

	ctx := t.Context()
	reg, err := svc.GetRegistry()
	require.NoError(t, err)
	healthy, err := svc.GetHealthyEndpoints(ctx)
	require.NoError(t, err)
	require.Len(t, healthy, 1)

	var (
		routable []*domain.Endpoint
		decision *domain.ModelRoutingDecision
		routeErr error
	)
	require.NotPanics(t, func() {
		routable, decision, routeErr = reg.GetRoutableEndpointsForModel(ctx, "qwen3:0.6b", healthy)
	})
	require.Error(t, routeErr)
	assert.Empty(t, routable)
	require.NotNil(t, decision)
	assert.Equal(t, ports.RoutingActionRejected, decision.Action)
	assert.Equal(t, constants.RoutingReasonModelUnavailableAfterDiscovery, decision.Reason)
}

func TestDiscoveryService_RefreshEndpointsCoalescesConcurrentMisses(t *testing.T) {
	ep1 := newDynamicOllamaServer(t, "ollama-1", "llama3:8b")
	ep2 := newDynamicOllamaServer(t, "ollama-2")

	svc := newTestDiscoveryService(t, []*dynamicOllamaServer{ep1, ep2}, true, true, constants.FallbackBehaviorNone)
	ctx := t.Context()
	reg, err := svc.GetRegistry()
	require.NoError(t, err)
	healthy, err := svc.GetHealthyEndpoints(ctx)
	require.NoError(t, err)

	// Slow the /api/tags response slightly so concurrent misses overlap inside singleflight.
	ep1.setTagsDelay(40 * time.Millisecond)
	ep2.setTagsDelay(40 * time.Millisecond)
	ep2.setModels("qwen3:0.6b")
	tagsBefore := ep2.tagsN.Load()

	const workers = 12
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	urls := make(chan string, workers)

	for range workers {
		wg.Go(func() {
			routable, _, routeErr := reg.GetRoutableEndpointsForModel(ctx, "qwen3:0.6b", healthy)
			if routeErr != nil {
				errs <- routeErr
				return
			}
			if len(routable) != 1 {
				errs <- fmt.Errorf("expected 1 routable endpoint, got %d", len(routable))
				return
			}
			urls <- routable[0].URLString
		})
	}
	wg.Wait()
	close(errs)
	close(urls)

	for routeErr := range errs {
		require.NoError(t, routeErr)
	}
	for gotURL := range urls {
		assert.Equal(t, ep2.server.URL, gotURL)
	}

	// Singleflight coalescing should keep backend /api/tags hits well below the burst size.
	delta := ep2.tagsN.Load() - tagsBefore
	assert.GreaterOrEqual(t, delta, int32(1))
	assert.LessOrEqual(t, delta, int32(2), "concurrent misses should coalesce instead of triggering %d refreshes", workers)
}

func TestDiscoveryService_HTTPProxyRefreshOnMissEndToEnd(t *testing.T) {
	for _, engine := range []string{"olla", "sherpa"} {
		t.Run("engine="+engine, func(t *testing.T) {
			ep1 := newDynamicOllamaServer(t, "ollama-1", "llama3:8b")
			ep2 := newDynamicOllamaServer(t, "ollama-2")

			discCfg, regCfg := newTestDiscoveryConfig(
				[]*dynamicOllamaServer{ep1, ep2},
				true,
				true,
				constants.FallbackBehaviorNone,
			)

			fullCfg := config.DefaultConfig()
			fullCfg.Discovery = *discCfg
			fullCfg.ModelRegistry = *regCfg
			fullCfg.Proxy.Engine = engine
			fullCfg.Proxy.LoadBalancer = "priority"
			fullCfg.Proxy.ConnectionTimeout = 2 * time.Second
			fullCfg.Proxy.ResponseTimeout = 5 * time.Second

			log := discoveryTestLogger(t)
			ctx := t.Context()
			cleanupCtx := context.WithoutCancel(ctx)

			statsSvc := NewStatsService(log)
			require.NoError(t, statsSvc.Start(ctx))
			t.Cleanup(func() { _ = statsSvc.Stop(cleanupCtx) })

			discSvc := NewDiscoveryService(&fullCfg.Discovery, &fullCfg.ModelRegistry, nil, log)
			discSvc.SetStatsService(statsSvc)
			require.NoError(t, discSvc.Start(ctx))
			t.Cleanup(func() { _ = discSvc.Stop(cleanupCtx) })

			proxySvc := NewProxyServiceWrapper(&fullCfg.Proxy, log)
			proxySvc.SetStatsService(statsSvc)
			proxySvc.SetDiscoveryService(discSvc)
			require.NoError(t, proxySvc.Start(ctx))
			t.Cleanup(func() { _ = proxySvc.Stop(cleanupCtx) })

			statsCollector, err := statsSvc.GetCollector()
			require.NoError(t, err)
			proxyAdapter, err := proxySvc.GetProxyService()
			require.NoError(t, err)
			modelReg, err := discSvc.GetRegistry()
			require.NoError(t, err)
			discAdapter, err := discSvc.GetDiscoveryService()
			require.NoError(t, err)
			repo, err := discSvc.GetEndpointRepository()
			require.NoError(t, err)

			app, err := handlers.NewApplication(
				ctx,
				fullCfg,
				proxyAdapter,
				statsCollector,
				modelReg,
				discAdapter,
				repo,
				nil,
				log,
			)
			require.NoError(t, err)
			app.RegisterRoutes()

			mux := http.NewServeMux()
			app.GetRouteRegistry().WireUpWithSecurityChain(mux, app.GetSecurityAdapters())
			ollaSrv := httptest.NewServer(mux)
			t.Cleanup(ollaSrv.Close)

			postChat := func(model string) *http.Response {
				t.Helper()
				payload := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hi"}],"stream":false}`, model)
				req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, ollaSrv.URL+"/olla/ollama/api/chat", bytes.NewBufferString(payload))
				require.NoError(t, reqErr)
				req.Header.Set("Content-Type", "application/json")
				resp, doErr := ollaSrv.Client().Do(req)
				require.NoError(t, doErr)
				return resp
			}

			// Pull qwen3:0.6b onto ollama-2 after Olla has started.
			ep2.setModels("qwen3:0.6b")

			// First request for the newly pulled model triggers refresh-on-miss and succeeds.
			resp1 := postChat("qwen3:0.6b")
			body1, readErr := io.ReadAll(resp1.Body)
			_ = resp1.Body.Close()
			require.NoError(t, readErr)
			assert.Equal(t, http.StatusOK, resp1.StatusCode, "body=%s", string(body1))
			assert.Equal(t, "ollama-2", resp1.Header.Get(constants.HeaderXOllaEndpoint))
			assert.Equal(t, "discovery", resp1.Header.Get(constants.HeaderXOllaRoutingStrategy))
			assert.Equal(t, ports.RoutingActionRouted, resp1.Header.Get(constants.HeaderXOllaRoutingDecision))
			assert.Equal(t, constants.RoutingReasonModelFound, resp1.Header.Get(constants.HeaderXOllaRoutingReason))
			assert.Contains(t, string(body1), "from ollama-2")
			assert.Equal(t, int32(0), ep1.chatN.Load())
			assert.Equal(t, int32(1), ep2.chatN.Load())

			// Second request hits the refreshed catalogue without another /api/tags refresh.
			tagsAfterFirst := ep1.tagsN.Load() + ep2.tagsN.Load()
			resp2 := postChat("qwen3:0.6b")
			_, _ = io.Copy(io.Discard, resp2.Body)
			_ = resp2.Body.Close()
			assert.Equal(t, http.StatusOK, resp2.StatusCode)
			assert.Equal(t, constants.RoutingReasonModelFoundNoRefresh, resp2.Header.Get(constants.HeaderXOllaRoutingReason))
			assert.Equal(t, tagsAfterFirst, ep1.tagsN.Load()+ep2.tagsN.Load())

			// Unknown model triggers refresh and returns a clean 503 rejection (never panics or drops connection).
			resp3 := postChat("missing-model:7b")
			_, _ = io.Copy(io.Discard, resp3.Body)
			_ = resp3.Body.Close()
			assert.Equal(t, http.StatusServiceUnavailable, resp3.StatusCode)
			assert.Equal(t, "discovery", resp3.Header.Get(constants.HeaderXOllaRoutingStrategy))
			assert.Equal(t, ports.RoutingActionRejected, resp3.Header.Get(constants.HeaderXOllaRoutingDecision))
			assert.Equal(t, constants.RoutingReasonModelUnavailableAfterDiscovery, resp3.Header.Get(constants.HeaderXOllaRoutingReason))
		})
	}
}

func TestDiscoveryService_RefreshEndpointsCoversQueuedEndpoints(t *testing.T) {
	ep1 := newDynamicOllamaServer(t, "ollama-slow", "llama3:8b")
	ep2 := newDynamicOllamaServer(t, "ollama-fast", "llama3:8b")

	discCfg, regCfg := newTestDiscoveryConfig(
		[]*dynamicOllamaServer{ep1, ep2},
		true,
		true,
		constants.FallbackBehaviorNone,
	)
	discCfg.ModelDiscovery.ConcurrentWorkers = 1
	discCfg.ModelDiscovery.Timeout = 100 * time.Millisecond
	regCfg.RoutingStrategy.Options.DiscoveryTimeout = time.Second

	svc := NewDiscoveryService(discCfg, regCfg, nil, discoveryTestLogger(t))
	ctx := t.Context()
	require.NoError(t, svc.Start(ctx))
	cleanupCtx := context.WithoutCancel(ctx)
	t.Cleanup(func() { _ = svc.Stop(cleanupCtx) })

	// Make the first queued endpoint exhaust its per-endpoint timeout while a
	// second queued endpoint publishes a newly pulled model immediately.
	ep1.setTagsDelay(400 * time.Millisecond)
	ep2.setModels("llama3:8b", "qwen3:0.6b")

	reg, err := svc.GetRegistry()
	require.NoError(t, err)
	healthy, err := svc.GetHealthyEndpoints(ctx)
	require.NoError(t, err)
	require.Len(t, healthy, 2)

	routable, decision, err := reg.GetRoutableEndpointsForModel(ctx, "qwen3:0.6b", healthy)
	require.NoError(t, err)
	require.Len(t, routable, 1)
	assert.Equal(t, ep2.server.URL, routable[0].URLString)
	require.NotNil(t, decision)
	assert.Equal(t, ports.RoutingActionRouted, decision.Action)
}
