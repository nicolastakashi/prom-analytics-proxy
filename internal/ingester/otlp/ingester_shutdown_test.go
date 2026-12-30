package otlp

import (
	"context"
	"testing"

	"github.com/nicolastakashi/prom-analytics-proxy/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// closeRecordingUsageCache is a MetricUsageCache that records whether Close ran.
type closeRecordingUsageCache struct {
	closed bool
}

func (c *closeRecordingUsageCache) GetStates(context.Context, []string) (map[string]MetricUsageState, error) {
	return map[string]MetricUsageState{}, nil
}

func (c *closeRecordingUsageCache) SetStates(context.Context, map[string]MetricUsageState) error {
	return nil
}

func (c *closeRecordingUsageCache) Close() error {
	c.closed = true
	return nil
}

// TestRun_ListenFailureClosesUsageCache verifies that a listen failure, which
// happens after NewOtlpIngester has created the usage cache, still closes the
// usage cache so its Redis client is not leaked.
func TestRun_ListenFailureClosesUsageCache(t *testing.T) {
	cfg := &config.Config{}
	cfg.Ingester.OTLP.ListenAddress = "invalid-address"
	ing, err := NewOtlpIngester(cfg, &fakeStore{})
	require.NoError(t, err)

	usage := &closeRecordingUsageCache{}
	ing.SetMetricCache(usage)

	require.Error(t, ing.Run(context.Background()))
	assert.True(t, usage.closed)
}
