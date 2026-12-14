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
	pb := corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{
			Exec: &corev1.ExecAction{Command: []string{"/custom.sh"}},
		},
	}
	got := LegacyProbe(&pb, "/default.sh")
	assert.Equal(t, &corev1.ExecAction{Command: []string{"/default.sh"}}, got.Exec)
}
