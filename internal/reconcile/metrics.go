package reconcilekit

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

// renderDuration is §9.3's per-adapter render histogram; the reason label
// reuses the SyncFailed reason constants plus "Reconciled" so error-budget
// burn maps to SyncFailed{reason} without a second series family.
var renderDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
	Name:    "weftplane_operator_render_duration_seconds",
	Help:    "Adapter Define() duration per render attempt (§9.3).",
	Buckets: []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10},
}, []string{"adapter", "reason"})

func init() {
	metrics.Registry.MustRegister(renderDuration)
}

// ReasonReconciled labels successful renders in the histogram.
const ReasonReconciled = "Reconciled"

// ObserveRender records one render attempt.
func ObserveRender(adapter, reason string, d time.Duration) {
	renderDuration.WithLabelValues(adapter, reason).Observe(d.Seconds())
}
