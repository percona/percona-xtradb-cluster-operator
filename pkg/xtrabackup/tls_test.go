package xtrabackup

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/percona/percona-xtradb-cluster-operator/pkg/naming"
)

func TestSidecarServesTLS(t *testing.T) {
	pod := func(containers ...corev1.Container) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "cluster1-pxc-0", Namespace: "ns"},
			Spec:       corev1.PodSpec{Containers: containers},
		}
	}
	tlsEnv := []corev1.EnvVar{{Name: naming.EnvXtrabackupTLSDir, Value: naming.SSLInternalMountPath}}

	tests := map[string]struct {
		pod      *corev1.Pod
		expected bool
	}{
		"sidecar with TLS": {
			pod:      pod(corev1.Container{Name: naming.ContainerNamePXC}, corev1.Container{Name: naming.ContainerNameXtrabackup, Env: tlsEnv}),
			expected: true,
		},
		"sidecar without TLS": {
			pod: pod(corev1.Container{Name: naming.ContainerNameXtrabackup}),
		},
		"the setting on another container": {
			pod: pod(corev1.Container{Name: naming.ContainerNamePXC, Env: tlsEnv}, corev1.Container{Name: naming.ContainerNameXtrabackup}),
		},
		"empty folder": {
			pod: pod(corev1.Container{Name: naming.ContainerNameXtrabackup, Env: []corev1.EnvVar{{Name: naming.EnvXtrabackupTLSDir}}}),
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cl := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(tt.pod).Build()

			serves, err := SidecarServesTLS(t.Context(), cl, "ns", "cluster1-pxc-0")
			require.NoError(t, err)
			assert.Equal(t, tt.expected, serves)
		})
	}

	t.Run("missing pod", func(t *testing.T) {
		cl := fake.NewClientBuilder().WithScheme(scheme.Scheme).Build()

		_, err := SidecarServesTLS(t.Context(), cl, "ns", "cluster1-pxc-0")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "get pod cluster1-pxc-0")
	})
}
