package reconcilekit

import (
	"errors"
	"fmt"
	"time"

	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// ErrAdapterPanic marks an adapter panic recovered by RenderSafe (§6.5);
// callers map it to SyncFailed reason=AdapterCrash via errors.Is.
var ErrAdapterPanic = errors.New("adapter panic")

// Options is the standard per-controller configuration (§3.3): per-ITEM
// exponential rate limiting 5ms→1000s so one poisoned object cannot stall the
// shared queue (§6.5), and 4 concurrent reconciles. The 10h resync is the
// manager's cache SyncPeriod (per-controller resync is gone in
// controller-runtime v0.25).
func Options() controller.Options {
	return controller.Options{
		MaxConcurrentReconciles: 4,
		RateLimiter: workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](
			5*time.Millisecond, 1000*time.Second,
		),
	}
}

// RenderSafe runs fn with panic recovery (§6.5): an adapter panic becomes an
// error (SyncFailed reason=AdapterCrash), never a manager crash.
func RenderSafe(fn func() ([]client.Object, error)) (objs []client.Object, err error) {
	defer func() {
		if r := recover(); r != nil {
			objs, err = nil, fmt.Errorf("%w: %v", ErrAdapterPanic, r)
		}
	}()
	return fn()
}
