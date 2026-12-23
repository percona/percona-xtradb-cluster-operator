package app

import (
	corev1 "k8s.io/api/core/v1"
)

// Probe is a k8s helper to create Probe object. A probe may only have one
// handler, so the default exec command is added only if the user did not
// set any handler (exec, httpGet, tcpSocket or grpc).
func Probe(pb *corev1.Probe, cmd ...string) *corev1.Probe {
	if pb.Exec == nil && pb.HTTPGet == nil && pb.TCPSocket == nil && pb.GRPC == nil {
		pb.Exec = &corev1.ExecAction{
			Command: cmd,
		}
	}
	return pb
}

// LegacyProbe is the Probe helper used for crVersion < 1.21.0. It overrides
// the exec handler with the default command, but leaves the probe alone if
// the user set a non-exec handler (httpGet, tcpSocket or grpc), because a
// probe with two handlers is rejected by the API server.
func LegacyProbe(pb *corev1.Probe, cmd ...string) *corev1.Probe {
	if pb.HTTPGet != nil || pb.TCPSocket != nil || pb.GRPC != nil {
		return pb
	}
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
