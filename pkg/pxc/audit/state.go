package audit

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type State struct {
	RulesHash                string              `json:"rulesHash,omitempty"`
	RefusedRulesHash         string              `json:"refusedRulesHash,omitempty"`
	LastChecked              *metav1.Time        `json:"lastChecked,omitempty"`
	InstallAttemptGeneration int64               `json:"installAttemptGeneration,omitempty"`
	Pods                     map[string]PodState `json:"pods,omitempty"`
}

type PodState struct {
	RulesHash string       `json:"rulesHash,omitempty"`
	StartedAt *metav1.Time `json:"startedAt,omitempty"`
	Rotated   bool         `json:"rotated,omitempty"`
}
