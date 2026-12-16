package metrics

import (
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The polled sources' series, read back from what a scrape would see: the
// fake tracker in the server tests proves the calls, this proves where they
// land.
func TestPrometheusTracker_DynamicSourceMetrics(t *testing.T) {
	Enable()

	tests := []struct {
		metric string
		labels map[string]string
		want   float64
	}{
		{"kamal_proxy_dynamic_deny_rules_size", map[string]string{"service": "deny-svc", "dimension": "hosts"}, 2},
		{"kamal_proxy_dynamic_deny_rules_size", map[string]string{"service": "deny-svc", "dimension": "networks"}, 3},
		{"kamal_proxy_dynamic_deny_polls_total", map[string]string{"service": "deny-svc", "outcome": "applied"}, 2},
		{"kamal_proxy_dynamic_deny_polls_total", map[string]string{"service": "deny-svc", "outcome": "rejected"}, 1},
		{"kamal_proxy_denials_total", map[string]string{"service": "deny-svc", "rule": "network"}, 1},
		{"kamal_proxy_dynamic_redirect_map_size", map[string]string{"service": "redirect-svc", "dimension": "hosts"}, 4},
		{"kamal_proxy_dynamic_redirect_map_size", map[string]string{"service": "redirect-svc", "dimension": "rules"}, 5},
		{"kamal_proxy_dynamic_redirect_polls_total", map[string]string{"service": "redirect-svc", "outcome": "applied"}, 1},
		{"kamal_proxy_dynamic_redirects_total", map[string]string{"service": "redirect-svc", "status": "301"}, 1},
	}

	// Counters live in the process-wide registry, so -count=N sees the earlier
	// runs' totals: they are checked by how much they moved.
	before := make([]float64, len(tests))
	for i, tt := range tests {
		before[i], _ = testSeriesValue(t, tt.metric, tt.labels)
	}

	Tracker.SetDynamicDenyRules("deny-svc", 2, 3)
	Tracker.TrackDynamicDenyPoll("deny-svc", "applied")
	Tracker.TrackDynamicDenyPoll("deny-svc", "applied")
	Tracker.TrackDynamicDenyPoll("deny-svc", "rejected")
	Tracker.TrackDenial("deny-svc", "network")

	Tracker.SetDynamicRedirects("redirect-svc", 4, 5)
	Tracker.TrackDynamicRedirectPoll("redirect-svc", "applied")
	Tracker.TrackDynamicRedirect("redirect-svc", 301)

	for i, tt := range tests {
		t.Run(tt.metric+"/"+tt.labels["service"]+"/"+labelSuffix(tt.labels), func(t *testing.T) {
			value, found := testSeriesValue(t, tt.metric, tt.labels)
			require.True(t, found, "no %s series with %v", tt.metric, tt.labels)

			if strings.HasSuffix(tt.metric, "_total") {
				assert.Equal(t, tt.want, value-before[i])
			} else {
				assert.Equal(t, tt.want, value)
			}
		})
	}
}

func labelSuffix(labels map[string]string) string {
	for _, key := range []string{"dimension", "outcome", "rule", "status"} {
		if value, ok := labels[key]; ok {
			return value
		}
	}
	return ""
}

// testSeriesValue reads one gauge or counter series by its exact label set.
func testSeriesValue(t *testing.T, name string, labels map[string]string) (float64, bool) {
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
				return gauge.GetValue(), true
			}
			return metric.GetCounter().GetValue(), true
		}
	}

	return 0, false
}
