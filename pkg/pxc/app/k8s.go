package app

import (
	"slices"

	corev1 "k8s.io/api/core/v1"
)

// Probe is a k8s helper to create Probe object
func Probe(pb *corev1.Probe, cmd ...string) *corev1.Probe {
	pb.Exec = &corev1.ExecAction{
		Command: cmd,
	}
	return pb
}

// SecretKeySelector is a k8s helper to create SecretKeySelector object
func SecretKeySelector(name, key string) *corev1.SecretKeySelector {
	evs := &corev1.SecretKeySelector{}
	evs.Name = name
	evs.Key = key

	return evs
}

// SecretKeySelectorWithOptional is a k8s helper to create SecretKeySelector object with optional flag
func SecretKeySelectorWithOptional(name, key string, optional bool) *corev1.SecretKeySelector {
	evs := &corev1.SecretKeySelector{}
	evs.Name = name
	evs.Key = key
	evs.Optional = &optional

	return evs
}

// WithoutEmptySecretRefs drops env vars that read from a secret with no name,
// so a storage without credentialsSecret falls back to the IAM role.
func WithoutEmptySecretRefs(envs []corev1.EnvVar) []corev1.EnvVar {
	return slices.DeleteFunc(envs, func(e corev1.EnvVar) bool {
		// Not read from a secret (plain value, configmap, field ref): keep.
		if e.ValueFrom == nil || e.ValueFrom.SecretKeyRef == nil {
			return false
		}
		// Read from a secret: drop only when the secret has no name.
		return e.ValueFrom.SecretKeyRef.Name == ""
	})
}
