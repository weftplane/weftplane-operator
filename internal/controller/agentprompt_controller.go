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

// AgentPromptReconciler sets validation status (§3.2), same pattern as skills:
// artifact prompts pin == spec digest; inline prompts carry a format-checked
// pin of the embodied content (C2a).
type AgentPromptReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder record.EventRecorder
}

// Reconcile evaluates the pin and sets Ready.
func (r *AgentPromptReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	prompt := &agentsv1alpha1.AgentPrompt{}
	if err := r.Get(ctx, req.NamespacedName, prompt); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !prompt.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	expected := ""
	if art := prompt.Spec.Source.Artifact; art != nil {
		expected = art.Digest
	}
	if reason, msg, ok := digestPin(prompt.Annotations, expected); !ok {
		if err := r.setReady(ctx, req.NamespacedName, prompt.Generation, reason, msg); err != nil {
			return ctrl.Result{}, err
		}
		r.Recorder.Event(prompt, "Warning", reconcilekit.EventDigestUnpinned, msg)
		return ctrl.Result{}, nil
	}
	if err := r.setReady(ctx, req.NamespacedName, prompt.Generation, "Pinned", "digest pin verified"); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

func (r *AgentPromptReconciler) setReady(ctx context.Context, key types.NamespacedName, generation int64, reason, msg string) error {
	return reconcilekit.UpdateStatus(ctx, r.Client, key, &agentsv1alpha1.AgentPrompt{}, func(p *agentsv1alpha1.AgentPrompt) {
		p.Status.StatusCommon.ObservedGeneration = generation
		status := metav1.ConditionTrue
		if reason != "Pinned" {
			status = metav1.ConditionFalse
		}
		reconcilekit.SetCondition(&p.Status.StatusCommon.Conditions, generation,
			agentsv1alpha1.ConditionReady, reason, status, msg)
	})
}

func (r *AgentPromptReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.Recorder == nil {
		r.Recorder = mgr.GetEventRecorderFor("weftplane-operator")
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&agentsv1alpha1.AgentPrompt{}).
		WithOptions(reconcilekit.Options()).
		Named("agentprompt").
		Complete(r)
}
