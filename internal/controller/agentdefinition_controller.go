package controller

import (
	"context"
	"fmt"

	agentsv1alpha1 "github.com/weftplane/weftplane-operator/api/v1alpha1"
	reconcilekit "github.com/weftplane/weftplane-operator/internal/reconcile"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// eventRefUnresolved marks a definition whose in-namespace references do not
// resolve (§3.2: Ready when refs resolve).
const eventRefUnresolved = "RefUnresolved"

// AgentDefinitionReconciler sets validation + resolution status (§3.2): Ready
// when the definition is structurally complete and all in-namespace refs
// resolve with matching pins. It renders no children.
type AgentDefinitionReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder record.EventRecorder
	// PolicyGate enables the gate seam (§4.11): with enforcement on, the
	// Ready/RefsResolved stamp also requires an explicit PolicyCompliant=True.
	// An explicit False denies regardless. Gate owns the condition
	// (weftplane-gate field manager); the operator only reads it.
	PolicyGate bool
}

// Reconcile cross-checks every reference: sub-agent definitions, MCP
// artifacts, and skills/prompts whose pinned digests must agree with the
// referenced object's spec digest and §4.0 annotation (three-way match).
func (r *AgentDefinitionReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	def := &agentsv1alpha1.AgentDefinition{}
	if err := r.Get(ctx, req.NamespacedName, def); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !def.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil // no children; nothing to drain
	}

	// Gate seam (§4.11, identical to AgentRelease): an explicit
	// PolicyCompliant=False denies regardless of configuration; a missing
	// decision blocks only under enforcement. The definition renders no
	// children — the blocked path withholds the Ready/RefsResolved stamp.
	pol := findCondition(def.Status.Conditions, agentsv1alpha1.ConditionPolicyCompliant)
	if pol != nil && pol.Status == metav1.ConditionFalse {
		return r.policyBlocked(ctx, req.NamespacedName, def, "the policy gate denied this definition")
	}
	if r.PolicyGate && (pol == nil || pol.Status != metav1.ConditionTrue) {
		return r.policyBlocked(ctx, req.NamespacedName, def, "waiting for a policy gate decision (PolicyCompliant absent)")
	}

	resolved, reason, msg, ok := r.resolve(ctx, def)
	if !ok {
		if err := r.setReady(ctx, req.NamespacedName, def.Generation, nil, reason, msg); err != nil {
			return ctrl.Result{}, err
		}
		r.Recorder.Event(def, "Warning", eventReasonFor(reason), msg)
		return ctrl.Result{}, nil
	}
	if err := r.setReady(ctx, req.NamespacedName, def.Generation, resolved, "RefsResolved", "all in-namespace references resolve"); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// resolve walks the reference graph, returning ResolvedRefs on full success or
// the first failure. Refs are name-based in the definition's namespace.
func (r *AgentDefinitionReconciler) resolve(ctx context.Context, def *agentsv1alpha1.AgentDefinition) ([]agentsv1alpha1.ResolvedRef, string, string, bool) {
	ns := def.Namespace
	var resolved []agentsv1alpha1.ResolvedRef

	fail := func(kind, name string, err error) ([]agentsv1alpha1.ResolvedRef, string, string, bool) {
		return nil, eventRefUnresolved, fmt.Sprintf("%s %q: %v", kind, name, err), false
	}

	for _, sa := range def.Spec.SubAgents {
		sub := &agentsv1alpha1.AgentDefinition{}
		if err := r.Get(ctx, types.NamespacedName{Namespace: ns, Name: sa.Name}, sub); err != nil {
			return fail("agentdefinition", sa.Name, err)
		}
		resolved = append(resolved, agentsv1alpha1.ResolvedRef{Kind: "AgentDefinition", Name: sa.Name})
	}
	for _, tr := range def.Spec.Tools {
		m := &agentsv1alpha1.MCPArtifact{}
		if err := r.Get(ctx, types.NamespacedName{Namespace: ns, Name: tr.MCPRef.Name}, m); err != nil {
			return fail("mcpartifact", tr.MCPRef.Name, err)
		}
		resolved = append(resolved, agentsv1alpha1.ResolvedRef{Kind: "MCPArtifact", Name: tr.MCPRef.Name})
	}
	for _, pr := range def.Spec.Skills {
		digest, rreason, rmsg, ok := r.resolveSkill(ctx, ns, pr)
		if !ok {
			return nil, rreason, rmsg, false
		}
		resolved = append(resolved, agentsv1alpha1.ResolvedRef{Kind: "AgentSkill", Name: pr.Ref.Name, Digest: digest})
	}
	for _, pr := range def.Spec.Prompts {
		digest, rreason, rmsg, ok := r.resolvePrompt(ctx, ns, pr)
		if !ok {
			return nil, rreason, rmsg, false
		}
		resolved = append(resolved, agentsv1alpha1.ResolvedRef{Kind: "AgentPrompt", Name: pr.Ref.Name, Digest: digest})
	}
	return resolved, "", "", true
}

func (r *AgentDefinitionReconciler) resolveSkill(ctx context.Context, ns string, pr agentsv1alpha1.PinnedRef) (digest, reason, msg string, ok bool) {
	skill := &agentsv1alpha1.AgentSkill{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: ns, Name: pr.Ref.Name}, skill); err != nil {
		return "", eventRefUnresolved, fmt.Sprintf("agentskill %q: %v", pr.Ref.Name, err), false
	}
	expected := ""
	if art := skill.Spec.Source.Artifact; art != nil {
		if pr.Ref.Digest != art.Digest {
			return "", reconcilekit.ReasonDigestMismatch,
				"agentskill " + pr.Ref.Name + ": pinned digest does not equal the skill's artifact digest", false
		}
		expected = art.Digest
	}
	if reason, msg, ok := digestPin(skill.Annotations, expected); !ok {
		return "", reason, "agentskill " + pr.Ref.Name + ": " + msg, false
	}
	return pr.Ref.Digest, "", "", true
}

func (r *AgentDefinitionReconciler) resolvePrompt(ctx context.Context, ns string, pr agentsv1alpha1.PinnedRef) (digest, reason, msg string, ok bool) {
	prompt := &agentsv1alpha1.AgentPrompt{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: ns, Name: pr.Ref.Name}, prompt); err != nil {
		return "", eventRefUnresolved, fmt.Sprintf("agentprompt %q: %v", pr.Ref.Name, err), false
	}
	expected := ""
	if art := prompt.Spec.Source.Artifact; art != nil {
		if pr.Ref.Digest != art.Digest {
			return "", reconcilekit.ReasonDigestMismatch,
				"agentprompt " + pr.Ref.Name + ": pinned digest does not equal the prompt's artifact digest", false
		}
		expected = art.Digest
	}
	if reason, msg, ok := digestPin(prompt.Annotations, expected); !ok {
		return "", reason, "agentprompt " + pr.Ref.Name + ": " + msg, false
	}
	return pr.Ref.Digest, "", "", true
}

func (r *AgentDefinitionReconciler) setReady(ctx context.Context, key types.NamespacedName, generation int64, resolved []agentsv1alpha1.ResolvedRef, reason, msg string) error {
	return reconcilekit.UpdateStatus(ctx, r.Client, key, &agentsv1alpha1.AgentDefinition{}, func(d *agentsv1alpha1.AgentDefinition) {
		d.Status.StatusCommon.ObservedGeneration = generation
		d.Status.ResolvedRefs = resolved
		status := metav1.ConditionTrue
		if reason != "RefsResolved" {
			status = metav1.ConditionFalse
		}
		reconcilekit.SetCondition(&d.Status.StatusCommon.Conditions, generation,
			agentsv1alpha1.ConditionReady, reason, status, msg)
	})
}

// policyBlocked denies resolution on gate seam conditions (§4.11): no resolve
// pass runs and Ready is stamped PolicyBlocked=False, mirroring AgentRelease.
func (r *AgentDefinitionReconciler) policyBlocked(ctx context.Context, key types.NamespacedName, def *agentsv1alpha1.AgentDefinition, msg string) (ctrl.Result, error) {
	err := reconcilekit.UpdateStatus(ctx, r.Client, key, &agentsv1alpha1.AgentDefinition{}, func(d *agentsv1alpha1.AgentDefinition) {
		d.Status.StatusCommon.ObservedGeneration = d.Generation
		d.Status.ResolvedRefs = nil
		reconcilekit.SetCondition(&d.Status.StatusCommon.Conditions, d.Generation,
			agentsv1alpha1.ConditionReady, reconcilekit.ReasonPolicyBlocked, metav1.ConditionFalse, msg)
	})
	if err != nil {
		return ctrl.Result{}, err
	}
	r.Recorder.Event(def, "Warning", reconcilekit.EventPolicyBlocked, msg)
	return ctrl.Result{}, nil
}

func eventReasonFor(reason string) string {
	switch reason {
	case reconcilekit.ReasonDigestUnpinned, reconcilekit.ReasonDigestMismatch:
		return reconcilekit.EventDigestUnpinned
	default:
		return eventRefUnresolved
	}
}

// SetupWithManager also watches every referenced kind: resolution is
// name-based, so a new skill can satisfy an existing definition.
func (r *AgentDefinitionReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.Recorder == nil {
		r.Recorder = mgr.GetEventRecorderFor("weftplane-operator")
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&agentsv1alpha1.AgentDefinition{}).
		Watches(&agentsv1alpha1.AgentSkill{}, handler.EnqueueRequestsFromMapFunc(r.definitionsInNamespace)).
		Watches(&agentsv1alpha1.AgentPrompt{}, handler.EnqueueRequestsFromMapFunc(r.definitionsInNamespace)).
		Watches(&agentsv1alpha1.MCPArtifact{}, handler.EnqueueRequestsFromMapFunc(r.definitionsInNamespace)).
		Watches(&agentsv1alpha1.AgentDefinition{}, handler.EnqueueRequestsFromMapFunc(r.definitionsInNamespace)).
		WithOptions(reconcilekit.Options()).
		Named("agentdefinition").
		Complete(r)
}

func (r *AgentDefinitionReconciler) definitionsInNamespace(ctx context.Context, obj client.Object) []reconcile.Request {
	list := &agentsv1alpha1.AgentDefinitionList{}
	if err := r.List(ctx, list, client.InNamespace(obj.GetNamespace())); err != nil {
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(list.Items))
	for i := range list.Items {
		reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{
			Namespace: list.Items[i].Namespace, Name: list.Items[i].Name,
		}})
	}
	return reqs
}
