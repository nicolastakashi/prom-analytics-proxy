package ingester

import (
	"context"

	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
)

type mockUsageProvider struct{ MockDBProvider }

func buildGaugeMetric(name string, n int) *metricspb.Metric {
	dps := make([]*metricspb.NumberDataPoint, 0, n)
	for i := 0; i < n; i++ {
		dps = append(dps, &metricspb.NumberDataPoint{Attributes: []*commonpb.KeyValue{}})
	}
	return &metricspb.Metric{
		Name: name,
		Data: &metricspb.Metric_Gauge{Gauge: &metricspb.Gauge{DataPoints: dps}},
	}
}

func buildExportRequest(metrics ...*metricspb.Metric) *colmetricspb.ExportMetricsServiceRequest {
	return &colmetricspb.ExportMetricsServiceRequest{
		ResourceMetrics: []*metricspb.ResourceMetrics{
			{
				Resource:     &resourcepb.Resource{Attributes: []*commonpb.KeyValue{{Key: "service.name", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "default"}}}}},
				ScopeMetrics: []*metricspb.ScopeMetrics{{Metrics: metrics}},
			},
		},
	}
}

type captureExporter struct {
	captured *colmetricspb.ExportMetricsServiceRequest
	closed   bool
}

func (c *captureExporter) Export(ctx context.Context, req *colmetricspb.ExportMetricsServiceRequest) error {
	c.captured = req
	return nil
}
func (c *captureExporter) Close() error {
	c.closed = true
	return nil
}

// forwardedNames returns the names of the metrics exp forwarded, in order;
// nil when it forwarded none.
func forwardedNames(exp *captureExporter) []string {
	var names []string
	for _, rm := range exp.captured.GetResourceMetrics() {
		for _, sm := range rm.GetScopeMetrics() {
			for _, m := range sm.GetMetrics() {
				names = append(names, m.GetName())
			}
		}
	}
	return names
}
