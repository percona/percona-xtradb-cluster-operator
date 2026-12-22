package xtrabackup

import (
	"context"
	"testing"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	pxcv1 "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/naming"
)

func TestSidecarServesTLS(t *testing.T) {
	pod := func(containers ...corev1.Container) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "cluster1-pxc-0", Namespace: "ns"},
			Spec:       corev1.PodSpec{Containers: containers},
		}
	}
	cluster := func(crVersion string) *pxcv1.PerconaXtraDBCluster {
		return &pxcv1.PerconaXtraDBCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "cluster1", Namespace: "ns"},
			Spec:       pxcv1.PerconaXtraDBClusterSpec{CRVersion: crVersion},
		}
	}
	tlsEnv := []corev1.EnvVar{{Name: naming.EnvXtrabackupTLSDirs, Value: naming.XtrabackupTLSDirs}}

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
			pod: pod(corev1.Container{Name: naming.ContainerNameXtrabackup, Env: []corev1.EnvVar{{Name: naming.EnvXtrabackupTLSDirs}}}),
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cl := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(tt.pod).Build()

			serves, err := SidecarServesTLS(t.Context(), cl, cluster("1.21.0"), "cluster1-pxc-0")
			require.NoError(t, err)
			assert.Equal(t, tt.expected, serves)
		})
	}

	// If the pod comes back, it has the cluster's setting.
	for crVersion, expected := range map[string]bool{"1.21.0": true, "1.20.0": false} {
		t.Run("missing pod, "+crVersion, func(t *testing.T) {
			cl := fake.NewClientBuilder().WithScheme(scheme.Scheme).Build()

			serves, err := SidecarServesTLS(t.Context(), cl, cluster(crVersion), "cluster1-pxc-0")
			require.NoError(t, err)
			assert.Equal(t, expected, serves)
		})
	}

	t.Run("a failed lookup is an error", func(t *testing.T) {
		cl := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithInterceptorFuncs(interceptor.Funcs{
			Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
				return errors.New("no connection")
			},
		}).Build()

		_, err := SidecarServesTLS(t.Context(), cl, cluster("1.21.0"), "cluster1-pxc-0")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "get pod cluster1-pxc-0")
	})
}
