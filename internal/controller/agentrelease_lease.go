package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"

	agentsv1alpha1 "github.com/weftplane/weftplane-operator/api/v1alpha1"
	"github.com/weftplane/weftplane-operator/internal/adapter"
	"github.com/weftplane/weftplane-operator/internal/agentcfg"
	reconcilekit "github.com/weftplane/weftplane-operator/internal/reconcile"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type leaseOutcome struct {
	gateway bool
	err     error
}

func usesGatewayProvider(in adapter.RenderInput) bool {
	if in.Definition != nil && in.Definition.Spec.ModelProfile.Provider == "Gateway" {
		return true
	}
	for _, def := range in.SubDefinitions {
		if def != nil && def.Spec.ModelProfile.Provider == "Gateway" {
			return true
		}
	}
	return false
}

func renderedChildViolation(objs []client.Object) (string, bool) {
	for _, obj := range objs {
		if obj.GetAnnotations()[agentsv1alpha1.AnnRuntimeMaintained] == agentsv1alpha1.RuntimeMaintainedTrue {
			return fmt.Sprintf("rendered child %T %q carries reserved annotation %s=%q; only the lease refresh loop may write runtime-maintained Secrets",
				obj, obj.GetName(), agentsv1alpha1.AnnRuntimeMaintained, agentsv1alpha1.RuntimeMaintainedTrue), true
		}
		if isSecretObject(obj) && strings.HasPrefix(obj.GetName(), agentcfg.LeaseSecretPrefix) {
			return fmt.Sprintf("rendered child Secret %q uses reserved lease Secret prefix %q", obj.GetName(), agentcfg.LeaseSecretPrefix), true
		}
	}
	return "", false
}

func isSecretObject(obj client.Object) bool {
	gvk := obj.GetObjectKind().GroupVersionKind()
	if gvk.Kind != "" {
		return gvk.Group == "" && gvk.Kind == "Secret"
	}
	_, ok := obj.(*corev1.Secret)
	return ok
}

func leaseSecret(release *agentsv1alpha1.AgentRelease, token string) *corev1.Secret {
	return &corev1.Secret{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      agentcfg.LeaseSecretName(release.Name),
			Namespace: release.Namespace,
			Annotations: map[string]string{
				agentsv1alpha1.AnnRuntimeMaintained: agentsv1alpha1.RuntimeMaintainedTrue,
			},
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{agentcfg.LeaseTokenKey: []byte(token)},
	}
}

func (r *AgentReleaseReconciler) refreshReleaseLease(ctx context.Context, release *agentsv1alpha1.AgentRelease, gateway bool) (leaseOutcome, error) {
	out := leaseOutcome{gateway: gateway}
	if !gateway {
		return out, nil
	}
	if r.Lease == nil {
		out.err = errors.New("gateway lease refresher is not configured")
		return out, nil
	}
	token, err := r.Lease.Refresh(ctx, release.Namespace, release.Name, release.Spec.Artifact.Digest)
	if err != nil {
		out.err = err
		return out, nil
	}
	token = strings.TrimSpace(token)
	if token == "" {
		out.err = errors.New("gateway lease refresher returned an empty token")
		return out, nil
	}
	if err := reconcilekit.Apply(ctx, r.Client, r.Scheme, release, leaseSecret(release, token)); err != nil {
		return out, fmt.Errorf("apply gateway lease secret: %w", err)
	}
	return out, nil
}
