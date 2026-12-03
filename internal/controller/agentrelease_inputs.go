package controller

import (
	"context"
	"fmt"

	agentsv1alpha1 "github.com/weftplane/weftplane-operator/api/v1alpha1"
	"github.com/weftplane/weftplane-operator/internal/adapter"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
)

// resolveInputs pre-fetches every object the adapter needs so Define stays
// pure (§5.2): the definition overlay (instructions configMapRef resolved to
// inline), sub-definitions one level down, skills, prompts, and MCP artifacts
// — all in the release namespace. Missing references fail closed as
// RenderFailed (§6.5).
func (r *AgentReleaseReconciler) resolveInputs(ctx context.Context, release *agentsv1alpha1.AgentRelease) (adapter.RenderInput, error) {
	in := adapter.RenderInput{
		Release: release,
		Values:  release.Spec.Values,
		Skills:  map[string]*agentsv1alpha1.AgentSkill{},
		Prompts: map[string]*agentsv1alpha1.AgentPrompt{},
	}
	if release.Spec.DefinitionRef == nil {
		return in, fmt.Errorf("spec.definitionRef is required: bundle-embedded definitions resolve with the kagent adapter (M3b)")
	}
	ns := release.Namespace
	def := &agentsv1alpha1.AgentDefinition{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: ns, Name: release.Spec.DefinitionRef.Name}, def); err != nil {
		return in, fmt.Errorf("agentdefinition %q: %w", release.Spec.DefinitionRef.Name, err)
	}
	if err := r.resolveInstructions(ctx, ns, def); err != nil {
		return in, err
	}
	in.Definition = def

	in.SubDefinitions = map[string]*agentsv1alpha1.AgentDefinition{}
	for _, sa := range def.Spec.SubAgents {
		sub := &agentsv1alpha1.AgentDefinition{}
		if err := r.Get(ctx, types.NamespacedName{Namespace: ns, Name: sa.Name}, sub); err != nil {
			return in, fmt.Errorf("sub-agent agentdefinition %q: %w", sa.Name, err)
		}
		if err := r.resolveInstructions(ctx, ns, sub); err != nil {
			return in, err
		}
		in.SubDefinitions[sa.Name] = sub
	}

	skillNames := map[string]bool{}
	promptNames := map[string]bool{}
	mcpNames := map[string]bool{}
	collect := func(d *agentsv1alpha1.AgentDefinition) {
		for _, pr := range d.Spec.Skills {
			skillNames[pr.Ref.Name] = true
		}
		for _, pr := range d.Spec.Prompts {
			promptNames[pr.Ref.Name] = true
		}
		for _, tr := range d.Spec.Tools {
			mcpNames[tr.MCPRef.Name] = true
		}
	}
	collect(def)
	for _, sub := range in.SubDefinitions {
		collect(sub)
	}
	for name := range skillNames {
		s := &agentsv1alpha1.AgentSkill{}
		if err := r.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, s); err != nil {
			return in, fmt.Errorf("agentskill %q: %w", name, err)
		}
		in.Skills[name] = s
	}
	for name := range promptNames {
		p := &agentsv1alpha1.AgentPrompt{}
		if err := r.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, p); err != nil {
			return in, fmt.Errorf("agentprompt %q: %w", name, err)
		}
		in.Prompts[name] = p
	}
	for name := range mcpNames {
		m := &agentsv1alpha1.MCPArtifact{}
		if err := r.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, m); err != nil {
			return in, fmt.Errorf("mcpartifact %q: %w", name, err)
		}
		in.MCPServers = append(in.MCPServers, *m)
	}
	return in, nil
}

// resolveInstructions rewrites configMapRef instructions to inline on the
// fetched copy (never the cache-shared original): the adapter consumes Inline
// or defers artifactRef to runtime-side resolution from the pulled bundle (§4.1).
func (r *AgentReleaseReconciler) resolveInstructions(ctx context.Context, ns string, def *agentsv1alpha1.AgentDefinition) error {
	ref := def.Spec.Instructions.ConfigMapRef
	if ref == nil {
		return nil
	}
	cm := &corev1.ConfigMap{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: ns, Name: ref.Name}, cm); err != nil {
		return fmt.Errorf("instructions configmap %q: %w", ref.Name, err)
	}
	text, ok := cm.Data[ref.Key]
	if !ok {
		return fmt.Errorf("instructions configmap %q has no key %q", ref.Name, ref.Key)
	}
	def.Spec.Instructions = agentsv1alpha1.Instructions{Inline: &text}
	return nil
}
