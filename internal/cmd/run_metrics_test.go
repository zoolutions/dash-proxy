package cmd

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/basecamp/kamal-proxy/internal/metrics"
	"github.com/basecamp/kamal-proxy/internal/server"
)

// recordingTracker counts deny polls; everything else is dropped.
type recordingTracker struct {
	metrics.EventTracker
	polls int
}

func (r *recordingTracker) TrackDynamicDenyPoll(service, outcome string) { r.polls++ }

// The router only exists once metrics are on, so nothing that needs it
// (restore, the dynamic managers' setters) can emit before the tracker. First
// in the file, so in a fresh test binary it is what enables Prometheus.
func TestNewRouter_EnablesMetricsBeforeTheRouterExists(t *testing.T) {
	router := newRouter(&server.Config{AlternateConfigDir: t.TempDir(), MetricsPort: 9090})
	require.NotNil(t, router)

	metrics.Tracker.SetDynamicDenyRules("svc-router", 4, 5)
	assert.Equal(t, 4.0, testGatheredValue(t, "kamal_proxy_dynamic_deny_rules_size", map[string]string{"service": "svc-router", "dimension": "hosts"}))
}

// Without a metrics port nothing is installed: a tracker already in place
// keeps receiving events.
func TestEnableMetrics_LeavesTheTrackerAloneWithoutAPort(t *testing.T) {
	fake := &recordingTracker{}
	previous := metrics.SetTracker(fake)
	t.Cleanup(func() { metrics.SetTracker(previous) })

	enableMetrics(&server.Config{})
	metrics.Tracker.TrackDynamicDenyPoll("svc-no-port", "applied")

	assert.Equal(t, 1, fake.polls)
}

// With a port, the Prometheus tracker is in place before run() restores any
// service: the first poll of each source and the sizes of restored rules
// emit before Start, and would otherwise reach the no-op tracker.
func TestEnableMetrics_InstallsThePrometheusTrackerWithAPort(t *testing.T) {
	enableMetrics(&server.Config{MetricsPort: 9090})

	metrics.Tracker.SetDynamicDenyRules("svc-enable", 2, 3)
	before := testGatheredValue(t, "kamal_proxy_dynamic_deny_polls_total", map[string]string{"service": "svc-enable", "outcome": "applied"})
	metrics.Tracker.TrackDynamicDenyPoll("svc-enable", "applied")

	assert.Equal(t, 2.0, testGatheredValue(t, "kamal_proxy_dynamic_deny_rules_size", map[string]string{"service": "svc-enable", "dimension": "hosts"}))
	assert.Equal(t, 3.0, testGatheredValue(t, "kamal_proxy_dynamic_deny_rules_size", map[string]string{"service": "svc-enable", "dimension": "networks"}))
	assert.Equal(t, before+1, testGatheredValue(t, "kamal_proxy_dynamic_deny_polls_total", map[string]string{"service": "svc-enable", "outcome": "applied"}))
}

// testGatheredValue reads one series from the default registry, 0 when absent.
func testGatheredValue(t *testing.T, name string, labels map[string]string) float64 {
	t.Helper()

	families, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)

	for _, family := range families {
		if family.GetName() != name {
			continue
		}

		for _, metric := range family.GetMetric() {
			got := map[string]string{}
			for _, label := range metric.GetLabel() {
				got[label.GetName()] = label.GetValue()
			}
			if !assert.ObjectsAreEqual(labels, got) {
				continue
			}

			if gauge := metric.GetGauge(); gauge != nil {
				return gauge.GetValue()
			}
			return metric.GetCounter().GetValue()
		}
	}

	return 0
}
