package ingester

import (
	"context"
	"fmt"
	"testing"

	"github.com/nicolastakashi/prom-analytics-proxy/api/models"
	"github.com/nicolastakashi/prom-analytics-proxy/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

// startRedis starts a Redis container for t and returns its address. Skips t
// when Docker is unavailable.
func startRedis(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "redis:7",
			ExposedPorts: []string{"6379/tcp"},
			WaitingFor:   wait.ForAll(wait.ForLog("Ready to accept connections"), wait.ForListeningPort("6379/tcp")),
		},
		Started: true,
	})
	if err != nil {
		t.Skipf("Skipping Redis container test (Docker not available): %v", err)
	}
	t.Cleanup(func() { _ = c.Terminate(context.Background()) })
	host, err := c.Host(ctx)
	require.NoError(t, err)
	port, err := c.MappedPort(ctx, "6379/tcp")
	require.NoError(t, err)
	return fmt.Sprintf("%s:%s", host, port.Port())
}

// TestNewOtlpIngester_RedisEnabledWithoutAddr_ResolvesWithoutCache verifies
// a cache that cannot be initialised is not fatal: the ingester is built and
// resolves usage from the database alone.
func TestNewOtlpIngester_RedisEnabledWithoutAddr_ResolvesWithoutCache(t *testing.T) {
	mp := &mockUsageProvider{}
	mp.On("GetSeriesMetadataByNames", mock.Anything, mock.Anything, "").Return([]models.MetricMetadata{
		{Name: "used_metric", QueryCount: 1},
		{Name: "unused_metric", IsUnused: true},
	}, nil)
	cfg := &config.Config{Ingester: config.IngesterConfig{Redis: config.RedisCacheConfig{Enabled: true}}}

	ing, err := NewOtlpIngester(cfg, mp)
	require.NoError(t, err)
	exp := &captureExporter{}
	ing.SetExporter(exp)
	_, err = ing.Export(context.Background(), buildExportRequest(buildGaugeMetric("used_metric", 1), buildGaugeMetric("unused_metric", 1)))
	require.NoError(t, err)

	assert.Equal(t, []string{"used_metric"}, forwardedNames(exp))
	mp.AssertNumberOfCalls(t, "GetSeriesMetadataByNames", 1)
}

// TestExport_LiveRedisCache_AnswersRepeatedLookupWithoutDatabase verifies
// with Redis enabled, a metric looked up once in the database is answered
// from Redis the next time.
func TestExport_LiveRedisCache_AnswersRepeatedLookupWithoutDatabase(t *testing.T) {
	addr := startRedis(t)
	mp := &mockUsageProvider{}
	mp.On("GetSeriesMetadataByNames", mock.Anything, mock.Anything, "").Return([]models.MetricMetadata{
		{Name: "used_metric", QueryCount: 1},
		{Name: "unused_metric", IsUnused: true},
	}, nil)
	cfg := &config.Config{Ingester: config.IngesterConfig{Redis: config.RedisCacheConfig{Enabled: true, Addr: addr}}}
	ing, err := NewOtlpIngester(cfg, mp)
	require.NoError(t, err)
	exp := &captureExporter{}
	ing.SetExporter(exp)

	for range 2 {
		_, err = ing.Export(context.Background(), buildExportRequest(buildGaugeMetric("used_metric", 1), buildGaugeMetric("unused_metric", 1)))
		require.NoError(t, err)
		assert.Equal(t, []string{"used_metric"}, forwardedNames(exp))
	}

	mp.AssertNumberOfCalls(t, "GetSeriesMetadataByNames", 1)
}

// TestExport_RedisDisabled_DoesNotUseRedis verifies a reachable Redis is left
// unused unless enabled: every lookup goes to the database.
func TestExport_RedisDisabled_DoesNotUseRedis(t *testing.T) {
	addr := startRedis(t)
	mp := &mockUsageProvider{}
	mp.On("GetSeriesMetadataByNames", mock.Anything, mock.Anything, "").Return([]models.MetricMetadata{
		{Name: "used_metric", QueryCount: 1},
		{Name: "unused_metric", IsUnused: true},
	}, nil)
	cfg := &config.Config{Ingester: config.IngesterConfig{Redis: config.RedisCacheConfig{Enabled: false, Addr: addr}}}
	ing, err := NewOtlpIngester(cfg, mp)
	require.NoError(t, err)

	for range 2 {
		_, err = ing.Export(context.Background(), buildExportRequest(buildGaugeMetric("used_metric", 1), buildGaugeMetric("unused_metric", 1)))
		require.NoError(t, err)
	}

	mp.AssertNumberOfCalls(t, "GetSeriesMetadataByNames", 2)
}
