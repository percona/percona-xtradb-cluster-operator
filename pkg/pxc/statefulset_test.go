package pxc_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/app/statefulset"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/users"
)

func TestStatefulSetPMMReadOnlyRootFilesystem(t *testing.T) {
	userTmpVolume := corev1.Volume{
		Name: "tmp",
		VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "user-tmp"},
		},
	}
	newPodSpec := func() api.PodSpec {
		return api.PodSpec{
			Size:              3,
			EnvVarsSecretName: "env-vars",
			VolumeSpec:        &api.VolumeSpec{EmptyDir: &corev1.EmptyDirVolumeSource{}},
		}
	}

	components := map[string]struct {
		newApp  func(cr *api.PerconaXtraDBCluster) api.StatefulApp
		podSpec func(cr *api.PerconaXtraDBCluster) *api.PodSpec
	}{
		"pxc": {
			newApp:  statefulset.NewNode,
			podSpec: func(cr *api.PerconaXtraDBCluster) *api.PodSpec { return cr.Spec.PXC.PodSpec },
		},
		"haproxy": {
			newApp:  statefulset.NewHAProxy,
			podSpec: func(cr *api.PerconaXtraDBCluster) *api.PodSpec { return &cr.Spec.HAProxy.PodSpec },
		},
		"proxysql": {
			newApp:  statefulset.NewProxy,
			podSpec: func(cr *api.PerconaXtraDBCluster) *api.PodSpec { return &cr.Spec.ProxySQL.PodSpec },
		},
	}

	tests := map[string]struct {
		crVersion              string
		readOnlyRootFilesystem bool
		wantTmpMount           bool
	}{
		"read-only root filesystem": {
			crVersion:              "1.21.0",
			readOnlyRootFilesystem: true,
			wantTmpMount:           true,
		},
		"writable root filesystem": {
			crVersion: "1.21.0",
		},
		"read-only root filesystem before 1.21.0": {
			crVersion:              "1.20.0",
			readOnlyRootFilesystem: true,
		},
	}

	volumeGetter := func(_ context.Context, _, volumeName, _ string, _ bool) (corev1.Volume, error) {
		return corev1.Volume{Name: volumeName}, nil
	}

	for componentName, component := range components {
		for name, tt := range tests {
			t.Run(componentName+"/"+name, func(t *testing.T) {
				pxcPodSpec := newPodSpec()
				haproxyPodSpec := newPodSpec()
				haproxyPodSpec.SidecarVolumes = []corev1.Volume{userTmpVolume}
				proxysqlPodSpec := newPodSpec()
				proxysqlPodSpec.ExtraPVCs = []api.ExtraPVC{{Name: "tmp", ClaimName: "user-tmp", MountPath: "/user-tmp"}}
				cr := &api.PerconaXtraDBCluster{
					ObjectMeta: metav1.ObjectMeta{Name: "cluster1", Namespace: "pxc"},
					Spec: api.PerconaXtraDBClusterSpec{
						CRVersion: tt.crVersion,
						InitContainer: api.InitContainerSpec{
							Resources: &corev1.ResourceRequirements{},
						},
						PXC: &api.PXCSpec{PodSpec: &pxcPodSpec},
						HAProxy: &api.HAProxySpec{
							PodSpec:        haproxyPodSpec,
							ExposeReplicas: &api.ReplicasServiceExpose{},
						},
						ProxySQL: &api.ProxySQLSpec{PodSpec: proxysqlPodSpec},
						PMM: &api.PMMSpec{
							Enabled: true,
							ContainerSecurityContext: &corev1.SecurityContext{
								ReadOnlyRootFilesystem: &tt.readOnlyRootFilesystem,
							},
						},
					},
				}
				secret := &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "internal-cluster1", Namespace: "pxc"},
					Data:       map[string][]byte{users.PMMServerToken: []byte("token")},
				}
				cl := fake.NewClientBuilder().WithScheme(scheme.Scheme).Build()

				sts, err := pxc.StatefulSet(t.Context(), cl, component.newApp(cr), component.podSpec(cr), cr, secret, "init-image", volumeGetter)
				require.NoError(t, err)

				var pmmC *corev1.Container
				for i, c := range sts.Spec.Template.Spec.Containers {
					if c.Name == "pmm-client" {
						pmmC = &sts.Spec.Template.Spec.Containers[i]
					}
				}
				require.NotNil(t, pmmC)

				tmpMount := corev1.VolumeMount{Name: "pmm-tmp", MountPath: "/tmp"}
				tmpVolume := corev1.Volume{
					Name:         "pmm-tmp",
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
				}
				if tt.wantTmpMount {
					assert.Contains(t, pmmC.VolumeMounts, tmpMount)
					assert.Contains(t, sts.Spec.Template.Spec.Volumes, tmpVolume)
				} else {
					assert.NotContains(t, pmmC.VolumeMounts, tmpMount)
					assert.NotContains(t, sts.Spec.Template.Spec.Volumes, tmpVolume)
				}

				// volumes named tmp in the custom resource must not clash with the PMM volume
				if componentName != "pxc" {
					var tmpVolumes []corev1.Volume
					for _, v := range sts.Spec.Template.Spec.Volumes {
						if v.Name == "tmp" {
							tmpVolumes = append(tmpVolumes, v)
						}
					}
					assert.Equal(t, []corev1.Volume{userTmpVolume}, tmpVolumes)
				}
			})
		}
	}
}
