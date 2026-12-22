package pxc_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/features"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/naming"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/app/statefulset"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/users"
)

func TestStatefulSetXtrabackupUserSecret(t *testing.T) {
	volumeGetter := func(_ context.Context, _, volumeName, _ string, _ bool) (corev1.Volume, error) {
		return corev1.Volume{Name: volumeName}, nil
	}

	tests := map[string]struct {
		crVersion   string
		gateEnabled bool
		wantSidecar bool
		wantSecret  bool
	}{
		"1.21.0":                      {crVersion: "1.21.0", gateEnabled: true, wantSidecar: true, wantSecret: true},
		"before 1.21.0":               {crVersion: "1.20.0", gateEnabled: true, wantSidecar: true},
		"1.21.0 without feature gate": {crVersion: "1.21.0"},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			gate := features.NewGate()
			require.NoError(t, gate.SetFromMap(map[string]bool{string(features.XtrabackupSidecar): tt.gateEnabled}))
			ctx := features.NewContextWithGate(t.Context(), gate)

			cr := &api.PerconaXtraDBCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "cluster1", Namespace: "pxc"},
				Spec: api.PerconaXtraDBClusterSpec{
					CRVersion:     tt.crVersion,
					SecretsName:   "cluster1-secrets",
					InitContainer: api.InitContainerSpec{Resources: &corev1.ResourceRequirements{}},
					Backup:        &api.BackupSpec{Image: "backup-image"},
					PXC: &api.PXCSpec{PodSpec: &api.PodSpec{
						Size:       3,
						VolumeSpec: &api.VolumeSpec{EmptyDir: &corev1.EmptyDirVolumeSource{}},
					}},
				},
			}
			secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "internal-cluster1", Namespace: "pxc"}}
			cl := fake.NewClientBuilder().WithScheme(scheme.Scheme).Build()

			sts, err := pxc.StatefulSet(ctx, cl, statefulset.NewNode(cr), cr.Spec.PXC.PodSpec, cr, secret, "init-image", volumeGetter)
			require.NoError(t, err)

			var sidecar *corev1.Container
			for i, c := range sts.Spec.Template.Spec.Containers {
				if c.Name == "xtrabackup" {
					sidecar = &sts.Spec.Template.Spec.Containers[i]
				}
			}
			assert.Equal(t, tt.wantSidecar, sidecar != nil)

			var volume *corev1.Volume
			for i, v := range sts.Spec.Template.Spec.Volumes {
				if v.Name == naming.XtrabackupUserSecretVolumeName {
					volume = &sts.Spec.Template.Spec.Volumes[i]
				}
			}

			mount := corev1.VolumeMount{
				Name:      naming.XtrabackupUserSecretVolumeName,
				MountPath: naming.MySQLUsersSecretMountPath,
				ReadOnly:  true,
			}
			if !tt.wantSecret {
				assert.Nil(t, volume)
				if sidecar != nil {
					assert.NotContains(t, sidecar.VolumeMounts, mount)
				}
				return
			}

			assert.Contains(t, sidecar.VolumeMounts, mount)
			require.NotNil(t, volume)
			assert.Equal(t, "internal-cluster1", volume.Secret.SecretName)
			assert.Equal(t, []corev1.KeyToPath{{Key: users.Xtrabackup, Path: users.Xtrabackup}}, volume.Secret.Items)
		})
	}
}

func TestStatefulSetXtrabackupTLS(t *testing.T) {
	volumeGetter := func(_ context.Context, _, volumeName, _ string, _ bool) (corev1.Volume, error) {
		return corev1.Volume{Name: volumeName}, nil
	}

	tests := map[string]struct {
		crVersion   string
		tlsDisabled bool
		wantTLS     bool
	}{
		"1.21.0":        {crVersion: "1.21.0", wantTLS: true},
		"before 1.21.0": {crVersion: "1.20.0"},
		"TLS disabled":  {crVersion: "1.21.0", tlsDisabled: true},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			gate := features.NewGate()
			require.NoError(t, gate.SetFromMap(map[string]bool{string(features.XtrabackupSidecar): true}))
			ctx := features.NewContextWithGate(t.Context(), gate)

			cr := &api.PerconaXtraDBCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "cluster1", Namespace: "pxc"},
				Spec: api.PerconaXtraDBClusterSpec{
					CRVersion:     tt.crVersion,
					SecretsName:   "cluster1-secrets",
					InitContainer: api.InitContainerSpec{Resources: &corev1.ResourceRequirements{}},
					Backup:        &api.BackupSpec{Image: "backup-image"},
					PXC: &api.PXCSpec{PodSpec: &api.PodSpec{
						Size:                  3,
						SSLSecretName:         "cluster1-ssl",
						SSLInternalSecretName: "cluster1-ssl-internal",
						VolumeSpec:            &api.VolumeSpec{EmptyDir: &corev1.EmptyDirVolumeSource{}},
					}},
				},
			}
			if tt.tlsDisabled {
				cr.Spec.Unsafe.TLS = true
				cr.Spec.TLS = &api.TLSSpec{Enabled: ptr.To(false)}
			}
			secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "internal-cluster1", Namespace: "pxc"}}
			cl := fake.NewClientBuilder().WithScheme(scheme.Scheme).Build()

			sts, err := pxc.StatefulSet(ctx, cl, statefulset.NewNode(cr), cr.Spec.PXC.PodSpec, cr, secret, "init-image", volumeGetter)
			require.NoError(t, err)

			var sidecar *corev1.Container
			for i, c := range sts.Spec.Template.Spec.Containers {
				if c.Name == "xtrabackup" {
					sidecar = &sts.Spec.Template.Spec.Containers[i]
				}
			}
			require.NotNil(t, sidecar)

			mounts := []corev1.VolumeMount{
				{Name: "ssl", MountPath: "/etc/mysql/ssl", ReadOnly: true},
				{Name: "ssl-internal", MountPath: "/etc/mysql/ssl-internal", ReadOnly: true},
			}
			env := corev1.EnvVar{Name: "XTRABACKUP_TLS_DIRS", Value: "/etc/mysql/ssl-internal:/etc/mysql/ssl"}
			if !tt.wantTLS {
				assert.NotContains(t, sidecar.VolumeMounts, mounts[0])
				assert.NotContains(t, sidecar.VolumeMounts, mounts[1])
				assert.NotContains(t, sidecar.Env, env)
				return
			}

			assert.Subset(t, sidecar.VolumeMounts, mounts)
			assert.Contains(t, sidecar.Env, env)

			// The sidecar uses the volumes PXC already has.
			secrets := map[string]string{}
			for _, v := range sts.Spec.Template.Spec.Volumes {
				if v.Secret != nil {
					secrets[v.Name] = v.Secret.SecretName
				}
			}
			assert.Equal(t, "cluster1-ssl", secrets["ssl"])
			assert.Equal(t, "cluster1-ssl-internal", secrets["ssl-internal"])
		})
	}
}
