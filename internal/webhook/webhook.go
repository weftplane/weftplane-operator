// Package webhook implements the §3.4 validating webhook (C2, failurePolicy
// Fail at the chart level): every check the frozen schema could not express in
// CEL — digest-annotation pinning (C2a for inline/remote shapes), cross-resource
// referential checks, allowlist subset, DAG ordering, and cycle detection.
// Policy/Fleet CRs are Gate's to validate; they pass through untouched.
package webhook

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	agentsv1alpha1 "github.com/weftplane/weftplane-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

var digestRE = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

// placeholderRE extracts the first path segment of Go-style {{.var}}
// placeholders (§4.5); segment membership in spec.variables is the C2 check.
var placeholderRE = regexp.MustCompile(`\{\{\s*\.([A-Za-z0-9_]+)`)

// Validators is one CustomValidator per validated kind. AgentPolicy and
// AgentFleet pass through untouched (Gate's contract, C5/C7) — they still
// register handlers because the §3.4 VWC lists all 8 kinds and an unhandled
// path would deny under failurePolicy=Fail.
type Validators struct {
	Reader client.Reader // APIReader — admission must not read a lagging cache
}

// digestAnnotation validates the §4.0 pin at admission. expected != "" requires
// equality with the spec digest; expected == "" requires presence and format
// only (C2a: inline/remote have no spec digest to equal, and a bare
// non-digest annotation is rejected rather than ignored).
func digestAnnotation(ann map[string]string, expected string, path *field.Path) *field.Error {
	v, ok := ann[agentsv1alpha1.AnnDigest]
	switch {
	case !ok:
		return field.Invalid(path, v, fmt.Sprintf("annotation %s is required (§4.0)", agentsv1alpha1.AnnDigest))
	case !digestRE.MatchString(v):
		return field.Invalid(path, v, fmt.Sprintf("annotation %s must be sha256:<64 hex>", agentsv1alpha1.AnnDigest))
	case expected != "" && v != expected:
		return field.Invalid(path, v, fmt.Sprintf("annotation %s must equal the spec digest", agentsv1alpha1.AnnDigest))
	}
	return nil
}

const agentGroup = "agents.weftplane.io"

func invalid(kind, name string, errs field.ErrorList) error {
	if len(errs) == 0 {
		return nil
	}
	return apierrors.NewInvalid(schema.GroupKind{Group: agentGroup, Kind: kind}, name, errs)
}

// lookupMessage formats a referential lookup failure. NotFound is the
// actionable dangling-reference case; any other error (RBAC, transport) must
// surface verbatim rather than collapse to "does not exist".
func lookupMessage(kind, subject string, err error) string {
	ref := kind
	if subject != "" {
		ref = fmt.Sprintf("%s %q", kind, subject)
	}
	if apierrors.IsNotFound(err) {
		return fmt.Sprintf("referenced %s does not exist", ref)
	}
	return fmt.Sprintf("referenced %s lookup failed: %v", ref, err)
}

// isStatusWrite reports whether admission is for a */status subresource
// update. Status writes skip external referential reads so controllers can
// persist failure status after the referenced objects disappear.
func isStatusWrite(ctx context.Context) bool {
	req, err := admission.RequestFromContext(ctx)
	return err == nil && req.SubResource == "status"
}

// validateRelease covers C2 rows 1-2 for AgentRelease: annotation required,
// formatted, equal to spec.artifact.digest; ServiceAccountName resolves
// in-namespace (§7.1 webhook check — secrets are never checked);
// and the fleet-revision monotonicity rule (old is nil on CREATE).
//
// Status-subresource writes skip the digest/annotation checks (a legacy object
// with a stale pin must still be able to persist controller status) and the
// external ServiceAccount lookup, while retaining fleet-revision checks.
func (v *Validators) validateRelease(ctx context.Context, old, r *agentsv1alpha1.AgentRelease) error {
	var errs field.ErrorList
	statusWrite := isStatusWrite(ctx)
	if !statusWrite {
		if e := digestAnnotation(r.Annotations, r.Spec.Artifact.Digest,
			field.NewPath("metadata").Key("annotations")); e != nil {
			errs = append(errs, e)
		}
	}
	fleetRevisionCheck(old, r, &errs)
	if sa := r.Spec.Runtime.ServiceAccountName; sa != "" && !statusWrite {
		if err := v.Reader.Get(ctx, types.NamespacedName{Namespace: r.Namespace, Name: sa}, &corev1.ServiceAccount{}); err != nil {
			errs = append(errs, field.Invalid(field.NewPath("spec", "runtime", "serviceAccountName"), sa,
				fmt.Sprintf("must resolve to an existing ServiceAccount in-namespace: %v", err)))
		}
	}
	return invalid("AgentRelease", r.Name, errs)
}

// fleetRevisionCheck enforces the monotonicity rule: a fleet-revision annotation below the
// recorded status.appliedFleetRevision is denied (FleetRevisionRegression), and
// once appliedFleetRevision > 0 the annotation may not be removed
// (FleetRevisionStripped) — strip-then-regress must not bypass the rule.
func fleetRevisionCheck(old, new *agentsv1alpha1.AgentRelease, errs *field.ErrorList) {
	path := field.NewPath("metadata").Key("annotations").Key(agentsv1alpha1.AnnFleetRevision)
	ann := new.Annotations[agentsv1alpha1.AnnFleetRevision]
	if old == nil || old.Status.AppliedFleetRevision == 0 {
		if ann != "" {
			if _, err := strconv.ParseInt(ann, 10, 64); err != nil {
				*errs = append(*errs, field.Invalid(path, ann, "must be an integer"))
			}
		}
		return
	}
	if ann == "" {
		*errs = append(*errs, field.Invalid(path, nil,
			"may not be removed once status.appliedFleetRevision > 0 (FleetRevisionStripped, S1.3)"))
		return
	}
	v, err := strconv.ParseInt(ann, 10, 64)
	if err != nil {
		*errs = append(*errs, field.Invalid(path, ann, "must be an integer"))
		return
	}
	if v < old.Status.AppliedFleetRevision {
		*errs = append(*errs, field.Invalid(path, ann,
			fmt.Sprintf("regression below status.appliedFleetRevision %d is denied (FleetRevisionRegression, S1.3)", old.Status.AppliedFleetRevision)))
	}
}

// validateSkill: annotation required; equality applies only to artifact
// sources (C2a: inline pins are format-checked only).
func validateSkill(s *agentsv1alpha1.AgentSkill) error {
	expected := ""
	if art := s.Spec.Source.Artifact; art != nil {
		expected = art.Digest
	}
	var errs field.ErrorList
	if e := digestAnnotation(s.Annotations, expected, field.NewPath("metadata").Key("annotations")); e != nil {
		errs = append(errs, e)
	}
	return invalid("AgentSkill", s.Name, errs)
}

// validatePrompt mirrors validateSkill and, for inline prompts, requires every
// template placeholder to name a declared variable (C2 row: placeholders ⊆
// variables — RE2 extraction is not expressible in CEL). Artifact prompts are
// checked by the adapter after the OCI pull resolves their templates.
func validatePrompt(p *agentsv1alpha1.AgentPrompt) error {
	expected := ""
	if art := p.Spec.Source.Artifact; art != nil {
		expected = art.Digest
	}
	var errs field.ErrorList
	if e := digestAnnotation(p.Annotations, expected, field.NewPath("metadata").Key("annotations")); e != nil {
		errs = append(errs, e)
	}
	if in := p.Spec.Source.Inline; in != nil {
		vars := map[string]bool{}
		for _, v := range p.Spec.Variables {
			vars[v.Name] = true
		}
		tplPath := field.NewPath("spec", "source", "inline", "templates")
		for i, t := range in.Templates {
			for _, m := range placeholderRE.FindAllStringSubmatch(t.Template, -1) {
				if !vars[m[1]] {
					errs = append(errs, field.Invalid(tplPath.Index(i).Child("template"), m[1],
						"placeholder is not a declared variable"))
				}
			}
		}
	}
	return invalid("AgentPrompt", p.Name, errs)
}

// validateMCP: annotation equals the image digest for image sources,
// format-checked only for remote (C2a), exempt for stdio (§4.0 scopes the pin
// to image/remote). Tools names must be unique.
func validateMCP(m *agentsv1alpha1.MCPArtifact) error {
	var errs field.ErrorList
	switch {
	case m.Spec.Source.Image != nil:
		if e := digestAnnotation(m.Annotations, m.Spec.Source.Image.Digest, field.NewPath("metadata").Key("annotations")); e != nil {
			errs = append(errs, e)
		}
	case m.Spec.Source.Remote != nil:
		if e := digestAnnotation(m.Annotations, "", field.NewPath("metadata").Key("annotations")); e != nil {
			errs = append(errs, e)
		}
	}
	seen := map[string]bool{}
	toolsPath := field.NewPath("spec", "tools")
	for i, t := range m.Spec.Tools {
		if seen[t.Name] {
			errs = append(errs, field.Duplicate(toolsPath.Index(i).Child("name"), t.Name))
		}
		seen[t.Name] = true
	}
	return invalid("MCPArtifact", m.Name, errs)
}

// sandboxNamespacePrefix is the operator's per-run sandbox namespace shape
// (the controller package's SandboxNamespacePrefix); matching namespaces are
// operator-reserved.
const sandboxNamespacePrefix = "wp-sbx-"

// validateDefinition: cross-resource referential checks (§3.4 rule 2) —
// allowlist ⊆ MCPArtifact tools, skill/prompt pinned-digest three-way match,
// sub-agents exist with no cycles beyond one level.
//
// Sandbox-materialized definitions (§5.7) skip these checks: the operator
// applies the run's spec.definition into wp-sbx-<runId>, where the
// referenced objects intentionally do not exist (tools route through the
// Gateway MCP proxy; skills/prompts/sub-agents are refused outright by the
// controller's validateSandboxDefinition). The owning SandboxRun's
// DigestMismatch gate is their validation — the namespace-shape check here
// would otherwise refuse every provisioning run.
func (v *Validators) validateDefinition(ctx context.Context, d *agentsv1alpha1.AgentDefinition) error {
	if strings.HasPrefix(d.Namespace, sandboxNamespacePrefix) || isStatusWrite(ctx) {
		return nil
	}
	var errs field.ErrorList
	ns := d.Namespace
	toolsPath := field.NewPath("spec", "tools")
	for i, tr := range d.Spec.Tools {
		m := &agentsv1alpha1.MCPArtifact{}
		if err := v.Reader.Get(ctx, types.NamespacedName{Namespace: ns, Name: tr.MCPRef.Name}, m); err != nil {
			errs = append(errs, field.Invalid(toolsPath.Index(i).Child("mcpRef", "name"), tr.MCPRef.Name,
				lookupMessage("MCPArtifact", "", err)))
			continue
		}
		exposed := map[string]bool{}
		for _, t := range m.Spec.Tools {
			exposed[t.Name] = true
		}
		for j, name := range tr.Tools {
			if !exposed[name] {
				errs = append(errs, field.Invalid(toolsPath.Index(i).Child("tools").Index(j), name,
					fmt.Sprintf("tool %q is not exposed by MCPArtifact %q", name, tr.MCPRef.Name)))
			}
		}
	}
	skillsPath := field.NewPath("spec", "skills")
	for i, pr := range d.Spec.Skills {
		if e := v.pinnedDigest(ctx, ns, "AgentSkill", pr, skillsPath.Index(i).Child("ref")); e != nil {
			errs = append(errs, e)
		}
	}
	promptsPath := field.NewPath("spec", "prompts")
	for i, pr := range d.Spec.Prompts {
		if e := v.pinnedDigest(ctx, ns, "AgentPrompt", pr, promptsPath.Index(i).Child("ref")); e != nil {
			errs = append(errs, e)
		}
	}
	subsPath := field.NewPath("spec", "subAgents")
	for i, sa := range d.Spec.SubAgents {
		if err := v.checkSubGraph(ctx, ns, sa.Name, d.Name, subsPath.Index(i).Child("name")); err != nil {
			errs = append(errs, err)
		}
	}
	return invalid("AgentDefinition", d.Name, errs)
}

// pinnedDigest three-way-checks a PinnedRef: the referenced object exists and,
// for artifact sources, the pinned digest equals the object's spec digest; for
// inline sources it equals the object's §4.0 annotation (the pin of the
// embodied content).
func (v *Validators) pinnedDigest(ctx context.Context, ns, kind string, pr agentsv1alpha1.PinnedRef, path *field.Path) *field.Error {
	key := types.NamespacedName{Namespace: ns, Name: pr.Ref.Name}
	switch kind {
	case "AgentSkill":
		obj := &agentsv1alpha1.AgentSkill{}
		if err := v.Reader.Get(ctx, key, obj); err != nil {
			return field.Invalid(path, pr.Ref.Name, lookupMessage("AgentSkill", "", err))
		}
		if art := obj.Spec.Source.Artifact; art != nil {
			if pr.Ref.Digest != art.Digest {
				return field.Invalid(path.Child("digest"), pr.Ref.Digest,
					"pinned digest does not equal the AgentSkill's artifact digest")
			}
		} else if pr.Ref.Digest != obj.Annotations[agentsv1alpha1.AnnDigest] {
			return field.Invalid(path.Child("digest"), pr.Ref.Digest,
				"pinned digest does not equal the inline AgentSkill's annotation")
		}
	case "AgentPrompt":
		obj := &agentsv1alpha1.AgentPrompt{}
		if err := v.Reader.Get(ctx, key, obj); err != nil {
			return field.Invalid(path, pr.Ref.Name, lookupMessage("AgentPrompt", "", err))
		}
		if art := obj.Spec.Source.Artifact; art != nil {
			if pr.Ref.Digest != art.Digest {
				return field.Invalid(path.Child("digest"), pr.Ref.Digest,
					"pinned digest does not equal the AgentPrompt's artifact digest")
			}
		} else if pr.Ref.Digest != obj.Annotations[agentsv1alpha1.AnnDigest] {
			return field.Invalid(path.Child("digest"), pr.Ref.Digest,
				"pinned digest does not equal the inline AgentPrompt's annotation")
		}
	}
	return nil
}

// checkSubGraph walks the sub-agent graph from name and rejects any cycle
// (the schema blocks self-reference; this blocks A→B→A and deeper).
// The walk is bounded by the visited set.
func (v *Validators) checkSubGraph(ctx context.Context, ns, name, root string, path *field.Path) *field.Error {
	visited := map[string]bool{}
	stack := []string{name}
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if visited[cur] {
			continue
		}
		visited[cur] = true
		if cur == root {
			return field.Invalid(path, name,
				fmt.Sprintf("sub-agent graph contains a cycle reaching %q (D-op-11)", root))
		}
		sub := &agentsv1alpha1.AgentDefinition{}
		if err := v.Reader.Get(ctx, types.NamespacedName{Namespace: ns, Name: cur}, sub); err != nil {
			return field.Invalid(path, name, lookupMessage("AgentDefinition", cur, err))
		}
		for _, next := range sub.Spec.SubAgents {
			stack = append(stack, next.Name)
		}
	}
	return nil
}

// validateWorkflow: DependsOn references earlier steps only (positional rule,
// §4.8) and step names are unique so the ordering is well-defined.
func validateWorkflow(w *agentsv1alpha1.AgentWorkflow) error {
	var errs field.ErrorList
	index := map[string]int{}
	stepsPath := field.NewPath("spec", "steps")
	for i, s := range w.Spec.Steps {
		if _, dup := index[s.Name]; dup {
			errs = append(errs, field.Duplicate(stepsPath.Index(i).Child("name"), s.Name))
			continue
		}
		index[s.Name] = i
	}
	for i, s := range w.Spec.Steps {
		for j, dep := range s.DependsOn {
			pos, ok := index[dep]
			if !ok {
				errs = append(errs, field.Invalid(stepsPath.Index(i).Child("dependsOn").Index(j), dep,
					"references a step that does not exist"))
			} else if pos >= i {
				errs = append(errs, field.Invalid(stepsPath.Index(i).Child("dependsOn").Index(j), dep,
					"must reference an earlier step"))
			}
		}
	}
	return invalid("AgentWorkflow", w.Name, errs)
}

// Register wires every validator into the manager's webhook server. Call only
// when the chart provisions certs (full installs); standalone skips this
// and relies on the reconcile backstops. Auto-generated paths:
// /validate-agents-weftplane-io-v1alpha1-<resource>.
func Register(mgr manager.Manager, reader client.Reader) error {
	v := &Validators{Reader: reader}
	if err := ctrl.NewWebhookManagedBy(mgr, &agentsv1alpha1.AgentRelease{}).
		WithValidator(&releaseValidator{v}).Complete(); err != nil {
		return fmt.Errorf("register webhook for AgentRelease: %w", err)
	}
	if err := ctrl.NewWebhookManagedBy(mgr, &agentsv1alpha1.AgentDefinition{}).
		WithValidator(&definitionValidator{v}).Complete(); err != nil {
		return fmt.Errorf("register webhook for AgentDefinition: %w", err)
	}
	if err := ctrl.NewWebhookManagedBy(mgr, &agentsv1alpha1.AgentSkill{}).
		WithValidator(&skillValidator{}).Complete(); err != nil {
		return fmt.Errorf("register webhook for AgentSkill: %w", err)
	}
	if err := ctrl.NewWebhookManagedBy(mgr, &agentsv1alpha1.AgentPrompt{}).
		WithValidator(&promptValidator{}).Complete(); err != nil {
		return fmt.Errorf("register webhook for AgentPrompt: %w", err)
	}
	if err := ctrl.NewWebhookManagedBy(mgr, &agentsv1alpha1.MCPArtifact{}).
		WithValidator(&mcpValidator{}).Complete(); err != nil {
		return fmt.Errorf("register webhook for MCPArtifact: %w", err)
	}
	if err := ctrl.NewWebhookManagedBy(mgr, &agentsv1alpha1.AgentWorkflow{}).
		WithValidator(&workflowValidator{}).Complete(); err != nil {
		return fmt.Errorf("register webhook for AgentWorkflow: %w", err)
	}
	// Pass-through: Gate validates these (C5/C7); the operator webhook only
	// keeps the §3.4 eight-rule surface servable.
	if err := ctrl.NewWebhookManagedBy(mgr, &agentsv1alpha1.AgentPolicy{}).
		WithValidator(&passThroughValidator[*agentsv1alpha1.AgentPolicy]{}).Complete(); err != nil {
		return fmt.Errorf("register webhook for AgentPolicy: %w", err)
	}
	if err := ctrl.NewWebhookManagedBy(mgr, &agentsv1alpha1.AgentFleet{}).
		WithValidator(&passThroughValidator[*agentsv1alpha1.AgentFleet]{}).Complete(); err != nil {
		return fmt.Errorf("register webhook for AgentFleet: %w", err)
	}
	return nil
}

// passThroughValidator admits everything for kinds another component owns.
type passThroughValidator[T runtime.Object] struct{}

func (passThroughValidator[T]) ValidateCreate(context.Context, T) (admission.Warnings, error) {
	return nil, nil
}

func (passThroughValidator[T]) ValidateUpdate(context.Context, T, T) (admission.Warnings, error) {
	return nil, nil
}

func (passThroughValidator[T]) ValidateDelete(context.Context, T) (admission.Warnings, error) {
	return nil, nil
}

type releaseValidator struct{ v *Validators }

func (r *releaseValidator) ValidateCreate(ctx context.Context, obj *agentsv1alpha1.AgentRelease) (admission.Warnings, error) {
	return nil, r.v.validateRelease(ctx, nil, obj)
}

func (r *releaseValidator) ValidateUpdate(ctx context.Context, oldObj, newObj *agentsv1alpha1.AgentRelease) (admission.Warnings, error) {
	return nil, r.v.validateRelease(ctx, oldObj, newObj)
}

func (r *releaseValidator) ValidateDelete(context.Context, *agentsv1alpha1.AgentRelease) (admission.Warnings, error) {
	return nil, nil
}

type definitionValidator struct{ v *Validators }

func (d *definitionValidator) ValidateCreate(ctx context.Context, obj *agentsv1alpha1.AgentDefinition) (admission.Warnings, error) {
	return nil, d.v.validateDefinition(ctx, obj)
}

func (d *definitionValidator) ValidateUpdate(ctx context.Context, _, newObj *agentsv1alpha1.AgentDefinition) (admission.Warnings, error) {
	return nil, d.v.validateDefinition(ctx, newObj)
}

func (d *definitionValidator) ValidateDelete(context.Context, *agentsv1alpha1.AgentDefinition) (admission.Warnings, error) {
	return nil, nil
}

type skillValidator struct{}

func (s *skillValidator) ValidateCreate(_ context.Context, obj *agentsv1alpha1.AgentSkill) (admission.Warnings, error) {
	return nil, validateSkill(obj)
}

func (s *skillValidator) ValidateUpdate(_ context.Context, _, newObj *agentsv1alpha1.AgentSkill) (admission.Warnings, error) {
	return nil, validateSkill(newObj)
}

func (s *skillValidator) ValidateDelete(context.Context, *agentsv1alpha1.AgentSkill) (admission.Warnings, error) {
	return nil, nil
}

type promptValidator struct{}

func (p *promptValidator) ValidateCreate(_ context.Context, obj *agentsv1alpha1.AgentPrompt) (admission.Warnings, error) {
	return nil, validatePrompt(obj)
}

func (p *promptValidator) ValidateUpdate(_ context.Context, _, newObj *agentsv1alpha1.AgentPrompt) (admission.Warnings, error) {
	return nil, validatePrompt(newObj)
}

func (p *promptValidator) ValidateDelete(context.Context, *agentsv1alpha1.AgentPrompt) (admission.Warnings, error) {
	return nil, nil
}

type mcpValidator struct{}

func (m *mcpValidator) ValidateCreate(_ context.Context, obj *agentsv1alpha1.MCPArtifact) (admission.Warnings, error) {
	return nil, validateMCP(obj)
}

func (m *mcpValidator) ValidateUpdate(_ context.Context, _, newObj *agentsv1alpha1.MCPArtifact) (admission.Warnings, error) {
	return nil, validateMCP(newObj)
}

func (m *mcpValidator) ValidateDelete(context.Context, *agentsv1alpha1.MCPArtifact) (admission.Warnings, error) {
	return nil, nil
}

type workflowValidator struct{}

func (w *workflowValidator) ValidateCreate(_ context.Context, obj *agentsv1alpha1.AgentWorkflow) (admission.Warnings, error) {
	return nil, validateWorkflow(obj)
}

func (w *workflowValidator) ValidateUpdate(_ context.Context, _, newObj *agentsv1alpha1.AgentWorkflow) (admission.Warnings, error) {
	return nil, validateWorkflow(newObj)
}

func (w *workflowValidator) ValidateDelete(context.Context, *agentsv1alpha1.AgentWorkflow) (admission.Warnings, error) {
	return nil, nil
}
