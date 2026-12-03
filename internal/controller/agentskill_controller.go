package controller

import (
	"context"

	agentsv1alpha1 "github.com/weftplane/weftplane-operator/api/v1alpha1"
	reconcilekit "github.com/weftplane/weftplane-operator/internal/reconcile"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// AgentSkillReconciler sets validation status (§3.2): the §4.0 digest pin must
// match spec.source.artifact.digest for artifact skills; inline skills carry a
// format-checked pin of the content they embody (C2a). The best-effort
// registry resolvability probe (§3.2) lands with the registry client —
// until then the pin check is the reconcile-time gate.
type AgentSkillReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder record.EventRecorder
}

// Reconcile evaluates the pin and records resolution state.
func (r *AgentSkillReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	skill := &agentsv1alpha1.AgentSkill{}
	if err := r.Get(ctx, req.NamespacedName, skill); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !skill.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	expected := ""
	if art := skill.Spec.Source.Artifact; art != nil {
		expected = art.Digest
	}
	if reason, msg, ok := digestPin(skill.Annotations, expected); !ok {
		if err := r.setReady(ctx, req.NamespacedName, skill.Generation, "", reason, msg); err != nil {
			return ctrl.Result{}, err
		}
		r.Recorder.Event(skill, "Warning", reconcilekit.EventDigestUnpinned, msg)
		return ctrl.Result{}, nil
	}
	if err := r.setReady(ctx, req.NamespacedName, skill.Generation, expected, "Pinned", "digest pin verified"); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

func (r *AgentSkillReconciler) setReady(ctx context.Context, key types.NamespacedName, generation int64, resolvedDigest, reason, msg string) error {
	return reconcilekit.UpdateStatus(ctx, r.Client, key, &agentsv1alpha1.AgentSkill{}, func(s *agentsv1alpha1.AgentSkill) {
		s.Status.StatusCommon.ObservedGeneration = generation
		s.Status.ResolvedDigest = resolvedDigest
		status := metav1.ConditionTrue
		if reason != "Pinned" {
			status = metav1.ConditionFalse
		}
		reconcilekit.SetCondition(&s.Status.StatusCommon.Conditions, generation,
			agentsv1alpha1.ConditionReady, reason, status, msg)
	})
}

func (r *AgentSkillReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.Recorder == nil {
		r.Recorder = mgr.GetEventRecorderFor("weftplane-operator")
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&agentsv1alpha1.AgentSkill{}).
		WithOptions(reconcilekit.Options()).
		Named("agentskill").
		Complete(r)
}
