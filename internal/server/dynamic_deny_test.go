package server

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestServiceOptions_ValidateDenySource(t *testing.T) {
	tests := []struct {
		name     string
		options  ServiceOptions
		errorMsg string
	}{
		{
			name:    "path source",
			options: ServiceOptions{DenySource: "/internal/proxy/deny"},
		},
		{
			name:    "absolute URL source",
			options: ServiceOptions{DenySource: "https://config.internal/deny"},
		},
		{
			name:     "interval requires a source",
			options:  ServiceOptions{DenyInterval: time.Minute},
			errorMsg: "deny-interval requires deny-source",
		},
		{
			name:     "source must be a path or URL",
			options:  ServiceOptions{DenySource: "deny.json"},
			errorMsg: "deny-source must be a path or an http(s) URL",
		},
		{
			name:     "URL source needs a hostname",
			options:  ServiceOptions{DenySource: "http://:8080/deny"},
			errorMsg: "deny-source must be a path or an http(s) URL",
		},
		{
			name:     "interval below the minimum",
			options:  ServiceOptions{DenySource: "/deny", DenyInterval: 5 * time.Second},
			errorMsg: "deny-interval must be at least 10s",
		},
		{
			name:    "interval at the minimum",
			options: ServiceOptions{DenySource: "/deny", DenyInterval: MinDenyInterval},
		},
		{
			name:     "client-ip-header requires trusted-proxy",
			options:  ServiceOptions{DenySource: "/deny", ClientIPHeader: "CF-Connecting-IP"},
			errorMsg: "requires trusted-proxy",
		},
		{
			name:    "trusted-proxy is meaningful with a deny source alone",
			options: ServiceOptions{DenySource: "/deny", TrustedProxies: []string{"10.0.0.0/8"}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.options.Validate()
			if tt.errorMsg != "" {
				require.ErrorContains(t, err, tt.errorMsg)
				assert.ErrorIs(t, err, ErrServiceOptionsInvalid)
				return
			}
			require.NoError(t, err)
		})
	}
}

func testDynamicDenyManager(t testing.TB, config DynamicDenyConfig) (*DynamicDenyManager, *fakeResolver) {
	t.Helper()

	if config.StatePath == "" {
		config.StatePath = filepath.Join(t.TempDir(), "dynamic-deny.state")
	}

	resolver := &fakeResolver{services: map[string]*Service{
		"service1": {name: "service1"},
		"service2": {name: "service2"},
	}}
	dm := NewDynamicDenyManager(config, resolver)

	// Stop the pollers before the state file's TempDir is removed.
	t.Cleanup(dm.Stop)

	return dm, resolver
}

const (
	testDenySourcePayload = `{"rules": [
	  {"hosts": ["shop.example", "store.example"], "networks": ["203.0.113.0/24"]},
	  {"networks": ["198.51.100.7", "2001:db8:1::/48"]}
	]}`

	testDenySourceUnreachable = "http://127.0.0.1:1/unreachable"
)

// testDenySource serves a deny document that the test can change, recording
// the If-None-Match header of every request. It answers 304 when the request
// names the current ETag.
type testDenySource struct {
	*httptest.Server

	mu       sync.Mutex
	payload  string
	etag     string
	status   int
	requests []string
}

func newTestDenySource(t testing.TB, payload, etag string) *testDenySource {
	t.Helper()

	source := &testDenySource{payload: payload, etag: etag}
	source.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		source.mu.Lock()
		defer source.mu.Unlock()

		source.requests = append(source.requests, r.Header.Get("If-None-Match"))
		if source.status != 0 {
			w.WriteHeader(source.status)
			return
		}
		if source.etag != "" && r.Header.Get("If-None-Match") == source.etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		if source.etag != "" {
			w.Header().Set("ETag", source.etag)
		}
		fmt.Fprint(w, source.payload)
	}))
	t.Cleanup(source.Close)

	return source
}

func (s *testDenySource) serve(payload, etag string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.payload, s.etag = payload, etag
}

func (s *testDenySource) fail(status int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.status = status
}

func (s *testDenySource) lastIfNoneMatch() string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.requests[len(s.requests)-1]
}

func testDenies(service *Service, addr, host string) bool {
	return service.dynamicDenyRules.Load().denies(netip.MustParseAddr(addr), host)
}

func TestDynamicDenyManager_FirstPollAppliesAndNotModifiedKeeps(t *testing.T) {
	tracker := installFakeTracker(t)
	source := newTestDenySource(t, testDenySourcePayload, `"v1"`)
	dm, resolver := testDynamicDenyManager(t, DynamicDenyConfig{})

	dm.ServiceDeployed("service1", ServiceOptions{DenySource: source.URL})
	service := resolver.serviceForName("service1")

	require.Eventually(t, func() bool {
		return service.dynamicDenyRules.Load() != nil
	}, 5*time.Second, 10*time.Millisecond)

	assert.True(t, testDenies(service, "203.0.113.9", "store.example"))
	assert.False(t, testDenies(service, "203.0.113.9", "blog.example"))
	assert.True(t, testDenies(service, "198.51.100.7", "blog.example"))
	assert.True(t, testDenies(service, "2001:db8:1::9", "blog.example"))

	hosts, networks := tracker.denyRulesSize("service1")
	assert.Equal(t, 2, hosts)
	assert.Equal(t, 3, networks)
	assert.Equal(t, 1, tracker.denyPollCount("service1", "applied"))

	// The next poll names the ETag, gets a 304, and the rules stay.
	dm.sources["service1"].poll()

	assert.Equal(t, `"v1"`, source.lastIfNoneMatch())
	assert.True(t, testDenies(service, "203.0.113.9", "store.example"))
	assert.Equal(t, 1, tracker.denyPollCount("service1", "applied"))
}

func TestDynamicDenyManager_RejectsAWholePayloadWithOneBadRule(t *testing.T) {
	tests := []struct {
		name    string
		payload string
	}{
		{"one invalid network", `{"rules": [{"networks": ["203.0.113.0/24"]}, {"networks": ["not-an-ip"]}]}`},
		{"an unknown key", `{"rules": [{"networks": ["203.0.113.0/24"], "host": ["shop.example"]}]}`},
		{"no rules key", `{"deny": []}`},
		{"a null rules key", `{"rules": null}`},
		{"an empty hosts list", `{"rules": [{"hosts": [], "networks": ["203.0.113.0/24"]}]}`},
		{"a default route", `{"rules": [{"networks": ["0.0.0.0/0"]}]}`},
		{"not JSON", `<html>`},
		// A valid document but for its size: only the limit refuses it.
		{"too large", `{"rules": []}` + strings.Repeat(" ", MaxDenyRulesDocumentSize)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tracker := installFakeTracker(t)
			source := newTestDenySource(t, testDenySourcePayload, `"v1"`)
			dm, resolver := testDynamicDenyManager(t, DynamicDenyConfig{})

			dm.ServiceDeployed("service1", ServiceOptions{DenySource: source.URL})
			service := resolver.serviceForName("service1")
			require.Eventually(t, func() bool {
				return tracker.denyPollCount("service1", "applied") == 1
			}, 5*time.Second, 10*time.Millisecond)

			source.serve(tt.payload, `"v2"`)
			dm.sources["service1"].poll()

			// The last good rules keep serving, the poll counts as rejected...
			assert.True(t, testDenies(service, "203.0.113.9", "shop.example"))
			assert.Equal(t, 1, tracker.denyPollCount("service1", "rejected"))
			assert.Equal(t, 1, tracker.denyPollCount("service1", "applied"))

			// ...and the next poll offers the last good ETag, not the rejected
			// one, so the fixed payload is fetched rather than 304ed.
			dm.sources["service1"].poll()
			assert.Equal(t, `"v1"`, source.lastIfNoneMatch())
		})
	}
}

func TestDynamicDenyManager_ExplicitEmptyRulesClear(t *testing.T) {
	tracker := installFakeTracker(t)
	source := newTestDenySource(t, testDenySourcePayload, "")
	dm, resolver := testDynamicDenyManager(t, DynamicDenyConfig{})

	dm.ServiceDeployed("service1", ServiceOptions{DenySource: source.URL})
	service := resolver.serviceForName("service1")
	require.Eventually(t, func() bool {
		return service.dynamicDenyRules.Load() != nil
	}, 5*time.Second, 10*time.Millisecond)

	source.serve(`{"rules": []}`, "")
	dm.sources["service1"].poll()

	assert.Nil(t, service.dynamicDenyRules.Load())
	hosts, networks := tracker.denyRulesSize("service1")
	assert.Zero(t, hosts)
	assert.Zero(t, networks)
	assert.Equal(t, 2, tracker.denyPollCount("service1", "applied"))
}

func TestDynamicDenyManager_FailedPollsKeepTheLastGoodRules(t *testing.T) {
	tracker := installFakeTracker(t)
	source := newTestDenySource(t, testDenySourcePayload, "")
	dm, resolver := testDynamicDenyManager(t, DynamicDenyConfig{})

	dm.ServiceDeployed("service1", ServiceOptions{DenySource: source.URL})
	service := resolver.serviceForName("service1")
	require.Eventually(t, func() bool {
		return service.dynamicDenyRules.Load() != nil
	}, 5*time.Second, 10*time.Millisecond)

	// A source answering 500, then gone altogether, for several intervals.
	poller := dm.sources["service1"]
	source.fail(http.StatusInternalServerError)
	poller.poll()
	poller.poll()
	source.Close()
	poller.poll()

	assert.True(t, testDenies(service, "203.0.113.9", "shop.example"))
	assert.Equal(t, 3, tracker.denyPollCount("service1", "error"))
	assert.Zero(t, tracker.denyPollCount("service1", "rejected"))
}

func TestDynamicDenyManager_SupersededPollerCannotApply(t *testing.T) {
	dm, resolver := testDynamicDenyManager(t, DynamicDenyConfig{})

	dm.ServiceDeployed("service1", ServiceOptions{DenySource: testDenySourceUnreachable + "/old"})
	oldPoller := dm.sources["service1"]

	dm.ServiceDeployed("service1", ServiceOptions{DenySource: testDenySourceUnreachable + "/new"})

	require.NoError(t, dm.applyPayload("service1", oldPoller, strings.NewReader(testDenySourcePayload)))
	assert.Nil(t, resolver.serviceForName("service1").dynamicDenyRules.Load())
}

func TestDynamicDenyManager_UnknownServiceIsIgnored(t *testing.T) {
	dm, _ := testDynamicDenyManager(t, DynamicDenyConfig{})

	dm.ServiceDeployed("gone", ServiceOptions{DenySource: testDenySourceUnreachable})
	require.NoError(t, dm.applyPayload("gone", dm.sources["gone"], strings.NewReader(testDenySourcePayload)))
}

func TestDynamicDenyManager_SourceChangeDropsTheETagAndKeepsTheRules(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "dynamic-deny.state")

	dm, _ := testDynamicDenyManager(t, DynamicDenyConfig{StatePath: statePath})
	dm.ServiceDeployed("service1", ServiceOptions{DenySource: testDenySourceUnreachable + "/old"})
	dm.sources["service1"].SeedETag(`"v1"`)
	require.NoError(t, dm.applyPayload("service1", dm.sources["service1"], strings.NewReader(testDenySourcePayload)))
	dm.Stop()

	// Same source: the persisted ETag is seeded.
	dm2, _ := testDynamicDenyManager(t, DynamicDenyConfig{StatePath: statePath})
	dm2.ServiceDeployed("service1", ServiceOptions{DenySource: testDenySourceUnreachable + "/old"})
	assert.Equal(t, `"v1"`, dm2.sources["service1"].ETag())
	dm2.Stop()

	// A different source never sees the old ETag, but the rules keep serving.
	dm3, resolver3 := testDynamicDenyManager(t, DynamicDenyConfig{StatePath: statePath})
	dm3.ServiceDeployed("service1", ServiceOptions{DenySource: testDenySourceUnreachable + "/new"})
	assert.Empty(t, dm3.sources["service1"].ETag())
	assert.True(t, testDenies(resolver3.serviceForName("service1"), "203.0.113.9", "shop.example"))
}

func TestDynamicDenyManager_StateSurvivesARestart(t *testing.T) {
	tracker := installFakeTracker(t)
	statePath := filepath.Join(t.TempDir(), "dynamic-deny.state")

	dm, _ := testDynamicDenyManager(t, DynamicDenyConfig{StatePath: statePath})
	dm.ServiceDeployed("service1", ServiceOptions{DenySource: testDenySourceUnreachable})
	require.NoError(t, dm.applyPayload("service1", dm.sources["service1"], strings.NewReader(testDenySourcePayload)))
	dm.Stop()

	// Forget the first manager's gauges: the sizes below come from the restore.
	tracker.mu.Lock()
	tracker.denyRulesSizes = map[string][2]int{}
	tracker.mu.Unlock()

	dm2, resolver2 := testDynamicDenyManager(t, DynamicDenyConfig{StatePath: statePath})
	dm2.ServiceDeployed("service1", ServiceOptions{DenySource: testDenySourceUnreachable})

	assert.True(t, testDenies(resolver2.serviceForName("service1"), "203.0.113.9", "shop.example"))

	hosts, networks := tracker.denyRulesSize("service1")
	assert.Equal(t, 2, hosts)
	assert.Equal(t, 3, networks)
}

// The state file is only ever written with rules that compiled; one that no
// longer does (hand-edited, or limits that changed between versions) cannot
// serve. Its ETag goes with it, or the source would answer the first poll with
// a 304 and the rules would never come back.
func TestDynamicDenyManager_StateThatNoLongerCompilesIsDroppedWithItsETag(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "dynamic-deny.state")
	state := `{"services": {"service1": {"rules": [{"networks": ["not-an-ip"]}], "etag": "\"v1\"", "source": "` +
		testDenySourceUnreachable + `"}}}`
	require.NoError(t, os.WriteFile(statePath, []byte(state), 0600))

	dm, resolver := testDynamicDenyManager(t, DynamicDenyConfig{StatePath: statePath})
	dm.ServiceDeployed("service1", ServiceOptions{DenySource: testDenySourceUnreachable})

	assert.Nil(t, resolver.serviceForName("service1").dynamicDenyRules.Load())
	assert.Empty(t, dm.sources["service1"].ETag())
}

func TestDynamicDenyManager_RedeployWithoutSourceDropsRulesAndState(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "dynamic-deny.state")
	tracker := installFakeTracker(t)
	dm, resolver := testDynamicDenyManager(t, DynamicDenyConfig{StatePath: statePath})

	dm.ServiceDeployed("service1", ServiceOptions{DenySource: testDenySourceUnreachable})
	require.NoError(t, dm.applyPayload("service1", dm.sources["service1"], strings.NewReader(testDenySourcePayload)))
	dm.ServiceDeployed("service2", ServiceOptions{DenySource: testDenySourceUnreachable})
	require.NoError(t, dm.applyPayload("service2", dm.sources["service2"], strings.NewReader(testDenySourcePayload)))

	dm.ServiceDeployed("service1", ServiceOptions{})

	assert.Nil(t, resolver.serviceForName("service1").dynamicDenyRules.Load())
	assert.NotNil(t, resolver.serviceForName("service2").dynamicDenyRules.Load())
	hosts, networks := tracker.denyRulesSize("service1")
	assert.Zero(t, hosts)
	assert.Zero(t, networks)

	data, err := os.ReadFile(statePath)
	require.NoError(t, err)
	assert.NotContains(t, string(data), `"service1"`)
	assert.Contains(t, string(data), `"service2"`)

	// A restart does not bring the dropped rules back.
	dm.Stop()
	dm2, resolver2 := testDynamicDenyManager(t, DynamicDenyConfig{StatePath: statePath})
	dm2.ServiceDeployed("service1", ServiceOptions{DenySource: testDenySourceUnreachable})
	assert.Nil(t, resolver2.serviceForName("service1").dynamicDenyRules.Load())
}

func TestDynamicDenyManager_ServiceRemovedStopsPolling(t *testing.T) {
	dm, resolver := testDynamicDenyManager(t, DynamicDenyConfig{})

	dm.ServiceDeployed("service1", ServiceOptions{DenySource: testDenySourceUnreachable})
	require.NoError(t, dm.applyPayload("service1", dm.sources["service1"], strings.NewReader(testDenySourcePayload)))
	require.True(t, dm.HasSources())

	dm.ServiceRemoved("service1")

	assert.Nil(t, resolver.serviceForName("service1").dynamicDenyRules.Load())
	assert.False(t, dm.HasSources())
}

func TestDynamicDenyManager_SendsTheSourceToken(t *testing.T) {
	received := make(chan string, 1)
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case received <- r.Header.Get("Authorization"):
		default:
		}
		fmt.Fprint(w, `{"rules": []}`)
	}))
	t.Cleanup(source.Close)

	dm, _ := testDynamicDenyManager(t, DynamicDenyConfig{SourceToken: "deny-secret"})
	dm.ServiceDeployed("service1", ServiceOptions{DenySource: source.URL})

	select {
	case got := <-received:
		assert.Equal(t, "Bearer deny-secret", got)
	case <-time.After(5 * time.Second):
		t.Fatal("the source was never polled")
	}
}

func TestDynamicDenyManager_RefreshNudgePollsNow(t *testing.T) {
	tracker := installFakeTracker(t)
	source := newTestDenySource(t, testDenySourcePayload, `"v1"`)
	dm, resolver := testDynamicDenyManager(t, DynamicDenyConfig{RefreshToken: "refresh-secret"})

	dm.ServiceDeployed("service1", ServiceOptions{DenySource: source.URL, DenyInterval: time.Hour})
	service := resolver.serviceForName("service1")
	require.Eventually(t, func() bool {
		return tracker.denyPollCount("service1", "applied") == 1
	}, 5*time.Second, 10*time.Millisecond)

	handler := dm.WrapHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	}))
	send := func(method, token string) int {
		req := httptest.NewRequest(method, denyRefreshPath, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w.Result().StatusCode
	}

	source.serve(`{"rules": [{"hosts": ["store.example"], "networks": ["192.0.2.0/24"]}]}`, `"v2"`)

	assert.Equal(t, http.StatusMethodNotAllowed, send(http.MethodGet, "refresh-secret"))
	assert.Equal(t, http.StatusUnauthorized, send(http.MethodPost, "wrong-token"))
	assert.Equal(t, http.StatusAccepted, send(http.MethodPost, "refresh-secret"))

	require.Eventually(t, func() bool {
		return testDenies(service, "192.0.2.1", "store.example")
	}, 5*time.Second, 10*time.Millisecond)
	assert.False(t, testDenies(service, "203.0.113.9", "shop.example"))

	assert.Equal(t, http.StatusTooManyRequests, send(http.MethodPost, "refresh-secret"))

	// Other paths fall through.
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/anything", nil))
	assert.Equal(t, http.StatusTeapot, w.Result().StatusCode)
}

func TestDynamicDenyManager_RefreshNudgeHiddenUnlessConfigured(t *testing.T) {
	tests := []struct {
		name   string
		token  string
		source bool
	}{
		{"no refresh token", "", true},
		{"no deny source", "refresh-secret", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dm, _ := testDynamicDenyManager(t, DynamicDenyConfig{RefreshToken: tt.token})
			if tt.source {
				dm.ServiceDeployed("service1", ServiceOptions{DenySource: testDenySourceUnreachable})
			}

			handler := dm.WrapHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
			for _, method := range []string{http.MethodPost, http.MethodGet} {
				req := httptest.NewRequest(method, denyRefreshPath, nil)
				req.Header.Set("Authorization", "Bearer refresh-secret")
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, req)
				assert.Equal(t, http.StatusNotFound, w.Result().StatusCode, method)
			}
		})
	}
}

// A body cut off mid-read is a failed poll, not a document the app published:
// it counts as an error, and the rules and the ETag stay as they were.
func TestDynamicDenyManager_TruncatedBodyCountsAsAnError(t *testing.T) {
	tracker := installFakeTracker(t)
	source := newTestDenySource(t, testDenySourcePayload, "")
	dm, resolver := testDynamicDenyManager(t, DynamicDenyConfig{})

	// A live source, so the background poller adds no errors of its own.
	dm.ServiceDeployed("service1", ServiceOptions{DenySource: source.URL})
	require.Eventually(t, func() bool {
		return tracker.denyPollCount("service1", "applied") == 1
	}, 5*time.Second, 10*time.Millisecond)

	body := io.MultiReader(strings.NewReader(`{"rules": [`), iotest.ErrReader(io.ErrUnexpectedEOF))
	require.Error(t, dm.applyPayload("service1", dm.sources["service1"], body))

	assert.True(t, testDenies(resolver.serviceForName("service1"), "203.0.113.9", "shop.example"))
	assert.Equal(t, 1, tracker.denyPollCount("service1", "error"))
	assert.Zero(t, tracker.denyPollCount("service1", "rejected"))
}

func TestDynamicDenyManager_UnusableStateFiles(t *testing.T) {
	tests := []struct {
		name  string
		write func(t *testing.T, path string)
	}{
		{"corrupt JSON", func(t *testing.T, path string) {
			require.NoError(t, os.WriteFile(path, []byte(`{"services": {`), 0600))
		}},
		{"a null entry", func(t *testing.T, path string) {
			require.NoError(t, os.WriteFile(path, []byte(`{"services": {"service1": null}}`), 0600))
		}},
		{"a path that cannot be read as a file", func(t *testing.T, path string) {
			require.NoError(t, os.Mkdir(path, 0700))
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			statePath := filepath.Join(t.TempDir(), "dynamic-deny.state")
			tt.write(t, statePath)

			// Nothing restored, and the source still applies on its first poll.
			source := newTestDenySource(t, testDenySourcePayload, "")
			dm, resolver := testDynamicDenyManager(t, DynamicDenyConfig{StatePath: statePath})
			dm.ServiceDeployed("service1", ServiceOptions{DenySource: source.URL})

			service := resolver.serviceForName("service1")
			require.Eventually(t, func() bool {
				return service.dynamicDenyRules.Load() != nil
			}, 5*time.Second, 10*time.Millisecond)
		})
	}
}

// A redeploy that changes a service's source rewrites its state entry while
// another service's poll may be saving the state file. The test calls
// saveState directly rather than through a poll; -race catches the race, and
// the assertions catch an entry lost or clobbered on the way.
func TestDynamicDenyManager_RedeployWhileSavingDoesNotRace(t *testing.T) {
	dm, _ := testDynamicDenyManager(t, DynamicDenyConfig{})
	dm.ServiceDeployed("service1", ServiceOptions{DenySource: testDenySourceUnreachable + "/a"})
	// An ETag from the first source, so dropping it on the change is observable.
	dm.sources["service1"].SeedETag(`"v1"`)
	require.NoError(t, dm.applyPayload("service1", dm.sources["service1"], strings.NewReader(testDenySourcePayload)))
	require.Equal(t, `"v1"`, dm.states["service1"].ETag)

	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 50 {
			dm.saveState()
		}
	}()

	for i := range 50 {
		dm.ServiceDeployed("service1", ServiceOptions{DenySource: fmt.Sprintf("%s/%d", testDenySourceUnreachable, i)})
	}
	<-done

	dm.mu.Lock()
	state := dm.states["service1"]
	dm.mu.Unlock()

	require.NotNil(t, state)
	assert.Equal(t, testDenySourceUnreachable+"/49", state.Source)
	assert.NotEmpty(t, state.Rules, "a source change keeps the last good rules")
	assert.Empty(t, state.ETag, "a source change drops the old source's ETag")
}

func TestServer_MountsTheDenyRefreshNudge(t *testing.T) {
	router := testRouter(t)
	dm := NewDynamicDenyManager(DynamicDenyConfig{
		StatePath:    filepath.Join(t.TempDir(), "dynamic-deny.state"),
		RefreshToken: "refresh-secret",
	}, router)
	t.Cleanup(dm.Stop)
	router.SetDynamicDenyManager(dm)
	dm.ServiceDeployed("service1", ServiceOptions{DenySource: testDenySourceUnreachable})

	server := &Server{config: &Config{}, router: router}
	handler := server.buildHandler(TraceContextOff)

	req := httptest.NewRequest(http.MethodPost, denyRefreshPath, nil)
	req.Header.Set("Authorization", "Bearer refresh-secret")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	assert.Equal(t, http.StatusAccepted, w.Result().StatusCode)
}
