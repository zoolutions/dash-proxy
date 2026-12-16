package server

import (
	"fmt"
	"io"
	"log/slog"
	"sync"
	"time"

	"github.com/basecamp/kamal-proxy/internal/metrics"
)

const (
	// DefaultDenyInterval is how often a deny source is polled when no
	// interval is configured.
	DefaultDenyInterval = 5 * time.Minute

	// MinDenyInterval protects the app from being hammered by polls.
	MinDenyInterval = 10 * time.Second
)

// DynamicDenyConfig configures the polled deny rules subsystem.
type DynamicDenyConfig struct {
	// StatePath is where the last good documents are persisted, so a restart
	// refuses what it refused before the application is up.
	StatePath string

	// RefreshToken authorizes POST /.kamal-proxy/deny/refresh. Empty disables
	// the endpoint.
	RefreshToken string

	// SourceToken, when set, is sent as a bearer token with deny source polls.
	SourceToken string
}

// DynamicDenyManager polls each service's --deny-source for a deny rules
// document and hands the compiled rules to the service. It mirrors
// DynamicRedirectManager with one difference that matters: a payload is
// applied whole or not at all. A skipped deny rule is a block that silently
// lapsed, so one invalid rule rejects the document and the last good rules
// keep serving.
type DynamicDenyManager struct {
	config   DynamicDenyConfig
	resolver serviceResolver

	mu          sync.Mutex
	sources     map[string]*sourcePoller
	hosts       map[string]string // service -> Host header for path-mode polls
	states      map[string]*serviceDenyState
	counts      map[string][2]int // service -> {hosts, networks} last installed
	lastRefresh time.Time

	// saveLock serializes state writes: concurrent polls share one temp file
	// path, and interleaved writers would tear it despite the atomic rename.
	saveLock sync.Mutex
}

func NewDynamicDenyManager(config DynamicDenyConfig, resolver serviceResolver) *DynamicDenyManager {
	dm := &DynamicDenyManager{
		config:   config,
		resolver: resolver,
		sources:  make(map[string]*sourcePoller),
		hosts:    make(map[string]string),
		states:   make(map[string]*serviceDenyState),
		counts:   make(map[string][2]int),
	}

	dm.loadState()

	return dm
}

// Stop shuts down the pollers and persists state.
func (dm *DynamicDenyManager) Stop() {
	for _, source := range dm.allSources() {
		source.Stop()
	}

	dm.saveState()
}

// ServiceDeployed reconciles a service's deny source after a deploy. A service
// without a source has any previous source removed and its polled rules and
// state dropped.
func (dm *DynamicDenyManager) ServiceDeployed(name string, options ServiceOptions) {
	if options.DenySource == "" {
		dm.ServiceRemoved(name)
		return
	}

	host := ""
	if options.HasConfiguredHosts() {
		host = options.Hosts[0]
	}

	dm.mu.Lock()

	previous := dm.sources[name]
	dm.hosts[name] = host

	// A copy, installed whole below: saveState marshals the entries after
	// releasing the lock, so an entry is never changed in place.
	var state serviceDenyState
	if current := dm.states[name]; current != nil {
		state = *current
	}

	// The persisted rules keep serving across a source change, but the ETag
	// belongs to the old resource: the new source could answer 304 to a tag
	// it never issued and freeze the old rules in place.
	if state.Source != options.DenySource {
		state.ETag = ""
		state.Source = options.DenySource
	}

	compiled, err := compileDenyRules(state.Rules)
	if err != nil {
		// Only rules that compiled are ever saved, so this is a hand-edited
		// file or limits that changed between versions. The ETag goes too:
		// a 304 to it would keep the rules away until the document changed.
		slog.Error("Dropping persisted deny rules that no longer compile; the first poll restores them",
			"service", name, "error", err)
		state.Rules = nil
		state.ETag = ""
		compiled = nil
	}
	dm.states[name] = &state

	interval := options.DenyInterval
	if interval == 0 {
		interval = DefaultDenyInterval
	}

	// The closure captures the poller so applyPayload can refuse a payload
	// from a superseded poller: an in-flight poll from the previous
	// deployment must not overwrite the new source's rules.
	var source *sourcePoller
	source = newSourcePoller(sourcePollerConfig{
		Service:     name,
		Kind:        "deny source",
		Source:      options.DenySource,
		Interval:    interval,
		Token:       dm.config.SourceToken,
		Endpoint:    dm.endpointFor(name),
		OnBody:      func(body io.Reader) error { return dm.applyPayload(name, source, body) },
		OnPollError: func() { metrics.Tracker.TrackDynamicDenyPoll(name, "error") },
	})
	source.SeedETag(state.ETag)
	dm.sources[name] = source

	persisted := len(state.Rules)
	dm.mu.Unlock()

	if previous != nil {
		previous.Stop()
	}

	// Enforce the persisted rules now; the first poll reconciles.
	if compiled != nil {
		dm.install(name, compiled)
	}

	source.Start()

	slog.Info("Deny source configured", "service", name, "source", options.DenySource, "persisted_rules", persisted)
}

// ServiceRemoved stops a service's poller and drops its polled rules and their
// persisted state.
func (dm *DynamicDenyManager) ServiceRemoved(name string) {
	dm.mu.Lock()
	source := dm.sources[name]
	state := dm.states[name]
	delete(dm.sources, name)
	delete(dm.hosts, name)
	delete(dm.states, name)
	delete(dm.counts, name)
	dm.mu.Unlock()

	if source == nil && state == nil {
		return
	}

	if source != nil {
		source.Stop()
	}

	if service := dm.resolver.serviceForName(name); service != nil {
		service.SetDynamicDenyRules(nil)
	}
	metrics.Tracker.SetDynamicDenyRules(name, 0, 0)

	dm.saveState()

	slog.Info("Deny source removed", "service", name)
}

// RefreshAll triggers an immediate re-poll of every deny source and returns
// how many were nudged.
func (dm *DynamicDenyManager) RefreshAll() int {
	sources := dm.allSources()
	for _, source := range sources {
		source.Refresh()
	}

	return len(sources)
}

// HasSources reports whether any service has a deny source configured.
func (dm *DynamicDenyManager) HasSources() bool {
	dm.mu.Lock()
	defer dm.mu.Unlock()

	return len(dm.sources) > 0
}

// PublishMetrics re-emits the size gauges. Rules restored from state are
// installed before the metrics endpoint exists, so run.go calls this once the
// server is up.
func (dm *DynamicDenyManager) PublishMetrics() {
	dm.mu.Lock()
	counts := make(map[string][2]int, len(dm.counts))
	for service, count := range dm.counts {
		counts[service] = count
	}
	dm.mu.Unlock()

	for service, count := range counts {
		metrics.Tracker.SetDynamicDenyRules(service, count[0], count[1])
	}
}

// Private

// applyPayload parses, compiles and installs one fetched document. Any error
// rejects it whole: the last good rules keep serving and the poller rolls its
// ETag back, so the document is fetched again rather than answered with 304s.
// {"rules": []} is a valid document that clears the rules.
func (dm *DynamicDenyManager) applyPayload(service string, from *sourcePoller, body io.Reader) error {
	reader := &readErrorRecorder{reader: body}
	rules, err := decodeDenyRules(reader)
	var compiled *hostDenyRules
	if err == nil {
		compiled, err = compileDenyRules(rules)
	}
	if err != nil {
		// A body cut off mid-read is a failed poll, not a document the app
		// published: "rejected" is what says the app is publishing bad ones.
		if reader.err != nil {
			metrics.Tracker.TrackDynamicDenyPoll(service, "error")
			return fmt.Errorf("deny-source: reading the document: %w; keeping the previous rules", reader.err)
		}
		metrics.Tracker.TrackDynamicDenyPoll(service, "rejected")
		return fmt.Errorf("deny-source: %w; keeping the previous rules", err)
	}

	// A deploy/remove race can leave an orphaned poller behind; never apply
	// rules for a service the router no longer knows.
	svc := dm.resolver.serviceForName(service)
	if svc == nil {
		slog.Debug("Ignoring deny rules update for unknown service", "service", service)
		return nil
	}

	hosts, networks := compiled.sizes()

	dm.mu.Lock()
	// A poll can complete while its poller is being replaced or removed;
	// applying it would resurrect rules for a dead deployment.
	if dm.sources[service] != from {
		dm.mu.Unlock()
		slog.Debug("Ignoring deny rules update from superseded poller", "service", service)
		return nil
	}

	dm.states[service] = &serviceDenyState{
		Rules:     rules,
		ETag:      from.ETag(),
		FetchedAt: time.Now(),
		Source:    from.config.Source,
	}
	dm.counts[service] = [2]int{hosts, networks}
	dm.mu.Unlock()

	svc.SetDynamicDenyRules(compiled)
	metrics.Tracker.SetDynamicDenyRules(service, hosts, networks)
	metrics.Tracker.TrackDynamicDenyPoll(service, "applied")

	slog.Info("Deny source updated", "service", service, "rules", len(rules), "hosts", hosts, "networks", networks)

	dm.saveState()
	return nil
}

// install hands persisted rules to their service.
func (dm *DynamicDenyManager) install(service string, compiled *hostDenyRules) {
	svc := dm.resolver.serviceForName(service)
	if svc == nil {
		return
	}

	svc.SetDynamicDenyRules(compiled)

	hosts, networks := compiled.sizes()
	dm.mu.Lock()
	dm.counts[service] = [2]int{hosts, networks}
	dm.mu.Unlock()
	metrics.Tracker.SetDynamicDenyRules(service, hosts, networks)
}

func (dm *DynamicDenyManager) allSources() []*sourcePoller {
	dm.mu.Lock()
	defer dm.mu.Unlock()

	sources := make([]*sourcePoller, 0, len(dm.sources))
	for _, source := range dm.sources {
		sources = append(sources, source)
	}

	return sources
}

// endpointFor resolves a healthy target for path-mode sources at poll time.
// The poll goes straight to it, so the rules can never refuse their own poll.
func (dm *DynamicDenyManager) endpointFor(service string) func() (string, string, error) {
	return func() (string, string, error) {
		dm.mu.Lock()
		host := dm.hosts[service]
		dm.mu.Unlock()

		svc := dm.resolver.serviceForName(service)
		if svc == nil {
			return "", "", fmt.Errorf("service %q not found", service)
		}

		lb := svc.ActiveLoadBalancer()
		if lb == nil {
			return "", "", fmt.Errorf("service %q has no active targets", service)
		}

		targets := lb.HealthyTargets()
		if len(targets) == 0 {
			return "", "", fmt.Errorf("service %q has no healthy targets", service)
		}

		return "http://" + targets[0].Address(), host, nil
	}
}

// SetDynamicDenyRules installs the rules polled from the service's deny
// source. Nil removes them.
func (s *Service) SetDynamicDenyRules(rules *hostDenyRules) {
	s.dynamicDenyRules.Store(rules)
}
