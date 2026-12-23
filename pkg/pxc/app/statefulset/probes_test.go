package statefulset

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	api "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/test"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/version"
)

func TestAppContainer_UserProbeHandler(t *testing.T) {
	tcpSocket := &corev1.TCPSocketAction{Port: intstr.FromInt32(3306)}
	customExec := &corev1.ExecAction{Command: []string{"/custom.sh"}}
	httpGet := &corev1.HTTPGetAction{Path: "/healthz", Port: intstr.FromInt32(8080)}
	grpc := &corev1.GRPCAction{Port: 9000}

	tests := map[string]struct {
		crVersion string
		handler   corev1.ProbeHandler
		// expected handler for each component, which falls back to its own default exec command
		expected func(defaultCmd string) corev1.ProbeHandler
	}{
		"tcpSocket is kept": {
			crVersion: version.Version(),
			handler:   corev1.ProbeHandler{TCPSocket: tcpSocket},
			expected: func(string) corev1.ProbeHandler {
				return corev1.ProbeHandler{TCPSocket: tcpSocket}
			},
		},
		"custom exec is kept": {
			crVersion: version.Version(),
			handler:   corev1.ProbeHandler{Exec: customExec},
			expected: func(string) corev1.ProbeHandler {
				return corev1.ProbeHandler{Exec: customExec}
			},
		},
		"no handler gets the default exec": {
			crVersion: version.Version(),
			expected: func(cmd string) corev1.ProbeHandler {
				return corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{cmd}}}
			},
		},
		"crVersion < 1.21.0 keeps tcpSocket": {
			crVersion: "1.20.0",
			handler:   corev1.ProbeHandler{TCPSocket: tcpSocket},
			expected: func(string) corev1.ProbeHandler {
				return corev1.ProbeHandler{TCPSocket: tcpSocket}
			},
		},
		"crVersion < 1.21.0 keeps httpGet": {
			crVersion: "1.20.0",
			handler:   corev1.ProbeHandler{HTTPGet: httpGet},
			expected: func(string) corev1.ProbeHandler {
				return corev1.ProbeHandler{HTTPGet: httpGet}
			},
		},
		"crVersion < 1.21.0 keeps grpc": {
			crVersion: "1.20.0",
			handler:   corev1.ProbeHandler{GRPC: grpc},
			expected: func(string) corev1.ProbeHandler {
				return corev1.ProbeHandler{GRPC: grpc}
			},
		},
		"crVersion < 1.21.0 always uses the default exec": {
			crVersion: "1.20.0",
			handler:   corev1.ProbeHandler{Exec: customExec},
			expected: func(cmd string) corev1.ProbeHandler {
				return corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{cmd}}}
			},
		},
	}

	newPodSpec := func(h corev1.ProbeHandler) api.PodSpec {
		return api.PodSpec{
			Image:           "test-image",
			ImagePullPolicy: corev1.PullIfNotPresent,
			LivenessProbe:   corev1.Probe{ProbeHandler: h},
			ReadinessProbe:  corev1.Probe{ProbeHandler: h},
		}
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Run("pxc", func(t *testing.T) {
				podSpec := newPodSpec(tt.handler)
				cr := &api.PerconaXtraDBCluster{
					ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "test-ns", UID: "test-uid"},
					Spec: api.PerconaXtraDBClusterSpec{
						CRVersion: tt.crVersion,
						PXC:       &api.PXCSpec{PodSpec: &podSpec},
					},
				}

				c, err := (&Node{cr: cr}).AppContainer(t.Context(), test.BuildFakeClient(cr), &podSpec, "my-secret", cr, nil)
				require.NoError(t, err)
				assert.Equal(t, tt.expected("/var/lib/mysql/readiness-check.sh"), c.ReadinessProbe.ProbeHandler)
				assert.Equal(t, tt.expected("/var/lib/mysql/liveness-check.sh"), c.LivenessProbe.ProbeHandler)
			})

			t.Run("haproxy", func(t *testing.T) {
				podSpec := newPodSpec(tt.handler)
				cr := &api.PerconaXtraDBCluster{
					ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "test-ns", UID: "test-uid"},
					Spec: api.PerconaXtraDBClusterSpec{
						CRVersion: tt.crVersion,
						PXC:       &api.PXCSpec{PodSpec: &api.PodSpec{}},
						HAProxy:   &api.HAProxySpec{PodSpec: podSpec},
					},
				}

				c, err := (&HAProxy{cr: cr}).AppContainer(t.Context(), test.BuildFakeClient(), &cr.Spec.HAProxy.PodSpec, "my-secret", cr, nil)
				require.NoError(t, err)
				assert.Equal(t, tt.expected("/opt/percona/haproxy_readiness_check.sh"), c.ReadinessProbe.ProbeHandler)
				assert.Equal(t, tt.expected("/opt/percona/haproxy_liveness_check.sh"), c.LivenessProbe.ProbeHandler)
			})
		})
	}
}

func TestAppContainer_ProxySQL_UserProbeHandler(t *testing.T) {
	tcpSocket := &corev1.TCPSocketAction{Port: intstr.FromInt32(6032)}

	cr := &api.PerconaXtraDBCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "test-ns", UID: "test-uid"},
		Spec: api.PerconaXtraDBClusterSpec{
			CRVersion: version.Version(),
			PXC:       &api.PXCSpec{PodSpec: &api.PodSpec{}},
			ProxySQL: &api.ProxySQLSpec{
				PodSpec: api.PodSpec{
					Image:           "test-image",
					ImagePullPolicy: corev1.PullIfNotPresent,
					LivenessProbe:   corev1.Probe{ProbeHandler: corev1.ProbeHandler{TCPSocket: tcpSocket}},
					ReadinessProbe:  corev1.Probe{ProbeHandler: corev1.ProbeHandler{TCPSocket: tcpSocket}},
				},
			},
		},
	}

	c, err := (&Proxy{cr: cr}).AppContainer(t.Context(), test.BuildFakeClient(cr), &cr.Spec.ProxySQL.PodSpec, "my-secret", cr, nil)
	require.NoError(t, err)
	assert.Equal(t, corev1.ProbeHandler{TCPSocket: tcpSocket}, c.ReadinessProbe.ProbeHandler)
	assert.Equal(t, corev1.ProbeHandler{TCPSocket: tcpSocket}, c.LivenessProbe.ProbeHandler)
}
