package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testDenyRulesOptions serves shop.example and blog.example with the rules of
// testDenyRulesDocument: 203.0.113.0/24 and 2001:db8:1::/48 refused on
// shop.example only, 198.51.100.7 refused everywhere.
func testDenyRulesOptions(t *testing.T) ServiceOptions {
	t.Helper()

	rules, err := ParseDenyRulesDocument(strings.NewReader(testDenyRulesDocument))
	require.NoError(t, err)

	options := defaultServiceOptions
	options.Hosts = []string{"shop.example", "blog.example"}
	options.DenyRules = rules

	return options
}

func testDenyRulesRouter(t *testing.T, options ServiceOptions) (*Router, http.Handler) {
	t.Helper()

	router := testRouter(t)
	_, target := testBackendWithHandler(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("ok"))
	})

	require.NoError(t, router.DeployService("service1", []string{target}, defaultEmptyReaders,
		options, defaultTargetOptions, defaultDeploymentOptions))

	return router, testRoutedHandler(t, router)
}

func testRequestToHost(peer, host, path string) *http.Request {
	req := testRequestFromPeer(peer, "http://"+host+path)
	req.Host = host

	return req
}

func TestDenyRulesService_ScopesRulesToHosts(t *testing.T) {
	_, handler := testDenyRulesRouter(t, testDenyRulesOptions(t))

	tests := []struct {
		name           string
		peer           string
		host           string
		expectedStatus int
	}{
		{"a host's network on that host", "203.0.113.9:44321", "shop.example", http.StatusForbidden},
		{"a host's network on another host", "203.0.113.9:44321", "blog.example", http.StatusOK},
		{"an every-host network on the named host", "198.51.100.7:44321", "shop.example", http.StatusForbidden},
		{"an every-host network on the other host", "198.51.100.7:44321", "blog.example", http.StatusForbidden},
		{"an address on no rule", "192.0.2.1:44321", "shop.example", http.StatusOK},
		{"an address on no rule, other host", "192.0.2.1:44321", "blog.example", http.StatusOK},
		{"an IPv6 client in the host's network", "[2001:db8:1::9]:44321", "shop.example", http.StatusForbidden},
		{"an IPv6 client in the host's network, other host", "[2001:db8:1::9]:44321", "blog.example", http.StatusOK},
		{"the host's port is ignored", "203.0.113.9:44321", "shop.example:80", http.StatusForbidden},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := testAuthRequest(handler, testRequestToHost(tt.peer, tt.host, "/"))
			assert.Equal(t, tt.expectedStatus, resp.StatusCode)
		})
	}
}

// A catch-all service is where host-scoped rules matter most: it fronts tenant
// hosts it does not list, and the router hands it whatever Host arrives.
func TestDenyRulesService_NormalizesTheRequestHost(t *testing.T) {
	options := testDenyRulesOptions(t)
	options.Hosts = nil

	_, handler := testDenyRulesRouter(t, options)

	resp := testAuthRequest(handler, testRequestToHost("203.0.113.9:44321", "SHOP.example.:443", "/"))
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)

	resp = testAuthRequest(handler, testRequestToHost("203.0.113.9:44321", "BLOG.example.:443", "/"))
	assert.Equal(t, http.StatusOK, resp.StatusCode)
}

func TestDenyRulesService_ResolvesClientThroughTrustedProxies(t *testing.T) {
	options := testDenyRulesOptions(t)
	options.TrustedProxies = []string{"10.0.0.0/8", "203.0.113.50/32"}

	_, handler := testDenyRulesRouter(t, options)

	// A trusted proxy forwarding a denied client: refused.
	req := testRequestToHost(testAllowedPeer, "shop.example", "/")
	req.Header.Set("X-Forwarded-For", "203.0.113.9")
	assert.Equal(t, http.StatusForbidden, testAuthRequest(handler, req).StatusCode)

	// A trusted proxy that sits inside the denied network itself, forwarding a
	// client that is not: served, because the rule is about the client.
	req = testRequestToHost("203.0.113.50:44321", "shop.example", "/")
	req.Header.Set("X-Forwarded-For", "192.0.2.1")
	assert.Equal(t, http.StatusOK, testAuthRequest(handler, req).StatusCode)
}

func TestDenyRulesService_ExemptsHealthChecksAndACMEChallenges(t *testing.T) {
	fake := installFakeTracker(t)

	options := testDenyRulesOptions(t)
	options.TLSEnabled = true
	// Plain HTTP is what HTTP-01 validation and most load balancer probes use.
	options.TLSRedirect = false

	_, handler := testDenyRulesRouter(t, options)

	resp := testAuthRequest(handler, testRequestToHost("203.0.113.9:44321", "shop.example", DefaultHealthCheckPath))
	assert.Equal(t, http.StatusOK, resp.StatusCode, "the health check path stays open")

	// The certificate manager answers the challenge (here: an unknown token),
	// never the deny rules, so HTTP-01 validation keeps working for a host
	// whose rules happen to cover the CA's address.
	resp = testAuthRequest(handler, testRequestToHost("203.0.113.9:44321", "shop.example", "/.well-known/acme-challenge/token-1"))
	assert.NotEqual(t, http.StatusForbidden, resp.StatusCode)
	assert.Zero(t, fake.denialCount("service1", "network"))

	resp = testAuthRequest(handler, testRequestToHost("203.0.113.9:44321", "shop.example", "/"))
	assert.Equal(t, http.StatusForbidden, resp.StatusCode, "every other path is refused")
	assert.Equal(t, 1, fake.denialCount("service1", "network"))
}

func TestDenyRulesService_DenyBeatsAllow(t *testing.T) {
	options := testDenyRulesOptions(t)
	options.AllowIPs = []string{"203.0.113.0/24"}

	_, handler := testDenyRulesRouter(t, options)

	resp := testAuthRequest(handler, testRequestToHost("203.0.113.9:44321", "shop.example", "/"))
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)

	resp = testAuthRequest(handler, testRequestToHost("203.0.113.9:44321", "blog.example", "/"))
	assert.Equal(t, http.StatusOK, resp.StatusCode)
}

func TestDenyRulesService_TracksDenialsAsNetwork(t *testing.T) {
	fake := installFakeTracker(t)

	options := testDenyRulesOptions(t)
	options.DenyIPs = []string{"192.0.2.0/24"}

	_, handler := testDenyRulesRouter(t, options)

	testAuthRequest(handler, testRequestToHost("203.0.113.9:44321", "shop.example", "/"))
	testAuthRequest(handler, testRequestToHost("198.51.100.7:44321", "blog.example", "/"))
	// --deny-ip is checked first, and keeps its own label.
	testAuthRequest(handler, testRequestToHost("192.0.2.1:44321", "shop.example", "/"))

	assert.Equal(t, 2, fake.denialCount("service1", "network"))
	assert.Equal(t, 1, fake.denialCount("service1", "ip"))
}

func TestDenyRulesService_InvalidRulesKeepThePreviousDeployment(t *testing.T) {
	router, handler := testDenyRulesRouter(t, testDenyRulesOptions(t))
	_, target := testBackendWithHandler(t, func(w http.ResponseWriter, r *http.Request) {})

	invalid := []DenyRule{
		{Networks: []string{"203.0.113.0/24"}},
		{Hosts: []string{"shop.example", "not a host"}, Networks: []string{"198.51.100.0/24"}},
	}

	tests := []struct {
		name     string
		rules    []DenyRule
		expected string
	}{
		{"an invalid host", invalid, `rules[1].hosts[1]: "not a host"`},
		{"an invalid network", []DenyRule{{Networks: []string{"nonsense"}}}, `rules[0].networks[0]: "nonsense"`},
		{"a default route", []DenyRule{{Networks: []string{"0.0.0.0/0"}}}, `rules[0].networks[0]: "0.0.0.0/0"`},
		{"empty hosts", []DenyRule{{Hosts: []string{}, Networks: []string{"203.0.113.0/24"}}}, "rules[0]: hosts cannot be empty"},
		{"empty networks", []DenyRule{{Hosts: []string{"shop.example"}}}, "rules[0]: networks cannot be empty"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			options := testDenyRulesOptions(t)
			options.DenyRules = tt.rules

			err := router.DeployService("service1", []string{target}, defaultEmptyReaders,
				options, defaultTargetOptions, defaultDeploymentOptions)

			require.ErrorIs(t, err, ErrServiceOptionsInvalid)
			assert.ErrorContains(t, err, tt.expected)

			// Still the first deployment, rules and all.
			resp := testAuthRequest(handler, testRequestToHost("203.0.113.9:44321", "shop.example", "/"))
			assert.Equal(t, http.StatusForbidden, resp.StatusCode)
			resp = testAuthRequest(handler, testRequestToHost("203.0.113.9:44321", "blog.example", "/"))
			assert.Equal(t, http.StatusOK, resp.StatusCode)
			assert.Equal(t, "ok", testAuthBody(t, resp))
		})
	}
}

func TestDenyRulesService_RejectsRootHealthCheckPath(t *testing.T) {
	router := testRouter(t)
	_, target := testBackendWithHandler(t, func(w http.ResponseWriter, r *http.Request) {})

	targetOptions := defaultTargetOptions
	targetOptions.HealthCheckConfig.Path = "/"

	err := router.DeployService("service1", []string{target}, defaultEmptyReaders,
		testDenyRulesOptions(t), targetOptions, defaultDeploymentOptions)

	require.ErrorIs(t, err, ErrServiceOptionsInvalid)
	require.ErrorContains(t, err, "health-check-path")
}

// The CLI reads the file; the server keeps the rules in its state file. A
// restart after the file is gone restores them like every other option.
func TestDenyRulesService_SurviveARestartWithoutTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "deny_rules.json")
	require.NoError(t, os.WriteFile(path, []byte(testDenyRulesDocument), 0600))

	rules, err := ReadDenyRulesFile(path)
	require.NoError(t, err)

	options := testDenyRulesOptions(t)
	options.DenyRules = rules

	router, _ := testDenyRulesRouter(t, options)
	require.NoError(t, os.Remove(path))

	restarted := NewRouter(router.statePath)
	require.NoError(t, restarted.RestoreLastSavedState())
	handler := testRoutedHandler(t, restarted)

	resp := testAuthRequest(handler, testRequestToHost("203.0.113.9:44321", "shop.example", "/"))
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)
	resp = testAuthRequest(handler, testRequestToHost("203.0.113.9:44321", "blog.example", "/"))
	assert.Equal(t, http.StatusOK, resp.StatusCode)
}

func TestDenyRulesService_UnreadableStoredRulesFailClosed(t *testing.T) {
	state := `
	  {
		"name": "my-app",
		"active_target": "localhost:3000",
		"options": {"deny_rules": [{"hosts": ["shop.example"], "networks": ["not-an-ip"]}]},
		"target_options": {
		  "health_check_config": {"path": "/up", "interval": 1000000000, "timeout": 5000000000},
		  "response_timeout": 30000000000
		},
		"pause_controller": {"state": 0, "stop_message": "", "fail_after": 0},
		"rollout_controller": null
	  }
	`

	var service Service
	require.NoError(t, json.NewDecoder(strings.NewReader(state)).Decode(&service))
	t.Cleanup(service.Dispose)

	require.NotNil(t, service.denyRules)
	assert.True(t, service.denyRules.denyAll)
}

func TestDenyRulesService_RedeployWithoutTheRulesRemovesThem(t *testing.T) {
	router, handler := testDenyRulesRouter(t, testDenyRulesOptions(t))
	_, target := testBackendWithHandler(t, func(w http.ResponseWriter, r *http.Request) {})

	options := testDenyRulesOptions(t)
	options.DenyRules = nil

	require.NoError(t, router.DeployService("service1", []string{target}, defaultEmptyReaders,
		options, defaultTargetOptions, defaultDeploymentOptions))

	resp := testAuthRequest(handler, testRequestToHost("203.0.113.9:44321", "shop.example", "/"))
	assert.Equal(t, http.StatusOK, resp.StatusCode)
}
