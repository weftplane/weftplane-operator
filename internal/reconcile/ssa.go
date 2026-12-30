package reconcilekit

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	agentsv1alpha1 "github.com/weftplane/weftplane-operator/api/v1alpha1"
	"golang.org/x/sync/semaphore"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

// FieldManager claims only the fields the Operator renders (§3.3).
const FieldManager = "weftplane-operator"

// renderSlots bounds concurrent renders (global semaphore, default 16, §3.3) so
// a digest storm cannot exhaust workers (§6.5).
var renderSlots = semaphore.NewWeighted(16)

// AcquireRenderSlot blocks until a render slot frees or ctx is done.
func AcquireRenderSlot(ctx context.Context) (release func(), err error) {
	if err := renderSlots.Acquire(ctx, 1); err != nil {
		return nil, err
	}
	return func() { renderSlots.Release(1) }, nil
}

// RenderDeadline bounds a reconcile's render+SSA phase (§6.1: 10 s webhook-
// independent reconcile timeout).
func RenderDeadline() time.Time {
	return time.Now().Add(10 * time.Second)
}

// Apply SSA-applies obj with the Operator field manager, forcing ownership of
// the fields it renders. Owner (if non-nil) is set as controller reference so
// GC collects the child (§3.3). Callers must run the C1 pin check BEFORE any
// Apply — this helper performs no validation of its own.
func Apply(ctx context.Context, c client.Client, scheme *runtime.Scheme, owner client.Object, obj client.Object) error {
	gvks, _, err := scheme.ObjectKinds(obj)
	if err != nil {
		return fmt.Errorf("resolve gvk for apply: %w", err)
	}
	obj.GetObjectKind().SetGroupVersionKind(gvks[0])
	if owner != nil {
		if err := controllerutil.SetControllerReference(owner, obj, scheme); err != nil {
			return fmt.Errorf("set controller reference: %w", err)
		}
	}
	return c.Patch(ctx, obj, client.Apply, client.FieldOwner(FieldManager), client.ForceOwnership)
}

// ChildDigest returns the canonical per-child digest (§5.5): SHA-256 over the
// rendered object's JSON (Go field order — deterministic, no timestamps).
func ChildDigest(obj client.Object) (string, error) {
	b, err := json.Marshal(obj)
	if err != nil {
		return "", fmt.Errorf("canonicalize %T: %w", obj, err)
	}
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// DigestSet computes the per-child digests sorted by GVK+name and the joined
// digest-set annotation value (§5.5). Input order is irrelevant; output is
// deterministic for byte-identical renders (G-O7).
func DigestSet(children []client.Object) (refs []agentsv1alpha1.ChildRef, set string, err error) {
	type entry struct {
		ref       agentsv1alpha1.ChildRef
		canonical string
		sortKey   string
	}
	entries := make([]entry, 0, len(children))
	for _, obj := range children {
		if IsRuntimeMaintainedSecret(obj) {
			continue
		}
		digest, err := ChildDigest(obj)
		if err != nil {
			return nil, "", err
		}
		b, err := json.Marshal(obj)
		if err != nil {
			return nil, "", err
		}
		entries = append(entries, entry{
			ref: agentsv1alpha1.ChildRef{
				Kind:   obj.GetObjectKind().GroupVersionKind().Kind,
				Name:   obj.GetName(),
				Digest: digest,
			},
			canonical: string(b),
			sortKey:   gvkKey(obj),
		})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].sortKey < entries[j].sortKey })
	h := sha256.New()
	refs = make([]agentsv1alpha1.ChildRef, 0, len(entries))
	for _, e := range entries {
		refs = append(refs, e.ref)
		h.Write([]byte(e.canonical))
		h.Write([]byte{0})
	}
	return refs, "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

// SortChildren orders rendered children by GVK+name for deterministic output.
func SortChildren(children []client.Object) {
	sort.Slice(children, func(i, j int) bool { return gvkKey(children[i]) < gvkKey(children[j]) })
}

func gvkKey(obj client.Object) string {
	gvk := obj.GetObjectKind().GroupVersionKind()
	return gvk.String() + "/" + obj.GetNamespace() + "/" + obj.GetName()
}

// IsRuntimeMaintainedSecret reports whether obj is a Secret stamped by the
// operator's lease refresh loop; its token values must not enter digest-sets.
func IsRuntimeMaintainedSecret(obj client.Object) bool {
	if obj == nil || obj.GetAnnotations()[agentsv1alpha1.AnnRuntimeMaintained] != agentsv1alpha1.RuntimeMaintainedTrue {
		return false
	}
	gvk := obj.GetObjectKind().GroupVersionKind()
	if gvk.Kind != "" {
		return gvk.Group == "" && gvk.Kind == "Secret"
	}
	_, ok := obj.(*corev1.Secret)
	return ok
}
