package backup

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	pxcv1 "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/naming"
)

func TestLogicalRestoreJob(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, pxcv1.SchemeBuilder.AddToScheme(scheme))

	restoreResources := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("2Gi")},
	}
	pxcResources := corev1.ResourceRequirements{
		Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("4Gi")},
	}

	tests := map[string]struct {
		restoreSpec pxcv1.PerconaXtraDBClusterRestoreSpec
		caBundle    *corev1.SecretKeySelector
		cluster     func(cluster *pxcv1.PerconaXtraDBCluster)

		// expectedLoadArgs is the expected value of MYSQLSH_LOAD_EXTRA_ARGS.
		// Empty means the variable must not be set.
		expectedLoadArgs string
		// expectedPullSecrets are the names of the pod's image pull secrets, in order.
		expectedPullSecrets []string
		// expectedGracePeriod is the pod's terminationGracePeriodSeconds.
		expectedGracePeriod int64
	}{
		"defaults": {
			expectedGracePeriod: 600,
		},
		"mysqlsh load args and resources": {
			restoreSpec: pxcv1.PerconaXtraDBClusterRestoreSpec{
				ContainerOptions: &pxcv1.BackupContainerOptions{
					Args: pxcv1.BackupContainerArgs{MysqlshLoad: []string{"--threads=2", "--skipPostLoadAnalyze"}},
				},
				Resources: restoreResources,
			},
			expectedLoadArgs:    "--threads=2 --skipPostLoadAnalyze",
			expectedGracePeriod: 600,
		},
		"storage with a ca bundle": {
			caBundle: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: "s3-ca"},
				Key:                  "ca.crt",
			},
			expectedGracePeriod: 600,
		},
		"pxc resources and grace period": {
			cluster: func(cluster *pxcv1.PerconaXtraDBCluster) {
				cluster.Spec.PXC.Resources = pxcResources
				cluster.Spec.PXC.TerminationGracePeriodSeconds = new(int64(1200))
			},
			expectedGracePeriod: 1200,
		},
		"pull secrets of the backup and of pxc are merged": {
			cluster: func(cluster *pxcv1.PerconaXtraDBCluster) {
				cluster.Spec.Backup.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "backup-registry"}, {Name: "shared-registry"}}
				cluster.Spec.PXC.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "shared-registry"}, {Name: "pxc-registry"}}
			},
			expectedPullSecrets: []string{"backup-registry", "shared-registry", "pxc-registry"},
			expectedGracePeriod: 600,
		},
		"pull secrets of pxc only": {
			cluster: func(cluster *pxcv1.PerconaXtraDBCluster) {
				cluster.Spec.PXC.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "pxc-registry"}}
			},
			expectedPullSecrets: []string{"pxc-registry"},
			expectedGracePeriod: 600,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cluster := newLogicalTestCluster(t, nil)
			cluster.UID = "test-uid"
			cluster.Spec.PXC.ImagePullPolicy = corev1.PullIfNotPresent
			if tt.cluster != nil {
				tt.cluster(cluster)
			}

			bcp := &pxcv1.PerconaXtraDBClusterBackup{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-backup",
					Namespace: "test-ns",
				},
				Spec: pxcv1.PXCBackupSpec{
					PXCCluster:  "test-cluster",
					StorageName: logicalTestStorageName,
					Type:        pxcv1.BackupTypeLogical,
				},
				Status: pxcv1.PXCBackupStatus{
					Type:        pxcv1.BackupTypeLogical,
					State:       pxcv1.BackupSucceeded,
					StorageName: logicalTestStorageName,
					StorageType: pxcv1.BackupStorageS3,
					Destination: "s3://operator-testing/test-cluster-2026-11-10-10:00:00-logical",
					S3: &pxcv1.BackupStorageS3Spec{
						Bucket:            "operator-testing",
						Region:            "us-west-1",
						CredentialsSecret: "test-secret",
						CABundle:          tt.caBundle,
					},
				},
			}

			cr := &pxcv1.PerconaXtraDBClusterRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-restore",
					Namespace: "test-ns",
					UID:       "restore-uid",
				},
				Spec: tt.restoreSpec,
			}
			cr.Spec.PXCCluster = "test-cluster"
			cr.Spec.BackupName = "test-backup"

			job, err := LogicalRestoreJob(t.Context(), cr, bcp, cluster, "init-image", scheme)
			require.NoError(t, err)

			// identity and ownership
			assert.Equal(t, naming.RestoreJobName(cr, false), job.Name)
			assert.Equal(t, "test-ns", job.Namespace)
			assert.Equal(t, naming.LabelsRestoreJob(cluster, job.Name, logicalTestStorageName), job.Labels)
			assert.Contains(t, job.Finalizers, naming.FinalizerKeepJob)
			require.Len(t, job.OwnerReferences, 1)
			assert.Equal(t, cr.Name, job.OwnerReferences[0].Name)
			assert.Equal(t, cr.UID, job.OwnerReferences[0].UID)

			// job: a retry pod starts only once the failed one has terminated
			require.NotNil(t, job.Spec.PodReplacementPolicy)
			assert.Equal(t, batchv1.Failed, *job.Spec.PodReplacementPolicy)
			require.NotNil(t, job.Spec.BackoffLimit)
			assert.Equal(t, int32(4), *job.Spec.BackoffLimit)

			// pod
			podSpec := job.Spec.Template.Spec
			assert.Equal(t, corev1.RestartPolicyNever, podSpec.RestartPolicy)
			assert.Equal(t, cluster.Spec.PXC.PodSecurityContext, podSpec.SecurityContext)
			require.NotNil(t, podSpec.TerminationGracePeriodSeconds)
			assert.Equal(t, tt.expectedGracePeriod, *podSpec.TerminationGracePeriodSeconds)
			pullSecrets := []string{}
			for _, secret := range podSpec.ImagePullSecrets {
				pullSecrets = append(pullSecrets, secret.Name)
			}
			if tt.expectedPullSecrets == nil {
				tt.expectedPullSecrets = []string{}
			}
			assert.Equal(t, tt.expectedPullSecrets, pullSecrets)

			// init containers: the scripts, then mysqld as a native sidecar
			require.Len(t, podSpec.InitContainers, 2)
			assert.Equal(t, "backup-init", podSpec.InitContainers[0].Name)
			assert.Equal(t, "init-image", podSpec.InitContainers[0].Image)
			assert.Nil(t, podSpec.InitContainers[0].RestartPolicy)

			mysqld := podSpec.InitContainers[1]
			assert.Equal(t, "mysqld", mysqld.Name)
			require.NotNil(t, mysqld.RestartPolicy)
			assert.Equal(t, corev1.ContainerRestartPolicyAlways, *mysqld.RestartPolicy)
			assert.Equal(t, cluster.Spec.PXC.Image, mysqld.Image)
			assert.Equal(t, corev1.PullIfNotPresent, mysqld.ImagePullPolicy)
			assert.Equal(t, []string{"bash", "/opt/percona/backup/logical-restore-mysqld.sh"}, mysqld.Command)
			assert.Equal(t, []corev1.EnvVar{{Name: "SERVER_ID", Value: "25846690"}}, mysqld.Env)
			assert.Equal(t, cluster.Spec.PXC.Resources, mysqld.Resources)
			assert.Equal(t, cluster.Spec.PXC.ContainerSecurityContext, mysqld.SecurityContext)
			assert.Equal(t, &corev1.Probe{
				ProbeHandler: corev1.ProbeHandler{
					Exec: &corev1.ExecAction{
						Command: []string{"mysqladmin", "--host=127.0.0.1", "--port=3306", "ping"},
					},
				},
				PeriodSeconds:    2,
				TimeoutSeconds:   5,
				FailureThreshold: 600,
			}, mysqld.StartupProbe)
			assert.Nil(t, mysqld.LivenessProbe)
			assert.ElementsMatch(t, []corev1.VolumeMount{
				{Name: "datadir", MountPath: "/var/lib/mysql"},
				{Name: "bin", MountPath: "/opt/percona"},
				{Name: "config", MountPath: "/etc/percona-xtradb-cluster.conf.d"},
				{Name: "auto-config", MountPath: "/etc/my.cnf.d"},
				{Name: "ssl-internal", MountPath: "/etc/mysql/ssl-internal"},
				{Name: "ssl", MountPath: "/etc/mysql/ssl"},
				{Name: "vault-keyring-secret", MountPath: "/etc/mysql/vault-keyring-secret"},
				{Name: "mysqld-tmp", MountPath: "/tmp"},
			}, mysqld.VolumeMounts)

			// main container
			require.Len(t, podSpec.Containers, 1)
			container := podSpec.Containers[0]
			assert.Equal(t, "mysqlsh", container.Name)
			assert.Equal(t, []string{"bash", "/opt/percona/backup/logical-restore.sh"}, container.Command)
			assert.Equal(t, cluster.Spec.Backup.Image, container.Image)
			assert.Equal(t, cluster.Spec.Backup.ImagePullPolicy, container.ImagePullPolicy)
			assert.Equal(t, cluster.Spec.PXC.ContainerSecurityContext, container.SecurityContext)
			assert.Equal(t, tt.restoreSpec.Resources, container.Resources)
			for _, mount := range container.VolumeMounts {
				assert.NotEqual(t, "datadir", mount.Name, "the mysqlsh container doesn't mount the data directory")
			}

			// environment of the main container
			assert.Contains(t, container.Env, corev1.EnvVar{Name: "PXC_HOST", Value: "127.0.0.1"})
			assert.Contains(t, container.Env, corev1.EnvVar{
				Name:  "S3_BUCKET_URL",
				Value: "operator-testing/test-cluster-2026-11-10-10:00:00-logical",
			})
			assert.Contains(t, container.Env, corev1.EnvVar{Name: "VERIFY_TLS", Value: "true"})
			envs := make(map[string]string)
			for _, env := range container.Env {
				envs[env.Name] = env.Value
			}
			assert.Contains(t, envs, "PXC_PASS")
			assert.Contains(t, envs, "ACCESS_KEY_ID")
			assert.Contains(t, envs, "SECRET_ACCESS_KEY")
			assert.NotContains(t, envs, "XB_USE_MEMORY", "XB_USE_MEMORY is an xtrabackup setting")
			assert.Equal(t, tt.expectedLoadArgs, envs["MYSQLSH_LOAD_EXTRA_ARGS"])

			// volumes: a writable directory for MySQL Shell, and of the
			// claims only the first PXC pod's data volume
			assertMysqlshConfigVolume(t, podSpec, container)
			claims := []string{}
			for _, volume := range podSpec.Volumes {
				if volume.PersistentVolumeClaim != nil {
					claims = append(claims, volume.PersistentVolumeClaim.ClaimName)
				}
			}
			assert.Equal(t, []string{"datadir-test-cluster-pxc-0"}, claims)
			assert.Contains(t, podSpec.Volumes, corev1.Volume{
				Name: "config",
				VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: "test-cluster-pxc"},
					Optional:             new(true),
				}},
			})
			assert.Contains(t, podSpec.Volumes, corev1.Volume{
				Name: "auto-config",
				VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: "auto-test-cluster-pxc"},
					Optional:             new(true),
				}},
			})
			assert.Contains(t, podSpec.Volumes, corev1.Volume{
				Name:         "mysqld-tmp",
				VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
			})
			volumes := make(map[string]corev1.Volume)
			for _, volume := range podSpec.Volumes {
				volumes[volume.Name] = volume
			}
			for _, secret := range []struct{ volume, secret string }{
				{"ssl-internal", cluster.Spec.PXC.SSLInternalSecretName},
				{"ssl", cluster.Spec.PXC.SSLSecretName},
				{"vault-keyring-secret", cluster.Spec.PXC.VaultSecretName},
			} {
				require.Contains(t, volumes, secret.volume)
				require.NotNil(t, volumes[secret.volume].Secret, "volume %s", secret.volume)
				assert.Equal(t, secret.secret, volumes[secret.volume].Secret.SecretName, "volume %s", secret.volume)
			}

			// ca bundle for the storage
			hasCABundle := false
			for _, volume := range podSpec.Volumes {
				if volume.Secret != nil && tt.caBundle != nil && volume.Secret.SecretName == tt.caBundle.Name {
					hasCABundle = true
				}
			}
			assert.Equal(t, tt.caBundle != nil, hasCABundle)
		})
	}
}

func TestMergeImagePullSecrets(t *testing.T) {
	tests := map[string]struct {
		lists    [][]corev1.LocalObjectReference
		expected []corev1.LocalObjectReference
	}{
		"no lists": {},
		"empty lists": {
			lists: [][]corev1.LocalObjectReference{nil, {}},
		},
		"one list": {
			lists:    [][]corev1.LocalObjectReference{{{Name: "a"}, {Name: "b"}}},
			expected: []corev1.LocalObjectReference{{Name: "a"}, {Name: "b"}},
		},
		"duplicates are kept once, in the order they first appear": {
			lists: [][]corev1.LocalObjectReference{
				{{Name: "a"}, {Name: "b"}},
				{{Name: "b"}, {Name: "c"}, {Name: "a"}},
			},
			expected: []corev1.LocalObjectReference{{Name: "a"}, {Name: "b"}, {Name: "c"}},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.expected, mergeImagePullSecrets(tt.lists...))
		})
	}
}
