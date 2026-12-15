package otlp

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"
)

// findSeries returns the series of the metric named name whose labels are
// exactly labels, from the default registry; nil when there is none.
func findSeries(t *testing.T, name string, labels map[string]string) *dto.Metric {
	t.Helper()
	mfs, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
	series:
		for _, m := range mf.GetMetric() {
			if len(m.GetLabel()) != len(labels) {
				continue
			}
			for _, lp := range m.GetLabel() {
				if labels[lp.GetName()] != lp.GetValue() {
					continue series
				}
			}
			return m
		}
	}
	return nil
}

// metricValue returns the value of the counter or gauge named name whose
// labels are exactly labels, from the default registry; 0 when there is no
// such series.
func metricValue(t *testing.T, name string, labels map[string]string) float64 {
	t.Helper()
	m := findSeries(t, name, labels)
	switch {
	case m == nil:
		return 0
	case m.GetGauge() != nil:
		return m.GetGauge().GetValue()
	default:
		return m.GetCounter().GetValue()
	}
}

// metricSeriesExists reports whether the default registry has a series of
// the metric named name whose labels are exactly labels.
func metricSeriesExists(t *testing.T, name string, labels map[string]string) bool {
	t.Helper()
	return findSeries(t, name, labels) != nil
}

// histogramCount returns the observation count of the label-less histogram
// named name in the default registry; 0 when there is none.
func histogramCount(t *testing.T, name string) uint64 {
	t.Helper()
	return findSeries(t, name, map[string]string{}).GetHistogram().GetSampleCount()
}
