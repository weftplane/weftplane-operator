package controller

import (
	"context"
	"fmt"
	"time"

	agentsv1alpha1 "github.com/weftplane/weftplane-operator/api/v1alpha1"
	reconcilekit "github.com/weftplane/weftplane-operator/internal/reconcile"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// MCPArtifactReconciler renders Deployment+Service for image sources (§3.2,
// §4.10); remote and stdio are referenced, not deployed. The Service is named
// exactly the MCPArtifact so the adapter's `<name>.<ns>.svc:<port>` DNS
// contract holds. Owns a finalizer; the §4.0 pin check is fail-closed before
// any child write.
type MCPArtifactReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder record.EventRecorder
	// PolicyGate enables the gate seam (§4.11): with enforcement on, rendering
	// also requires an explicit PolicyCompliant=True. An explicit False denies
	// regardless. Gate owns the condition (weftplane-gate field manager); the
	// operator only reads it.
	PolicyGate bool
}

// Reconcile applies the pin gate, renders/updates children, and aggregates
// endpoint status.
func (r *MCPArtifactReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	mcp := &agentsv1alpha1.MCPArtifact{}
	if err := r.Get(ctx, req.NamespacedName, mcp); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	key := req.NamespacedName

	if !mcp.DeletionTimestamp.IsZero() {
		children := []client.Object{
			&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: mcp.Name, Namespace: mcp.Namespace}},
			&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: mcp.Name, Namespace: mcp.Namespace}},
		}
		remaining, err := reconcilekit.Drain(ctx, r.Client, children)
		if err != nil {
			return ctrl.Result{}, err
		}
		if remaining {
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
		if err := reconcilekit.RemoveFinalizer(ctx, r.Client, mcp, agentsv1alpha1.FinalizerCleanup); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}

	if err := reconcilekit.EnsureFinalizer(ctx, r.Client, mcp, agentsv1alpha1.FinalizerCleanup); err != nil {
		return ctrl.Result{}, err
	}

	// Gate seam (§4.11, identical to AgentRelease): an explicit
	// PolicyCompliant=False denies regardless of configuration; a missing
	// decision blocks only under enforcement. No child is written while
	// blocked.
	pol := findCondition(mcp.Status.Conditions, agentsv1alpha1.ConditionPolicyCompliant)
	if pol != nil && pol.Status == metav1.ConditionFalse {
		return r.policyBlocked(ctx, key, mcp, "the policy gate denied this artifact")
	}
	if r.PolicyGate && (pol == nil || pol.Status != metav1.ConditionTrue) {
		return r.policyBlocked(ctx, key, mcp, "waiting for a policy gate decision (PolicyCompliant absent)")
	}

	switch {
	case mcp.Spec.Source.Image != nil:
		// Pin gate (§4.0): annotation required and equal to the image digest;
		// fail closed — no child is written while unpinned.
		if reason, msg, ok := digestPin(mcp.Annotations, mcp.Spec.Source.Image.Digest); !ok {
			return r.unready(ctx, key, mcp, reason, msg)
		}
		if err := r.applyChildren(ctx, mcp); err != nil {
			return ctrl.Result{}, err
		}
		endpoint := fmt.Sprintf("%s.%s.svc:%d", mcp.Name, mcp.Namespace, mcp.Spec.Source.Image.Port)
		if err := r.setReady(ctx, key, mcp, endpoint, mcp.Name, "Deployed", "deployment and service are managed"); err != nil {
			return ctrl.Result{}, err
		}
	case mcp.Spec.Source.Remote != nil:
		// C2a: annotation required and format-checked; no spec digest to equal.
		if reason, msg, ok := digestPin(mcp.Annotations, ""); !ok {
			return r.unready(ctx, key, mcp, reason, msg)
		}
		if err := r.setReady(ctx, key, mcp, mcp.Spec.Source.Remote.URL, "", "Referenced", "remote MCP is referenced, not deployed"); err != nil {
			return ctrl.Result{}, err
		}
	default: // stdio: exempt from the annotation (§4.0 scopes it to image/remote)
		if err := r.setReady(ctx, key, mcp, "", "", "Referenced", "stdio MCP is resolved inside the agent pod"); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{}, nil
}

func (r *MCPArtifactReconciler) applyChildren(ctx context.Context, mcp *agentsv1alpha1.MCPArtifact) error {
	img := mcp.Spec.Source.Image
	replicas := int32(1)
	dep := &appsv1.Deployment{
		TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
		ObjectMeta: metav1.ObjectMeta{Name: mcp.Name, Namespace: mcp.Namespace},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: mcpLabels(mcp)},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: mcpLabels(mcp)},
				Spec: corev1.PodSpec{
					AutomountServiceAccountToken: boolPtr(false),
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot:   boolPtr(true),
						SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
					},
					Containers: []corev1.Container{{
						Name:    "mcp",
						Image:   img.Repository + "@" + img.Digest,
						Command: img.Command,
						Args:    img.Args,
						Ports:   []corev1.ContainerPort{{ContainerPort: img.Port}},
						SecurityContext: &corev1.SecurityContext{
							AllowPrivilegeEscalation: boolPtr(false),
							ReadOnlyRootFilesystem:   boolPtr(true),
							Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
						},
					}},
				},
			},
		},
	}
	if mcp.Spec.Resources != nil {
		dep.Spec.Template.Spec.Containers[0].Resources = *mcp.Spec.Resources
	}
	if err := reconcilekit.Apply(ctx, r.Client, r.Scheme, mcp, dep); err != nil {
		return err
	}
	svc := &corev1.Service{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Service"},
		ObjectMeta: metav1.ObjectMeta{Name: mcp.Name, Namespace: mcp.Namespace},
		Spec: corev1.ServiceSpec{
			// ClusterIP default; expose.Service=false is not honored pre-GA
			// (structural default until the adapter seam lands).
			Ports: []corev1.ServicePort{{
				Port:       img.Port,
				TargetPort: intstr.FromInt32(img.Port),
			}},
			Selector: mcpLabels(mcp),
		},
	}
	return reconcilekit.Apply(ctx, r.Client, r.Scheme, mcp, svc)
}

func mcpLabels(mcp *agentsv1alpha1.MCPArtifact) map[string]string {
	return map[string]string{
		"app.kubernetes.io/managed-by": "weftplane-operator",
		"agents.weftplane.io/kind":     "mcp",
	}
}

func boolPtr(b bool) *bool { return &b }

func (r *MCPArtifactReconciler) setReady(ctx context.Context, key types.NamespacedName, mcp *agentsv1alpha1.MCPArtifact, endpoint, workload, reason, msg string) error {
	return reconcilekit.UpdateStatus(ctx, r.Client, key, &agentsv1alpha1.MCPArtifact{}, func(m *agentsv1alpha1.MCPArtifact) {
		m.Status.StatusCommon.ObservedGeneration = m.Generation
		m.Status.Endpoint = endpoint
		if workload != "" {
			m.Status.Workload = &agentsv1alpha1.WorkloadRef{Kind: "Deployment", Name: workload}
		} else {
			m.Status.Workload = nil
		}
		status := metav1.ConditionTrue
		if reason != "Deployed" && reason != "Referenced" {
			status = metav1.ConditionFalse
		}
		reconcilekit.SetCondition(&m.Status.StatusCommon.Conditions, m.Generation,
			agentsv1alpha1.ConditionReady, reason, status, msg)
	})
}

// unready records a pin failure without touching children (fail-closed).
func (r *MCPArtifactReconciler) unready(ctx context.Context, key types.NamespacedName, mcp *agentsv1alpha1.MCPArtifact, reason, msg string) (ctrl.Result, error) {
	if err := r.setReady(ctx, key, mcp, "", "", reason, msg); err != nil {
		return ctrl.Result{}, err
	}
	r.Recorder.Event(mcp, "Warning", reconcilekit.EventDigestUnpinned, msg)
	return ctrl.Result{}, nil
}

// policyBlocked denies rendering on gate seam conditions without SyncFailed
// (a gate denial is not a sync failure, §4.11). Status follows the controller's
// own failure discipline (unready: no endpoint/workload reported); existing
// children are left in place — cleanup rides the normal deletion path,
// mirroring AgentRelease.
func (r *MCPArtifactReconciler) policyBlocked(ctx context.Context, key types.NamespacedName, mcp *agentsv1alpha1.MCPArtifact, msg string) (ctrl.Result, error) {
	err := reconcilekit.UpdateStatus(ctx, r.Client, key, &agentsv1alpha1.MCPArtifact{}, func(m *agentsv1alpha1.MCPArtifact) {
		m.Status.StatusCommon.ObservedGeneration = m.Generation
		m.Status.Endpoint = ""
		m.Status.Workload = nil
		reconcilekit.SetCondition(&m.Status.StatusCommon.Conditions, m.Generation,
			agentsv1alpha1.ConditionReady, reconcilekit.ReasonPolicyBlocked, metav1.ConditionFalse, msg)
	})
	if err != nil {
		return ctrl.Result{}, err
	}
	r.Recorder.Event(mcp, "Warning", reconcilekit.EventPolicyBlocked, msg)
	return ctrl.Result{}, nil
}

func (r *MCPArtifactReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.Recorder == nil {
		r.Recorder = mgr.GetEventRecorderFor("weftplane-operator")
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&agentsv1alpha1.MCPArtifact{}).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.Service{}).
		WithOptions(reconcilekit.Options()).
		Named("mcpartifact").
		Complete(r)
}
