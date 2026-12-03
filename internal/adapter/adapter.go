// Package adapter defines the runtime-adapter contract (design §5.2).
// Adapters are compiled-in for v0.x and pure where possible: Define is a pure
// function of inputs (byte-identical output for identical inputs, no I/O).
package adapter

import (
	"context"
	"errors"
	"fmt"
	"sort"

	agentsv1alpha1 "github.com/weftplane/weftplane-operator/api/v1alpha1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Health is the adapter-reported health of a release (§5.2).
type Health string

const (
	HealthHealthy     Health = "Healthy"
	HealthProgressing Health = "Progressing"
	HealthDegraded    Health = "Degraded"
	HealthUnknown     Health = "Unknown"
)

// ErrAdapterMissing is returned when no adapter handles a runtime value; the
// controller maps it to SyncFailed reason=AdapterMissing with no retry (§6.5).
var ErrAdapterMissing = errors.New("no adapter registered for runtime")

// BundleMeta is the resolved artifact descriptor: OCI manifest+config pulled by
// digest. Custom-agent rendering needs only Artifact; kagent rendering
// consumes Config.
type BundleMeta struct {
	Artifact agentsv1alpha1.ArtifactRef
	// Config is the bundle descriptor config blob (registry C3 schema); nil
	// when the caller has not resolved it.
	Config []byte
}

// RenderInput carries everything Define needs, pre-resolved by the controller
// so Define stays pure. Definition instructions are resolved by the caller:
// Inline is always populated (configMapRef content fetched; artifactRef stays
// for runtime-side resolution from the pulled bundle).
type RenderInput struct {
	Release        *agentsv1alpha1.AgentRelease
	Definition     *agentsv1alpha1.AgentDefinition
	SubDefinitions map[string]*agentsv1alpha1.AgentDefinition
	// Skills and Prompts are pre-fetched by name; the adapter needs the
	// AgentSkill objects themselves (inline procedure text, artifact
	// repository for pull manifests).
	Skills     map[string]*agentsv1alpha1.AgentSkill
	Prompts    map[string]*agentsv1alpha1.AgentPrompt
	Bundle     *BundleMeta
	MCPServers []agentsv1alpha1.MCPArtifact
	Values     map[string]agentsv1alpha1.ValueSource
}

// ObserveInput carries the live child objects the controller watched, in the
// order the adapter rendered them (Observe depends on adapter-internal names).
type ObserveInput struct {
	Release  *agentsv1alpha1.AgentRelease
	Children []client.Object
}

// Observation is the adapter's read of observed child state.
type Observation struct {
	// Available reports whether the primary workload reports ready
	// (Deployment Available / kagent Agent Ready).
	Available bool
	// Observed marks whether the primary workload object exists at all.
	Observed bool
	// Endpoint is the resolved service endpoint, if any.
	Endpoint string
	// Details carries adapter-specific diagnostics for events.
	Details map[string]string
}

// RuntimeAdapter renders one runtime value (§5.2).
type RuntimeAdapter interface {
	// Name is the adapter identifier, equal to the AgentRelease runtime adapter string.
	Name() string
	// For reports whether this adapter handles the given runtime value.
	For(runtime string) bool
	// Define renders the child objects for one release. Pure: same inputs ⇒
	// byte-identical output; no I/O; no cluster reads.
	Define(ctx context.Context, in RenderInput) ([]client.Object, error)
	// Observe maps observed child state to an Observation.
	Observe(ctx context.Context, in ObserveInput) (Observation, error)
	// Health maps an Observation to the release health.
	Health(obs Observation) Health
}

// BundleConsumer is implemented by adapters that render from resolved bundle
// metadata; the controller pulls the release artifact's manifest +
// config before calling Define on such adapters only. Custom-agent rendering
// needs only Artifact — the pod pulls layers at runtime.
type BundleConsumer interface {
	NeedsBundle() bool
}

// RenderError marks a deterministic, fail-closed render refusal with the
// §4.11 SyncFailed reason the controller must surface. Adapters wrap every
// "cannot represent this input" seam so it lands as a named condition rather
// than a generic RenderFailed; the message is the underlying error's.
type RenderError struct {
	// Reason is the SyncFailed condition reason (§4.11 naming).
	Reason string
	// Err is the underlying refusal; its message becomes the condition message.
	Err error
}

func (e *RenderError) Error() string { return e.Err.Error() }
func (e *RenderError) Unwrap() error { return e.Err }

// RuntimeShaper is implemented by adapters that render the release runtime
// shape (spec.runtime replicas/resources/imagePullSecrets/serviceAccountName,
// §4.2) into their children. An adapter that does not implement it is assumed
// to drop the shape: the controller fails closed on any non-default shape
// (RuntimeUnsupported) rather than letting it vanish silently (§4.11).
type RuntimeShaper interface {
	RendersRuntimeShape() bool
}

// PrimaryWorkloadProvider is implemented by adapters whose primary child —
// the object the controller observes post-apply — is not the default
// wp-<release> Deployment (e.g. kagent, whose primary is the Agent CR). The
// returned object carries its GVK, name, and namespace; the controller Gets
// it and passes whatever it finds to Observe.
type PrimaryWorkloadProvider interface {
	PrimaryWorkload(release *agentsv1alpha1.AgentRelease) client.Object
}

// WatchSourceProvider is implemented by adapters that need an informer on an
// external child kind (no vendored typed client) so status changes re-trigger
// reconciliation. Each returned object is a zero-value instance carrying the
// GVK to watch. The controller enqueues the controller-owned AgentRelease.
type WatchSourceProvider interface {
	WatchSources() []client.Object
}

// Registry resolves runtime strings to compiled-in adapters.
type Registry struct {
	byName map[string]RuntimeAdapter
}

// NewRegistry indexes adapters by Name().
func NewRegistry(adapters ...RuntimeAdapter) *Registry {
	r := &Registry{byName: make(map[string]RuntimeAdapter, len(adapters))}
	for _, a := range adapters {
		r.byName[a.Name()] = a
	}
	return r
}

// For returns the adapter handling the runtime value, or ErrAdapterMissing.
func (r *Registry) For(runtime string) (RuntimeAdapter, error) {
	a, ok := r.byName[runtime]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrAdapterMissing, runtime)
	}
	return a, nil
}

// All returns every registered adapter, sorted by name for determinism.
func (r *Registry) All() []RuntimeAdapter {
	names := make([]string, 0, len(r.byName))
	for n := range r.byName {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]RuntimeAdapter, 0, len(names))
	for _, n := range names {
		out = append(out, r.byName[n])
	}
	return out
}
