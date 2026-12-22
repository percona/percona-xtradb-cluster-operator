package xtrabackup

import (
	"fmt"

	"github.com/pkg/errors"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	pxcv1 "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/naming"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/app"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/app/statefulset"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/users"
)

func JobSpec(
	backup *pxcv1.PerconaXtraDBClusterBackup,
	cluster *pxcv1.PerconaXtraDBCluster,
	job *batchv1.Job,
	initImage string,
	primaryPodHost string,
	sidecarTLS bool,
	incrementalLSN string,
) (batchv1.JobSpec, error) {
	var volumeMounts []corev1.VolumeMount
	var volumes []corev1.Volume
	volumes = append(volumes,
		corev1.Volume{
			Name: naming.BinVolumeName,
			VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{},
			},
		},
	)

	volumeMounts = append(volumeMounts,
		corev1.VolumeMount{
			Name:      naming.BinVolumeName,
			MountPath: naming.BinVolumeMountPath,
		},
	)
	if sidecarTLS {
		volumes = append(volumes, sidecarCAVolume(cluster))
		volumeMounts = append(volumeMounts, corev1.VolumeMount{
			Name:      sidecarCAVolumeName,
			MountPath: naming.XtrabackupCAMountPath,
			ReadOnly:  true,
		})
	}

	spec := backup.Spec
	storage := cluster.Spec.Backup.Storages[backup.Spec.StorageName]
	var initContainers []corev1.Container
	initContainers = append(initContainers, statefulset.BackupInitContainer(cluster, initImage, storage.ContainerSecurityContext))

	envs, err := xtrabackupJobEnvVars(cluster, backup, storage, primaryPodHost, sidecarTLS, incrementalLSN)
	if err != nil {
		return batchv1.JobSpec{}, errors.Wrap(err, "failed to get xtrabackup job env vars")
	}

	container := corev1.Container{
		Name:            "xtrabackup",
		Image:           cluster.Spec.Backup.Image,
		SecurityContext: storage.ContainerSecurityContext,
		ImagePullPolicy: cluster.Spec.Backup.ImagePullPolicy,
		Command:         []string{"/opt/percona/xtrabackup-run-backup"},
		Resources:       storage.Resources,
		VolumeMounts:    volumeMounts,
		Env:             envs,
	}

	manualSelector := true
	return batchv1.JobSpec{
		ActiveDeadlineSeconds: spec.ActiveDeadlineSeconds,
		ManualSelector:        &manualSelector,
		Selector: &metav1.LabelSelector{
			MatchLabels: job.Labels,
		},
		Template: corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{
				Labels:      job.Labels,
				Annotations: storage.Annotations,
			},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					container,
				},

				RestartPolicy:             corev1.RestartPolicyNever,
				Volumes:                   volumes,
				InitContainers:            initContainers,
				SecurityContext:           storage.PodSecurityContext,
				ImagePullSecrets:          cluster.Spec.Backup.ImagePullSecrets,
				ServiceAccountName:        cluster.Spec.Backup.ServiceAccountName,
				Affinity:                  storage.Affinity,
				TopologySpreadConstraints: pxc.PodTopologySpreadConstraints(storage.TopologySpreadConstraints, job.Labels),
				Tolerations:               storage.Tolerations,
				NodeSelector:              storage.NodeSelector,
				SchedulerName:             storage.SchedulerName,
				PriorityClassName:         storage.PriorityClassName,
				RuntimeClassName:          storage.RuntimeClassName,
			},
		},
	}, nil
}

func xtrabackupJobEnvVars(
	cluster *pxcv1.PerconaXtraDBCluster,
	backup *pxcv1.PerconaXtraDBClusterBackup,
	storage *pxcv1.BackupStorageSpec,
	primaryPodHost string,
	sidecarTLS bool,
	incrementalLSN string,
) ([]corev1.EnvVar, error) {
	envs := []corev1.EnvVar{
		{
			Name:  "HOST",
			Value: primaryPodHost,
		},
		{
			Name:  "STORAGE_TYPE",
			Value: string(storage.Type),
		},
		{
			Name:  "VERIFY_TLS",
			Value: fmt.Sprintf("%t", ptr.Deref(storage.VerifyTLS, true)),
		},
		{
			Name:  "BACKUP_NAME",
			Value: backup.Name,
		},
		{
			Name: naming.EnvXtrabackupUserPassword,
			ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: app.SecretKeySelector(naming.InternalSecretName(cluster), users.Xtrabackup),
			},
		},
	}

	if cluster.CompareVersionWith("1.20.0") >= 0 {
		envs = append(envs, backup.Spec.ContainerOptions.GetEnvVar(cluster, backup.Spec.StorageName)...)
	}

	if sidecarTLS {
		envs = append(envs, corev1.EnvVar{
			Name:  naming.EnvXtrabackupTLSDir,
			Value: naming.XtrabackupCAMountPath,
		})
	}

	if backup.GetType() == pxcv1.BackupTypeIncremental && cluster.CompareVersionWith("1.21.0") >= 0 {
		if incrementalLSN == "" {
			return nil, errors.Errorf("incremental backup %s/%s has no starting LSN", backup.GetNamespace(), backup.GetName())
		}
		envs = append(envs, corev1.EnvVar{
			Name:  "INCREMENTAL_LSN",
			Value: incrementalLSN,
		})
	}

	return envs, nil
}

const sidecarCAVolumeName = "ssl-internal-ca"

// sidecarCAVolume has the CA from the cluster's internal TLS secret, to check
// the sidecar's certificate with. The job only needs the CA, so the key isn't
// mounted.
//
// It's optional because some issuers don't fill in ca.crt. PXC works without
// it too. The job then checks the certificate against the system and
// Kubernetes CAs, see api.ClientTLS. It never falls back to plaintext.
func sidecarCAVolume(cluster *pxcv1.PerconaXtraDBCluster) corev1.Volume {
	volume := app.GetSecretVolumes(sidecarCAVolumeName, cluster.Spec.PXC.SSLInternalSecretName, true)
	volume.Secret.Items = []corev1.KeyToPath{{Key: "ca.crt", Path: "ca.crt"}}
	return volume
}
