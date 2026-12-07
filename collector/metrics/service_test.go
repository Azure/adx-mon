package metrics

import (
	"testing"

	adxmetrics "github.com/Azure/adx-mon/metrics"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
)

func TestRecordHealthStatus(t *testing.T) {
	s := &service{region: "test-region"}
	t.Cleanup(func() {
		adxmetrics.CollectorHealthStatus.DeleteLabelValues(s.region, s.lastHealthStatusReason)
	})
	registry := prometheus.NewRegistry()
	require.NoError(t, registry.Register(adxmetrics.CollectorHealthStatus))

	for _, step := range []struct {
		reason string
		label  string
		value  float64
	}{
		{"", "None", 1},
		{"MaxSegmentsExceeded", "MaxSegmentsExceeded", 0},
		{"MaxDiskUsageExceeded", "MaxDiskUsageExceeded", 0},
		{"", "None", 1},
	} {
		s.recordHealthStatus(step.value == 1, step.reason)
		families, err := registry.Gather()
		require.NoError(t, err)
		require.Len(t, families, 1)
		require.Equal(t, "adxmon_collector_health_status", families[0].GetName())
		require.Len(t, families[0].Metric, 1)

		sample := families[0].Metric[0]
		require.Equal(t, step.value, sample.GetGauge().GetValue())
		labels := map[string]string{}
		for _, label := range sample.Label {
			labels[label.GetName()] = label.GetValue()
		}
		require.Equal(t, map[string]string{"region": s.region, "unhealthy_reason": step.label}, labels)
	}
}
