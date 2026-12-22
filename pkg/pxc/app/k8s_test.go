package app

import (
	"testing"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

func TestProbe(t *testing.T) {
	defaultExec := &corev1.ExecAction{Command: []string{"/default.sh"}}

	tests := map[string]struct {
		probe    corev1.Probe
		expected corev1.Probe
	}{
		"no handler gets the default exec": {
			probe: corev1.Probe{TimeoutSeconds: 5},
			expected: corev1.Probe{
				TimeoutSeconds: 5,
				ProbeHandler:   corev1.ProbeHandler{Exec: defaultExec},
			},
		},
		"tcpSocket is kept": {
			probe: corev1.Probe{
				ProbeHandler: corev1.ProbeHandler{
					TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(3306)},
				},
			},
			expected: corev1.Probe{
				ProbeHandler: corev1.ProbeHandler{
					TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(3306)},
				},
			},
		},
		"httpGet is kept": {
			probe: corev1.Probe{
				ProbeHandler: corev1.ProbeHandler{
					HTTPGet: &corev1.HTTPGetAction{Path: "/healthz", Port: intstr.FromInt32(8080)},
				},
			},
			expected: corev1.Probe{
				ProbeHandler: corev1.ProbeHandler{
					HTTPGet: &corev1.HTTPGetAction{Path: "/healthz", Port: intstr.FromInt32(8080)},
				},
			},
		},
		"custom exec is kept": {
			probe: corev1.Probe{
				ProbeHandler: corev1.ProbeHandler{
					Exec: &corev1.ExecAction{Command: []string{"/custom.sh"}},
				},
			},
			expected: corev1.Probe{
				ProbeHandler: corev1.ProbeHandler{
					Exec: &corev1.ExecAction{Command: []string{"/custom.sh"}},
				},
			},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			pb := tt.probe
			assert.Equal(t, &tt.expected, Probe(&pb, "/default.sh"))
		})
	}
}

func TestLegacyProbe(t *testing.T) {
	customExec := &corev1.ExecAction{Command: []string{"/custom.sh"}}
	defaultExec := &corev1.ExecAction{Command: []string{"/default.sh"}}
	tcpSocket := &corev1.TCPSocketAction{Port: intstr.FromInt32(3306)}
	httpGet := &corev1.HTTPGetAction{Path: "/healthz", Port: intstr.FromInt32(8080)}
	grpc := &corev1.GRPCAction{Port: 9000}

	tests := map[string]struct {
		handler  corev1.ProbeHandler
		expected corev1.ProbeHandler
	}{
		"custom exec is overridden": {
			handler:  corev1.ProbeHandler{Exec: customExec},
			expected: corev1.ProbeHandler{Exec: defaultExec},
		},
		"no handler gets the default exec": {
			expected: corev1.ProbeHandler{Exec: defaultExec},
		},
		"tcpSocket is kept": {
			handler:  corev1.ProbeHandler{TCPSocket: tcpSocket},
			expected: corev1.ProbeHandler{TCPSocket: tcpSocket},
		},
		"httpGet is kept": {
			handler:  corev1.ProbeHandler{HTTPGet: httpGet},
			expected: corev1.ProbeHandler{HTTPGet: httpGet},
		},
		"grpc is kept": {
			handler:  corev1.ProbeHandler{GRPC: grpc},
			expected: corev1.ProbeHandler{GRPC: grpc},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			pb := corev1.Probe{ProbeHandler: tt.handler}
			assert.Equal(t, tt.expected, LegacyProbe(&pb, "/default.sh").ProbeHandler)
		})
	}
}
