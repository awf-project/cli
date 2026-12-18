package application

import (
	"context"
	"math"
	"runtime"
	"sort"
	"testing"
	"time"

	"github.com/awf-project/cli/internal/infrastructure/repository"
	"github.com/stretchr/testify/require"
)

func TestBundledCoreSchemaListAndGetMeetsP95LatencyBudget(t *testing.T) {
	const (
		warmupPairs = 20
		samplePairs = 200
		threshold   = 500 * time.Millisecond
	)
	catalog, err := repository.NewEmbeddedSchemaCatalogue("0.14.0")
	require.NoError(t, err)
	service := &SchemaService{catalog: catalog}
	ctx := context.Background()

	for range warmupPairs {
		artifacts, listErr := service.ListSchemas(ctx)
		require.NoError(t, listErr)
		require.NotEmpty(t, artifacts)
		_, getErr := service.GetSchema(ctx, artifacts[0].Reference)
		require.NoError(t, getErr)
	}

	samples := make([]time.Duration, 0, samplePairs)
	for range samplePairs {
		started := time.Now()
		artifacts, listErr := service.ListSchemas(ctx)
		require.NoError(t, listErr)
		require.NotEmpty(t, artifacts)
		_, getErr := service.GetSchema(ctx, artifacts[0].Reference)
		require.NoError(t, getErr)
		samples = append(samples, time.Since(started))
	}

	sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
	p95Index := int(math.Ceil(0.95*float64(len(samples)))) - 1
	p95 := samples[p95Index]
	t.Logf(
		"goos=%s goarch=%s go=%s GOMAXPROCS=%d warmup_pairs=%d sample_pairs=%d nearest_rank_p95=%s threshold=%s",
		runtime.GOOS, runtime.GOARCH, runtime.Version(), runtime.GOMAXPROCS(0),
		warmupPairs, samplePairs, p95, threshold,
	)
	require.Less(t, p95, threshold)
}
