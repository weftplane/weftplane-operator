package reconcilekit

import (
	"context"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

// EnsureFinalizer adds finalizer to obj's metadata if absent. Safe against
// concurrent finalizer writers via optimistic-lock retry.
func EnsureFinalizer(ctx context.Context, c client.Client, obj client.Object, finalizer string) error {
	key := client.ObjectKeyFromObject(obj)
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := c.Get(ctx, key, obj); err != nil {
			return err
		}
		before := obj.DeepCopyObject().(client.Object)
		if controllerutil.AddFinalizer(obj, finalizer) {
			return c.Patch(ctx, obj, client.MergeFrom(before))
		}
		return nil
	})
}

// RemoveFinalizer drops finalizer from obj's metadata if present.
func RemoveFinalizer(ctx context.Context, c client.Client, obj client.Object, finalizer string) error {
	key := client.ObjectKeyFromObject(obj)
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := c.Get(ctx, key, obj); err != nil {
			return err
		}
		before := obj.DeepCopyObject().(client.Object)
		if controllerutil.RemoveFinalizer(obj, finalizer) {
			return c.Patch(ctx, obj, client.MergeFrom(before))
		}
		return nil
	})
}

// Drain deletes children in reverse render order (dependents last, §6.4) and
// reports whether any child still exists. The controller requeues until Drain
// reports false, then removes the finalizer; the force-delete annotation
// (§6.4) short-circuits the loop at the call site.
func Drain(ctx context.Context, c client.Client, children []client.Object) (remaining bool, err error) {
	for i := len(children) - 1; i >= 0; i-- {
		live := children[i].DeepCopyObject().(client.Object)
		err := c.Get(ctx, client.ObjectKeyFromObject(children[i]), live)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return true, err
		}
		if err := c.Delete(ctx, live); client.IgnoreNotFound(err) != nil {
			return true, err
		}
		remaining = true
	}
	return remaining, nil
}
