package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testDenySourceRouter deploys service1 on a backend that serves payload at
// /internal/proxy/deny, with a deny manager installed first, as run.go does.
func testDenySourceRouter(t *testing.T, statePath string, options ServiceOptions, payload string) (*Router, *DynamicDenyManager, http.Handler) {
	t.Helper()

	router, dm, handler, _ := testDenySourceRouterWithBackend(t, statePath, options, payload)
	return router, dm, handler
}

func testDenySourceRouterWithBackend(t *testing.T, statePath string, options ServiceOptions, payload string) (*Router, *DynamicDenyManager, http.Handler, *httptest.Server) {
	t.Helper()

	backend, target := testBackendWithHandler(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal/proxy/deny" {
			fmt.Fprint(w, payload)
			return
		}
		w.Write([]byte("ok"))
	})

	router := testRouter(t)
	dm := NewDynamicDenyManager(DynamicDenyConfig{StatePath: statePath}, router)
	t.Cleanup(dm.Stop)
	router.SetDynamicDenyManager(dm)

	require.NoError(t, router.DeployService("service1", []string{target}, defaultEmptyReaders,
		options, defaultTargetOptions, defaultDeploymentOptions))

	return router, dm, testRoutedHandler(t, router), backend
}

func testDenySourceOptions() ServiceOptions {
	options := defaultServiceOptions
	options.DenySource = "/internal/proxy/deny"
	return options
}

func testEventuallyRefused(t *testing.T, handler http.Handler, peer, host string) {
	t.Helper()

	require.Eventually(t, func() bool {
		return testAuthRequest(handler, testRequestToHost(peer, host, "/")).StatusCode == http.StatusForbidden
	}, 5*time.Second, 10*time.Millisecond)
}

func TestDenySourceService_RefusesWithNoOtherDenyRule(t *testing.T) {
	tracker := installFakeTracker(t)
	statePath := filepath.Join(t.TempDir(), "dynamic-deny.state")
	_, _, handler := testDenySourceRouter(t, statePath, testDenySourceOptions(), testDenySourcePayload)

	testEventuallyRefused(t, handler, "203.0.113.9:44321", "store.example")

	tests := []struct {
		name   string
		peer   string
		host   string
		status int
	}{
		{"a host's network on that host", "203.0.113.9:44321", "shop.example", http.StatusForbidden},
		{"a host's network on another host", "203.0.113.9:44321", "blog.example", http.StatusOK},
		{"an every-host network", "198.51.100.7:44321", "blog.example", http.StatusForbidden},
		{"an address on no rule", "192.0.2.1:44321", "shop.example", http.StatusOK},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := testAuthRequest(handler, testRequestToHost(tt.peer, tt.host, "/"))
			assert.Equal(t, tt.status, resp.StatusCode)
		})
	}

	// The health check path stays open to a refused client.
	resp := testAuthRequest(handler, testRequestToHost("198.51.100.7:44321", "blog.example", DefaultHealthCheckPath))
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	assert.Equal(t, 3, tracker.denialCount("service1", "network"))
}

func TestDenySourceService_RefusesAClientMatchingTheFileOrTheSource(t *testing.T) {
	tracker := installFakeTracker(t)

	options := testDenySourceOptions()
	options.DenyRules = []DenyRule{{Hosts: []string{"blog.example"}, Networks: []string{"192.0.2.0/24"}}}

	statePath := filepath.Join(t.TempDir(), "dynamic-deny.state")
	_, _, handler := testDenySourceRouter(t, statePath, options, testDenySourcePayload)
	testEventuallyRefused(t, handler, "203.0.113.9:44321", "shop.example")

	// Matching the file only, the source only, and neither.
	assert.Equal(t, http.StatusForbidden, testAuthRequest(handler, testRequestToHost("192.0.2.1:44321", "blog.example", "/")).StatusCode)
	assert.Equal(t, http.StatusForbidden, testAuthRequest(handler, testRequestToHost("203.0.113.9:44321", "shop.example", "/")).StatusCode)
	assert.Equal(t, http.StatusOK, testAuthRequest(handler, testRequestToHost("192.0.2.1:44321", "shop.example", "/")).StatusCode)

	assert.GreaterOrEqual(t, tracker.denialCount("service1", "network"), 3)
}

func TestDenySourceService_RulesSurviveARestartWithTheSourceDown(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "dynamic-deny.state")
	router, dm, handler, backend := testDenySourceRouterWithBackend(t, statePath, testDenySourceOptions(), testDenySourcePayload)
	testEventuallyRefused(t, handler, "203.0.113.9:44321", "shop.example")
	dm.Stop()
	backend.Close()

	// The restarted proxy restores the service, whose target is gone, so the
	// source is unreachable. The persisted rules refuse the first request.
	restarted := NewRouter(router.statePath)
	require.NoError(t, restarted.RestoreLastSavedState())
	dm2 := NewDynamicDenyManager(DynamicDenyConfig{StatePath: statePath}, restarted)
	t.Cleanup(dm2.Stop)
	restarted.SetDynamicDenyManager(dm2)

	restartedHandler := testRoutedHandler(t, restarted)
	resp := testAuthRequest(restartedHandler, testRequestToHost("203.0.113.9:44321", "shop.example", "/"))
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)
}

func TestDenySourceService_RedeployWithoutTheSourceKeepsTheOtherRules(t *testing.T) {
	options := testDenySourceOptions()
	options.DenyIPs = []string{"192.0.2.7"}

	statePath := filepath.Join(t.TempDir(), "dynamic-deny.state")
	router, dm, handler := testDenySourceRouter(t, statePath, options, testDenySourcePayload)
	testEventuallyRefused(t, handler, "203.0.113.9:44321", "shop.example")

	_, target := testBackendWithHandler(t, func(w http.ResponseWriter, r *http.Request) {})
	options.DenySource = ""
	require.NoError(t, router.DeployService("service1", []string{target}, defaultEmptyReaders,
		options, defaultTargetOptions, defaultDeploymentOptions))

	assert.Equal(t, http.StatusOK, testAuthRequest(handler, testRequestToHost("203.0.113.9:44321", "shop.example", "/")).StatusCode)
	assert.Equal(t, http.StatusForbidden, testAuthRequest(handler, testRequestToHost("192.0.2.7:44321", "shop.example", "/")).StatusCode)
	assert.False(t, dm.HasSources())
}

func TestDenySourceService_ClearedByTheServiceItselfOnRedeploy(t *testing.T) {
	router := testRouter(t)
	_, target := testBackend(t, "app", http.StatusOK)
	require.NoError(t, router.DeployService("service1", []string{target}, defaultEmptyReaders,
		testDenySourceOptions(), defaultTargetOptions, defaultDeploymentOptions))

	service := router.serviceForName("service1")
	compiled, err := compileDenyRules([]DenyRule{{Networks: []string{"203.0.113.0/24"}}})
	require.NoError(t, err)
	service.SetDynamicDenyRules(compiled)

	// Without a manager installed, the service still drops polled rules when
	// its options no longer name a source.
	require.NoError(t, service.UpdateOptions(defaultServiceOptions, defaultTargetOptions))
	assert.Nil(t, service.dynamicDenyRules.Load())
}

func TestDenySourceService_HealthCheckPathGuard(t *testing.T) {
	router := testRouter(t)
	_, target := testBackend(t, "app", http.StatusOK)

	targetOptions := defaultTargetOptions
	targetOptions.HealthCheckConfig.Path = "/"

	err := router.DeployService("service1", []string{target}, defaultEmptyReaders,
		testDenySourceOptions(), targetOptions, defaultDeploymentOptions)
	require.ErrorIs(t, err, ErrServiceOptionsInvalid)
	require.ErrorContains(t, err, "health-check-path")
}

func TestDenySourceService_RemoveServiceDropsTheRules(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "dynamic-deny.state")
	router, dm, handler := testDenySourceRouter(t, statePath, testDenySourceOptions(), testDenySourcePayload)
	testEventuallyRefused(t, handler, "203.0.113.9:44321", "shop.example")

	require.NoError(t, router.RemoveService("service1"))
	assert.False(t, dm.HasSources())
}

// A deny-source-only service resolves its client through the forwarded chain,
// like --deny-ip.
func TestDenySourceService_ResolvesClientThroughTrustedProxies(t *testing.T) {
	options := testDenySourceOptions()
	options.TrustedProxies = []string{"10.0.0.0/8"}

	statePath := filepath.Join(t.TempDir(), "dynamic-deny.state")
	_, _, handler := testDenySourceRouter(t, statePath, options, testDenySourcePayload)
	testEventuallyRefused(t, handler, "203.0.113.9:44321", "shop.example")

	req := testRequestToHost(testAllowedPeer, "shop.example", "/")
	req.Header.Set("X-Forwarded-For", "203.0.113.9")
	assert.Equal(t, http.StatusForbidden, testAuthRequest(handler, req).StatusCode)

	req = testRequestToHost(testAllowedPeer, "shop.example", "/")
	req.Header.Set("X-Forwarded-For", "192.0.2.1")
	assert.Equal(t, http.StatusOK, testAuthRequest(handler, req).StatusCode)
}
