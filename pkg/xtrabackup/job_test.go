package xtrabackup

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	pxcv1 "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/naming"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/app"
	pxcbackup "github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/backup"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/version"
)

func TestJobSpec(t *testing.T) {
	activeDeadlineSeconds := int64(3600)
	storageName := "s3-storage"
	verifyTLS := true
	initImage := "percona/percona-xtradb-cluster-operator:init-image"
	primaryPodHost := "cluster-pxc-0.cluster-pxc"
	backupImage := "percona/percona-xtradb-cluster-operator:backup-image"
	serviceAccountName := "backup-service-account"
	schedulerName := "custom-scheduler"
	priorityClassName := "high-priority"
	runtimeClassName := "gvisor"

	spec := &pxcv1.PXCBackupSpec{
		StorageName:           storageName,
		ActiveDeadlineSeconds: &activeDeadlineSeconds,
		ContainerOptions: &pxcv1.BackupContainerOptions{
			Env: []corev1.EnvVar{
				{
					Name:  "CUSTOM_ENV",
					Value: "custom-value",
				},
			},
			Args: pxcv1.BackupContainerArgs{
				Xtrabackup: []string{"--parallel=10"},
				Xbcloud:    []string{"--parallel=10"},
				Xbstream:   []string{"--parallel=10"},
			},
		},
	}

	cluster := &pxcv1.PerconaXtraDBCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster1"},
		Spec: pxcv1.PerconaXtraDBClusterSpec{
			CRVersion: version.Version(),
			PXC: &pxcv1.PXCSpec{
				PodSpec: &pxcv1.PodSpec{SSLInternalSecretName: "cluster1-ssl-internal"},
			},
			Backup: &pxcv1.BackupSpec{
				Image:           backupImage,
				ImagePullPolicy: corev1.PullIfNotPresent,
				ImagePullSecrets: []corev1.LocalObjectReference{
					{Name: "backup-registry-secret"},
				},
				ServiceAccountName: serviceAccountName,
				Storages: map[string]*pxcv1.BackupStorageSpec{
					storageName: {
						Type: pxcv1.BackupStorageS3,
						S3: &pxcv1.BackupStorageS3Spec{
							Bucket:            "test-bucket",
							Region:            "us-west-2",
							CredentialsSecret: "s3-credentials",
						},
						VerifyTLS: &verifyTLS,
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("100m"),
								corev1.ResourceMemory: resource.MustParse("128Mi"),
							},
							Limits: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("500m"),
								corev1.ResourceMemory: resource.MustParse("512Mi"),
							},
						},
						ContainerSecurityContext: &corev1.SecurityContext{
							RunAsUser:  new(int64(1000)),
							RunAsGroup: new(int64(1000)),
							Privileged: new(false),
						},
						PodSecurityContext: &corev1.PodSecurityContext{
							RunAsUser:  new(int64(1000)),
							RunAsGroup: new(int64(1000)),
							FSGroup:    new(int64(1000)),
						},
						Annotations: map[string]string{
							"backup.annotation/key": "value",
						},
						Affinity: &corev1.Affinity{
							NodeAffinity: &corev1.NodeAffinity{
								RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
									NodeSelectorTerms: []corev1.NodeSelectorTerm{
										{
											MatchExpressions: []corev1.NodeSelectorRequirement{
												{
													Key:      "kubernetes.io/arch",
													Operator: corev1.NodeSelectorOpIn,
													Values:   []string{"amd64"},
												},
											},
										},
									},
								},
							},
						},
						Tolerations: []corev1.Toleration{
							{
								Key:      "backup",
								Operator: corev1.TolerationOpEqual,
								Value:    "true",
								Effect:   corev1.TaintEffectNoSchedule,
							},
						},
						NodeSelector: map[string]string{
							"backup-node": "true",
						},
						SchedulerName:     schedulerName,
						PriorityClassName: priorityClassName,
						RuntimeClassName:  &runtimeClassName,
						TopologySpreadConstraints: []corev1.TopologySpreadConstraint{
							{
								MaxSkew:           1,
								TopologyKey:       "kubernetes.io/hostname",
								WhenUnsatisfiable: corev1.DoNotSchedule,
								LabelSelector: &metav1.LabelSelector{
									MatchLabels: map[string]string{
										"app": "backup",
									},
								},
							},
						},
					},
				},
			},
			InitContainer: pxcv1.InitContainerSpec{
				Resources: &corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("50m"),
						corev1.ResourceMemory: resource.MustParse("64Mi"),
					},
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("100m"),
						corev1.ResourceMemory: resource.MustParse("128Mi"),
					},
				},
			},
		},
	}

	jobLabels := map[string]string{
		"app":                     "percona-xtradb-cluster-backup",
		"cluster":                 "test-cluster",
		"backup-name":             "test-backup",
		"percona.com/backup-type": "manual",
	}

	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Labels: jobLabels,
		},
	}
	backup := &pxcv1.PerconaXtraDBClusterBackup{
		Spec: *spec,
	}
	jobSpec, err := JobSpec(backup, cluster, job, initImage, primaryPodHost, true, "")
	assert.NoError(t, err)

	// Assert JobSpec fields
	assert.NotNil(t, jobSpec.ManualSelector)
	assert.True(t, *jobSpec.ManualSelector)
	assert.Equal(t, &activeDeadlineSeconds, jobSpec.ActiveDeadlineSeconds)
	assert.NotNil(t, jobSpec.Selector)
	assert.Equal(t, jobLabels, jobSpec.Selector.MatchLabels)

	// Assert PodTemplateSpec
	podTemplate := jobSpec.Template
	assert.Equal(t, jobLabels, podTemplate.Labels)
	assert.Equal(t, cluster.Spec.Backup.Storages[storageName].Annotations, podTemplate.Annotations)

	// Assert PodSpec
	podSpec := podTemplate.Spec
	assert.Equal(t, corev1.RestartPolicyNever, podSpec.RestartPolicy)
	assert.Equal(t, cluster.Spec.Backup.ServiceAccountName, podSpec.ServiceAccountName)
	assert.Equal(t, cluster.Spec.Backup.ImagePullSecrets, podSpec.ImagePullSecrets)
	assert.Equal(t, cluster.Spec.Backup.Storages[storageName].PodSecurityContext, podSpec.SecurityContext)
	assert.Equal(t, cluster.Spec.Backup.Storages[storageName].Affinity, podSpec.Affinity)
	assert.Equal(t, cluster.Spec.Backup.Storages[storageName].Tolerations, podSpec.Tolerations)
	assert.Equal(t, cluster.Spec.Backup.Storages[storageName].NodeSelector, podSpec.NodeSelector)
	assert.Equal(t, schedulerName, podSpec.SchedulerName)
	assert.Equal(t, priorityClassName, podSpec.PriorityClassName)
	assert.Equal(t, &runtimeClassName, podSpec.RuntimeClassName)
	assert.NotNil(t, podSpec.TopologySpreadConstraints)
	assert.Len(t, podSpec.TopologySpreadConstraints, 1)

	// Assert Volumes
	assert.Len(t, podSpec.Volumes, 2)
	assert.Equal(t, naming.BinVolumeName, podSpec.Volumes[0].Name)
	assert.NotNil(t, podSpec.Volumes[0].EmptyDir)
	assert.Equal(t, sidecarCAVolumeName, podSpec.Volumes[1].Name)

	// Assert InitContainers
	assert.Len(t, podSpec.InitContainers, 1)
	initContainer := podSpec.InitContainers[0]
	assert.Equal(t, "backup-init", initContainer.Name)
	assert.Equal(t, initImage, initContainer.Image)
	assert.Equal(t, cluster.Spec.Backup.ImagePullPolicy, initContainer.ImagePullPolicy)
	assert.Equal(t, []string{"/backup-init-entrypoint.sh"}, initContainer.Command)
	assert.Equal(t, cluster.Spec.Backup.Storages[storageName].ContainerSecurityContext, initContainer.SecurityContext)
	assert.Len(t, initContainer.VolumeMounts, 1)
	assert.Equal(t, naming.BinVolumeName, initContainer.VolumeMounts[0].Name)
	assert.Equal(t, naming.BinVolumeMountPath, initContainer.VolumeMounts[0].MountPath)

	// Assert Containers
	assert.Len(t, podSpec.Containers, 1)
	container := podSpec.Containers[0]
	assert.Equal(t, "xtrabackup", container.Name)
	assert.Equal(t, backupImage, container.Image)
	assert.Equal(t, cluster.Spec.Backup.ImagePullPolicy, container.ImagePullPolicy)
	assert.Equal(t, []string{"/opt/percona/xtrabackup-run-backup"}, container.Command)
	assert.Equal(t, cluster.Spec.Backup.Storages[storageName].Resources, container.Resources)
	assert.Equal(t, cluster.Spec.Backup.Storages[storageName].ContainerSecurityContext, container.SecurityContext)
	assert.Len(t, container.VolumeMounts, 2)
	assert.Equal(t, naming.BinVolumeName, container.VolumeMounts[0].Name)
	assert.Equal(t, naming.BinVolumeMountPath, container.VolumeMounts[0].MountPath)

	// Assert Environment Variables
	assert.Len(t, container.Env, 10)
	envMap := make(map[string]string)
	for _, env := range container.Env {
		envMap[env.Name] = env.Value
	}
	assert.Equal(t, primaryPodHost, envMap["HOST"])
	assert.Equal(t, string(pxcv1.BackupStorageS3), envMap["STORAGE_TYPE"])
	assert.Equal(t, "true", envMap["VERIFY_TLS"])
	assert.Equal(t, "--parallel=10", envMap["XB_EXTRA_ARGS"])
	assert.Equal(t, "--parallel=10", envMap["XBCLOUD_EXTRA_ARGS"])
	assert.Equal(t, "--parallel=10", envMap["XBSTREAM_EXTRA_ARGS"])
	assert.Equal(t, "custom-value", envMap["CUSTOM_ENV"])
	assert.Contains(t, container.Env, corev1.EnvVar{
		Name:      "XTRABACKUP_USER_PASS",
		ValueFrom: &corev1.EnvVarSource{SecretKeyRef: app.SecretKeySelector("internal-cluster1", "xtrabackup")},
	})
}

// TestJobSpecSidecarTLS checks that the job gets the CA, and only the CA, when
// the sidecar serves TLS, and nothing when it doesn't.
func TestJobSpecSidecarTLS(t *testing.T) {
	const storageName = "s3-storage"

	for _, sidecarTLS := range []bool{true, false} {
		t.Run(fmt.Sprintf("sidecar TLS %t", sidecarTLS), func(t *testing.T) {
			cluster := &pxcv1.PerconaXtraDBCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "cluster1"},
				Spec: pxcv1.PerconaXtraDBClusterSpec{
					CRVersion: version.Version(),
					PXC: &pxcv1.PXCSpec{
						PodSpec: &pxcv1.PodSpec{SSLInternalSecretName: "cluster1-ssl-internal"},
					},
					InitContainer: pxcv1.InitContainerSpec{Resources: &corev1.ResourceRequirements{}},
					Backup: &pxcv1.BackupSpec{
						Storages: map[string]*pxcv1.BackupStorageSpec{
							storageName: {
								Type: pxcv1.BackupStorageS3,
								S3:   &pxcv1.BackupStorageS3Spec{Bucket: "bucket"},
							},
						},
					},
				},
			}
			backup := &pxcv1.PerconaXtraDBClusterBackup{
				ObjectMeta: metav1.ObjectMeta{Name: "backup1"},
				Spec:       pxcv1.PXCBackupSpec{StorageName: storageName},
			}

			jobSpec, err := JobSpec(backup, cluster, &batchv1.Job{}, "init", "cluster1-pxc-0.cluster1-pxc.ns", sidecarTLS, "")
			require.NoError(t, err)
			// The operator adds the storage volumes afterwards, and the API
			// server refuses a pod with two mounts at the same path.
			require.NoError(t, pxcbackup.SetStoragePVC(t.Context(), &jobSpec, backup, "backup-pvc"))
			assertUniqueMounts(t, jobSpec.Template.Spec)
			podSpec := jobSpec.Template.Spec
			container := podSpec.Containers[0]

			caMount := corev1.VolumeMount{Name: sidecarCAVolumeName, MountPath: naming.XtrabackupCAMountPath, ReadOnly: true}
			tlsEnv := corev1.EnvVar{Name: naming.EnvXtrabackupTLSDir, Value: naming.XtrabackupCAMountPath}
			if !sidecarTLS {
				assert.NotContains(t, container.VolumeMounts, caMount)
				assert.NotContains(t, container.Env, tlsEnv)
				for _, v := range podSpec.Volumes {
					assert.NotEqual(t, sidecarCAVolumeName, v.Name)
				}
				return
			}

			assert.Contains(t, container.VolumeMounts, caMount)
			assert.Contains(t, container.Env, tlsEnv)

			var ca *corev1.Volume
			for i := range podSpec.Volumes {
				if podSpec.Volumes[i].Name == sidecarCAVolumeName {
					ca = &podSpec.Volumes[i]
				}
			}
			require.NotNil(t, ca)
			require.NotNil(t, ca.Secret)
			assert.Equal(t, "cluster1-ssl-internal", ca.Secret.SecretName)
			assert.Equal(t, []corev1.KeyToPath{{Key: "ca.crt", Path: "ca.crt"}}, ca.Secret.Items,
				"the job needs only the CA, never the key")
			assert.Equal(t, ptr.To(true), ca.Secret.Optional,
				"some issuers leave out ca.crt, and the job must still start")
		})
	}
}

// TestXtrabackupJobEnvVarsIncremental covers INCREMENTAL_LSN, the only thing
// that tells the backup Job to take an incremental backup. The operator
// resolves the starting LSN from the predecessor and hands it over, so an
// incremental that reaches the Job without one is a bug worth failing on:
// xtrabackup without --incremental-lsn quietly takes a full backup and stores
// it where a delta belongs. A full backup's environment must be untouched.
func TestXtrabackupJobEnvVarsIncremental(t *testing.T) {
	const storageName = "s3-storage"

	storage := &pxcv1.BackupStorageSpec{
		Type: pxcv1.BackupStorageS3,
		S3:   &pxcv1.BackupStorageS3Spec{Bucket: "bucket/prefix"},
	}

	cluster := func(crVersion string) *pxcv1.PerconaXtraDBCluster {
		return &pxcv1.PerconaXtraDBCluster{
			Spec: pxcv1.PerconaXtraDBClusterSpec{
				CRVersion: crVersion,
				Backup: &pxcv1.BackupSpec{
					Storages: map[string]*pxcv1.BackupStorageSpec{storageName: storage},
				},
			},
		}
	}

	backup := func(backupType pxcv1.PXCBackupType) *pxcv1.PerconaXtraDBClusterBackup {
		return &pxcv1.PerconaXtraDBClusterBackup{
			ObjectMeta: metav1.ObjectMeta{Name: "backup1", Namespace: "pxc"},
			Spec:       pxcv1.PXCBackupSpec{StorageName: storageName},
			Status:     pxcv1.PXCBackupStatus{Type: backupType},
		}
	}

	tests := map[string]struct {
		crVersion  string
		backupType pxcv1.PXCBackupType
		lsn        string
		// expectedLSN is the INCREMENTAL_LSN the Job should be handed; empty
		// means the variable must not be set at all.
		expectedLSN string
		expectedErr string
	}{
		"an incremental carries the starting LSN the operator resolved": {
			backupType:  pxcv1.BackupTypeIncremental,
			lsn:         "27660845",
			expectedLSN: "27660845",
		},
		"an incremental without a starting LSN is an error": {
			backupType:  pxcv1.BackupTypeIncremental,
			expectedErr: "has no starting LSN",
		},
		"a full backup gets no LSN even when one is passed": {
			backupType: pxcv1.BackupTypeFull,
			lsn:        "27660845",
		},
		"clusters below 1.21.0 get no incremental env": {
			crVersion:  "1.20.0",
			backupType: pxcv1.BackupTypeIncremental,
			lsn:        "27660845",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			crVersion := tt.crVersion
			if crVersion == "" {
				crVersion = version.Version()
			}

			envs, err := xtrabackupJobEnvVars(cluster(crVersion), backup(tt.backupType), storage, "cluster1-pxc-0", false, tt.lsn)
			if tt.expectedErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectedErr)
				return
			}
			require.NoError(t, err)

			envMap := make(map[string]string, len(envs))
			for _, env := range envs {
				envMap[env.Name] = env.Value
			}

			if tt.expectedLSN == "" {
				assert.NotContains(t, envMap, "INCREMENTAL_LSN",
					"only an incremental backup may be given a starting LSN")
				return
			}
			assert.Equal(t, tt.expectedLSN, envMap["INCREMENTAL_LSN"])
		})
	}
}

func assertUniqueMounts(t *testing.T, podSpec corev1.PodSpec) {
	t.Helper()
	volumes := map[string]bool{}
	for _, v := range podSpec.Volumes {
		assert.False(t, volumes[v.Name], "volume %s is defined twice", v.Name)
		volumes[v.Name] = true
	}
	for _, c := range podSpec.Containers {
		paths := map[string]bool{}
		for _, m := range c.VolumeMounts {
			assert.False(t, paths[m.MountPath], "%s is mounted twice in container %s", m.MountPath, c.Name)
			paths[m.MountPath] = true
		}
	}
}
