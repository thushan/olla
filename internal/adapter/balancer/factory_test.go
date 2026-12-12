package balancer

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/thushan/olla/internal/core/ports"

	"github.com/thushan/olla/internal/core/domain"
)

func TestNewFactory(t *testing.T) {
	factory := NewFactory(NewTestStatsCollector())

	if factory == nil {
		t.Fatal("NewFactory returned nil")
	}

	if factory.creators == nil {
		t.Error("Factory creators map not initialised")
	}

	// Test default strategies are registered
	expectedStrategies := []string{DefaultBalancerPriority, DefaultBalancerRoundRobin, DefaultBalancerLeastConnections}
	available := factory.GetAvailableStrategies()

	if len(available) != len(expectedStrategies) {
		t.Errorf("Expected %d default strategies, got %d", len(expectedStrategies), len(available))
	}

	for _, expected := range expectedStrategies {
		found := slices.Contains(available, expected)
		if !found {
			t.Errorf("Expected strategy %q not found in available strategies", expected)
		}
	}
}

func TestFactory_Create_DefaultStrategies(t *testing.T) {
	factory := NewFactory(NewTestStatsCollector())

	testCases := []struct {
		name          string
		expectedType  string
		shouldSucceed bool
	}{
		{DefaultBalancerPriority, DefaultBalancerPriority, true},
		{DefaultBalancerRoundRobin, DefaultBalancerRoundRobin, true},
		{DefaultBalancerLeastConnections, DefaultBalancerLeastConnections, true},
		{"unknown-strategy", "", false},
		{"", "", false},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			selector, err := factory.Create(tc.name)

			if tc.shouldSucceed {
				if err != nil {
					t.Fatalf("Create(%q) failed: %v", tc.name, err)
				}
				if selector == nil {
					t.Fatal("Create returned nil selector")
				}
				if selector.Name() != tc.expectedType {
					t.Errorf("Expected selector name %q, got %q", tc.expectedType, selector.Name())
				}
			} else {
				if err == nil {
					t.Errorf("Expected error for unknown strategy %q", tc.name)
				}
				if selector != nil {
					t.Error("Expected nil selector for unknown strategy")
				}
			}
		})
	}
}

func TestFactory_Register_CustomStrategy(t *testing.T) {
	factory := NewFactory(NewTestStatsCollector())
	customName := "custom"

	// Mock custom selector
	customCreator := func(collector ports.StatsCollector) domain.EndpointSelector {
		return &mockEndpointSelector{
			name:           customName,
			statsCollector: collector,
		}
	}

	// Register custom strategy
	factory.Register(customName, customCreator)

	// Verify it's in available strategies
	available := factory.GetAvailableStrategies()
	found := slices.Contains(available, customName)
	if !found {
		t.Error("Custom strategy not found in available strategies")
	}

	// Test creating custom strategy
	selector, err := factory.Create(customName)
	if err != nil {
		t.Fatalf("Failed to create custom strategy: %v", err)
	}
	if selector.Name() != customName {
		t.Errorf("Expected custom selector name, got %q", selector.Name())
	}
}

func TestFactory_Register_OverrideStrategy(t *testing.T) {
	factory := NewFactory(NewTestStatsCollector())
	customName := "custom-priority"

	// Create custom priority selector
	customCreator := func(collector ports.StatsCollector) domain.EndpointSelector {
		return &mockEndpointSelector{
			name:           customName,
			statsCollector: collector,
		}
	}

	// Override existing priority strategy
	factory.Register(DefaultBalancerPriority, customCreator)

	// Test that override works, should overwrite the default priority select
	selector, err := factory.Create(DefaultBalancerPriority)
	if err != nil {
		t.Fatalf("Failed to create overridden strategy: %v", err)
	}
	if selector.Name() != customName {
		t.Errorf("Expected overridden selector, got %q", selector.Name())
	}
}

func TestFactory_GetAvailableStrategies_EmptyFactory(t *testing.T) {
	factory := &Factory{
		creators:       make(map[string]func(ports.StatsCollector) domain.EndpointSelector),
		statsCollector: NewTestStatsCollector(),
	}

	strategies := factory.GetAvailableStrategies()
	if len(strategies) != 0 {
		t.Errorf("Expected 0 strategies for empty factory, got %d", len(strategies))
	}
}

func TestFactory_ConcurrentAccess(t *testing.T) {
	factory := NewFactory(NewTestStatsCollector())
	routines := 10
	done := make(chan bool, routines)

	for i := range routines {
		go func(id int) {
			defer func() { done <- true }()

			selector, err := factory.Create(DefaultBalancerPriority)
			if err != nil {
				t.Errorf("Goroutine %d: Create failed: %v", id, err)
				return
			}
			if selector == nil {
				t.Errorf("Goroutine %d: Got nil selector", id)
				return
			}

			strategies := factory.GetAvailableStrategies()
			if len(strategies) < 3 {
				t.Errorf("Goroutine %d: Expected at least 3 strategies, got %d", id, len(strategies))
			}
		}(i)
	}

	// wait for all goroutines to finito!
	for range routines {
		<-done
	}
}

func TestFactory_ConcurrentRegistration(t *testing.T) {
	factory := NewFactory(NewTestStatsCollector())

	routines := 10
	done := make(chan bool, routines*2)

	for i := range routines {
		go func(id int) {
			defer func() { done <- true }()

			strategyName := fmt.Sprintf("strategy-%d", id)
			creator := func(collector ports.StatsCollector) domain.EndpointSelector {
				return &mockEndpointSelector{
					name:           strategyName,
					statsCollector: collector,
				}
			}
			factory.Register(strategyName, creator)
		}(i)
	}

	for i := range routines {
		go func(id int) {
			defer func() { done <- true }()

			// Try to create default strategies
			_, err := factory.Create(DefaultBalancerPriority)
			if err != nil {
				t.Errorf("Concurrent create failed: %v", err)
			}
		}(i)
	}

	for range routines * 2 {
		<-done
	}

	strategies := factory.GetAvailableStrategies()
	customStrategies := 0
	for _, strategy := range strategies {
		if len(strategy) > 9 && strategy[:9] == "strategy-" {
			customStrategies++
		}
	}

	if customStrategies != routines {
		t.Errorf("Expected %d custom strategies, found %d", routines, customStrategies)
	}
}

type mockEndpointSelector struct {
	name           string
	statsCollector ports.StatsCollector
}

func (m *mockEndpointSelector) Name() string {
	return m.name
}

func (m *mockEndpointSelector) Select(ctx context.Context, endpoints []*domain.Endpoint) (*domain.Endpoint, error) {
	if len(endpoints) == 0 {
		return nil, errors.New("no endpoints available")
	}
	return endpoints[0], nil
}

func (m *mockEndpointSelector) IncrementConnections(endpoint *domain.Endpoint) {
	if m.statsCollector != nil {
		m.statsCollector.RecordConnection(endpoint, 1)
	}
}

func (m *mockEndpointSelector) DecrementConnections(endpoint *domain.Endpoint) {
	if m.statsCollector != nil {
		m.statsCollector.RecordConnection(endpoint, -1)
	}
}

func TestFactory_PriorityBusyThreshold(t *testing.T) {
	collector := NewTestStatsCollector()
	factory := NewFactory(collector, WithPriorityBusyThreshold(1))
	selector, err := factory.Create(DefaultBalancerPriority)
	if err != nil {
		t.Fatal(err)
	}
	primary := createPriorityEndpoint("primary", 11434, domain.StatusHealthy, 200)
	secondary := createPriorityEndpoint("secondary", 11435, domain.StatusHealthy, 100)
	selector.IncrementConnections(primary)
	got, err := selector.Select(t.Context(), []*domain.Endpoint{primary, secondary})
	if err != nil {
		t.Fatal(err)
	}
	if got != secondary {
		t.Fatalf("selected %s, want secondary", got.Name)
	}
}
