package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// WorkflowRetry is the per-step retry policy (§4.8).
type WorkflowRetry struct {
	// +kubebuilder:validation:Minimum=1
	MaxAttempts int32  `json:"maxAttempts"`
	Backoff     string `json:"backoff,omitempty"`
}

// WorkflowStep is one DAG node (§4.8).
type WorkflowStep struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
	// AgentRef is an AgentDefinition in the same namespace.
	AgentRef LocalObjectRef `json:"agentRef"`
	// DependsOn references earlier steps only (CEL rule on AgentWorkflowSpec);
	// maxItems and the item bound keep the rule static cost estimate inside the
	// CRD admission budget.
	// +kubebuilder:validation:MaxItems=20
	// +kubebuilder:validation:items:MaxLength=253
	DependsOn    []string          `json:"dependsOn,omitempty"`
	InputMapping map[string]string `json:"inputMapping,omitempty"`
	Retry        *WorkflowRetry    `json:"retry,omitempty"`
}

// WorkflowTrigger is manual | event (§4.8).
type WorkflowTrigger struct {
	// Type is manual | event.
	// +kubebuilder:validation:Enum=manual;event
	Type string `json:"type"`
	// Event is the event name when Type is event.
	Event string `json:"event,omitempty"`
}

// AgentWorkflowSpec is the multi-agent DAG spec (§4.8). The dependsOn rule needs
// steps and dependsOn bounds — the CRD admission static cost estimator charges
// unbounded comprehensions at an astronomically worst case and rejects the rule.
// +kubebuilder:validation:XValidation:rule="!has(self.steps) || self.steps.all(s, !has(s.dependsOn) || s.dependsOn.all(d, self.steps.exists(t, t.name == d && self.steps.indexOf(t) < self.steps.indexOf(s))))",message="dependsOn must reference earlier steps only (design-operator.md §4.8)"
type AgentWorkflowSpec struct {
	// Steps is the DAG; maxItems bounds the dependsOn rule static cost estimate.
	// +kubebuilder:validation:MaxItems=30
	Steps    []WorkflowStep    `json:"steps"`
	Triggers []WorkflowTrigger `json:"triggers,omitempty"`
	Timeout  string            `json:"timeout,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,path=agentworkflows,singular=agentworkflow
// +kubebuilder:storageversion

// AgentWorkflow is specified but NOT implemented in v0.x (§4.8, NG5): CRs are
// accepted and inert — no controller reconciles them, and absence of status means
// "not implemented". A future controller must not auto-execute pre-existing CRs:
// execution requires an explicit agents.weftplane.io/workflow-ack: "true"
// annotation set post-upgrade by a human.
type AgentWorkflow struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec AgentWorkflowSpec `json:"spec"`

	// +kubebuilder:validation:Optional
	// Absent status is valid (§4.8): "not implemented" — an empty-object
	// required status would prune to nothing and make CRs uncreatable.
	Status AgentWorkflowStatus `json:"status,omitempty"`
}

// AgentWorkflowStatus is intentionally empty in v0.x (post-GA: step conditions, DAG state).
type AgentWorkflowStatus struct{}

// +kubebuilder:object:root=true

// AgentWorkflowList contains a list of AgentWorkflow.
type AgentWorkflowList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AgentWorkflow `json:"items"`
}

func init() {
	SchemeBuilder.Register(&AgentWorkflow{}, &AgentWorkflowList{})
}
