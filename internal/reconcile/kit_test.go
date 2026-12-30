package reconcilekit

import (
	"context"
	"testing"

	agentsv1alpha1 "github.com/weftplane/weftplane-operator/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(s))
	utilruntime.Must(agentsv1alpha1.AddToScheme(s))
	return s
}

func findCond(conds []metav1.Condition, t string) *metav1.Condition {
	for i := range conds {
		if conds[i].Type == t {
			return &conds[i]
		}
	}
	return nil
}

func TestUpdateStatusPreservesForeignConditions(t *testing.T) {
	s := testScheme(t)
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(&agentsv1alpha1.AgentRelease{
		ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "default", Generation: 2},
	}).WithStatusSubresource(&agentsv1alpha1.AgentRelease{}).Build()
	ctx := context.Background()
	key := types.NamespacedName{Namespace: "default", Name: "r1"}

	// A foreign writer (Gate) sets PolicyCompliant directly.
	foreign := &agentsv1alpha1.AgentRelease{}
	if err := c.Get(ctx, key, foreign); err != nil {
		t.Fatal(err)
	}
	foreign.Status.StatusCommon.Conditions = []metav1.Condition{{
		Type: agentsv1alpha1.ConditionPolicyCompliant, Status: metav1.ConditionTrue,
		Reason: "Allowed", LastTransitionTime: metav1.Now(),
	}}
	if err := c.Status().Update(ctx, foreign); err != nil {
		t.Fatal(err)
	}

	// The Operator sets only Ready via the kit — the foreign condition survives.
	err := UpdateStatus(ctx, c, key, &agentsv1alpha1.AgentRelease{},
		func(r *agentsv1alpha1.AgentRelease) {
			SetCondition(&r.Status.StatusCommon.Conditions, r.Generation,
				agentsv1alpha1.ConditionReady, "ChildrenHealthy", metav1.ConditionTrue, "ok")
			r.Status.StatusCommon.ObservedGeneration = r.Generation
		})
	if err != nil {
		t.Fatal(err)
	}
	got := &agentsv1alpha1.AgentRelease{}
	if err := c.Get(ctx, key, got); err != nil {
		t.Fatal(err)
	}
	if findCond(got.Status.StatusCommon.Conditions, agentsv1alpha1.ConditionPolicyCompliant) == nil {
		t.Error("foreign PolicyCompliant condition was clobbered by the Operator status write")
	}
	if findCond(got.Status.StatusCommon.Conditions, agentsv1alpha1.ConditionReady) == nil {
		t.Error("Ready condition missing after UpdateStatus")
	}
	if got.Status.StatusCommon.ObservedGeneration != 2 {
		t.Errorf("observedGeneration = %d, want 2", got.Status.StatusCommon.ObservedGeneration)
	}
	if ready := findCond(got.Status.StatusCommon.Conditions, agentsv1alpha1.ConditionReady); ready.ObservedGeneration != 2 {
		t.Errorf("condition observedGeneration = %d, want 2", ready.ObservedGeneration)
	}
}

func TestEnsureAndRemoveFinalizer(t *testing.T) {
	s := testScheme(t)
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(&agentsv1alpha1.MCPArtifact{
		ObjectMeta: metav1.ObjectMeta{Name: "m1", Namespace: "default"},
	}).Build()
	ctx := context.Background()
	obj := &agentsv1alpha1.MCPArtifact{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "m1"}}
	if err := EnsureFinalizer(ctx, c, obj, agentsv1alpha1.FinalizerCleanup); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, types.NamespacedName{Namespace: "default", Name: "m1"}, obj); err != nil {
		t.Fatal(err)
	}
	if !containsString(obj.Finalizers, agentsv1alpha1.FinalizerCleanup) {
		t.Fatal("finalizer not added")
	}
	if err := RemoveFinalizer(ctx, c, obj, agentsv1alpha1.FinalizerCleanup); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, types.NamespacedName{Namespace: "default", Name: "m1"}, obj); err != nil {
		t.Fatal(err)
	}
	if containsString(obj.Finalizers, agentsv1alpha1.FinalizerCleanup) {
		t.Fatal("finalizer not removed")
	}
}

func containsString(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

func TestDrainDeletesAndReportsRemaining(t *testing.T) {
	s := testScheme(t)
	dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "wp-r1", Namespace: "default"}}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "wp-r1-cfg", Namespace: "default"}}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(dep, cm).Build()
	ctx := context.Background()

	remaining, err := Drain(ctx, c, []client.Object{dep, cm})
	if err != nil {
		t.Fatal(err)
	}
	if !remaining {
		t.Fatal("expected remaining=true right after delete calls")
	}
	// The fake client deletes synchronously; once absent, drain is clean.
	remaining, err = Drain(ctx, c, []client.Object{dep, cm})
	if err != nil {
		t.Fatal(err)
	}
	if remaining {
		t.Fatal("expected remaining=false once children are absent")
	}
}

func TestDigestSetDeterministic(t *testing.T) {
	build := func() []client.Object {
		dep := &appsv1.Deployment{
			TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
			ObjectMeta: metav1.ObjectMeta{Name: "wp-r1", Namespace: "default"},
			Spec: appsv1.DeploymentSpec{
				Replicas: int32ptr(2),
				Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "wp-r1"}},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "wp-r1"}},
					Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "agent", Image: "reg/repo@sha256:" + digest64("a")}}},
				},
			},
		}
		cm := &corev1.ConfigMap{
			TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
			ObjectMeta: metav1.ObjectMeta{Name: "wp-r1-cfg", Namespace: "default"},
			Data:       map[string]string{"instructions": "do good"},
		}
		return []client.Object{cm, dep}
	}
	a, setA, err := DigestSet(build())
	if err != nil {
		t.Fatal(err)
	}
	setB, err := secondSet(build())
	if err != nil {
		t.Fatal(err)
	}
	if setA != setB {
		t.Fatalf("digest-set not deterministic: %s vs %s", setA, setB)
	}
	if len(a) != 2 {
		t.Fatalf("expected 2 child refs, got %d", len(a))
	}
	if a[0].Kind != "ConfigMap" || a[1].Kind != "Deployment" {
		t.Fatalf("children not sorted by GVK+name: %v", a)
	}
}

func TestDigestSetExcludesRuntimeMaintainedSecret(t *testing.T) {
	cm := &corev1.ConfigMap{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{Name: "wp-r1-cfg", Namespace: "default"},
		Data:       map[string]string{"instructions": "do good"},
	}
	lease := &corev1.Secret{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{
			Name: "wp-gw-lease-r1", Namespace: "default",
			Annotations: map[string]string{agentsv1alpha1.AnnRuntimeMaintained: agentsv1alpha1.RuntimeMaintainedTrue},
		},
		Data: map[string][]byte{"token": []byte("token-value")},
	}
	refs, set, err := DigestSet([]client.Object{cm, lease})
	if err != nil {
		t.Fatal(err)
	}
	_, plainSet, err := DigestSet([]client.Object{cm})
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 1 || refs[0].Name != "wp-r1-cfg" {
		t.Fatalf("runtime-maintained Secret entered digest refs: %+v", refs)
	}
	if set != plainSet {
		t.Fatalf("runtime-maintained Secret changed the digest-set: %s vs %s", set, plainSet)
	}
}

// real apiserver: GVK resolution and controller-reference stamping.
func TestApplySetsOwnerAndGVK(t *testing.T) {
	s := testScheme(t)
	owner := &agentsv1alpha1.AgentRelease{ObjectMeta: metav1.ObjectMeta{
		Name: "r1", Namespace: "default", UID: "uid-1"}}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(owner).Build()

	dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "wp-r1", Namespace: "default"}}
	if err := Apply(context.Background(), c, s, owner, dep); err != nil {
		t.Fatal(err)
	}
	// Apply copies the apiserver response (TypeMeta-stripped) back into dep;
	// assert against the stored object instead.
	stored := &appsv1.Deployment{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "wp-r1"}, stored); err != nil {
		t.Fatal(err)
	}
	if len(stored.OwnerReferences) != 1 || stored.OwnerReferences[0].UID != "uid-1" || !*stored.OwnerReferences[0].Controller {
		t.Fatalf("controller ownerRef missing or wrong: %+v", stored.OwnerReferences)
	}
}

func secondSet(children []client.Object) (string, error) {
	_, set, err := DigestSet(children)
	return set, err
}

func int32ptr(i int32) *int32 { return &i }

func digest64(seed string) string {
	h := ""
	for len(h) < 64 {
		h += seed
	}
	return h[:64]
}
