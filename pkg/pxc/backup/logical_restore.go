package backup

import (
	"context"

	"github.com/pkg/errors"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	api "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/naming"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/app"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/app/config"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/app/statefulset"
)

const (
	logicalRestoreScript              = "/opt/percona/backup/logical-restore.sh"
	logicalRestoreMysqldScript        = "/opt/percona/backup/logical-restore-mysqld.sh"
	logicalRestoreMysqldContainerName = "mysqld"
	logicalRestoreMysqldTmpVolumeName = "mysqld-tmp"
	logicalRestoreHost                = "127.0.0.1"
)

// LogicalRestoreJob returns the job that restores a logical backup into the
// stopped cluster. A native sidecar runs a standalone mysqld, without Galera,
// on the data directory of the first PXC pod, and the main container loads
// the dump into it with MySQL Shell straight from the storage. The cluster
// copies the data to the other PXC pods by SST when it starts again.
func LogicalRestoreJob(
	ctx context.Context,
	cr *api.PerconaXtraDBClusterRestore,
	bcp *api.PerconaXtraDBClusterBackup,
	cluster *api.PerconaXtraDBCluster,
	initImage string,
	scheme *runtime.Scheme,
) (*batchv1.Job, error) {
	if bcp.Status.S3 == nil {
		return nil, errors.New("nil s3 backup status storage")
	}

	envs, err := restoreJobEnvs(ctx, bcp, cr, cluster, bcp.Status.Destination, false)
	if err != nil {
		return nil, errors.Wrap(err, "restore job envs")
	}
	envs = append(envs, corev1.EnvVar{
		Name:  "PXC_HOST",
		Value: logicalRestoreHost,
	})

	volumes := []corev1.Volume{
		{
			Name: naming.BinVolumeName,
			VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{},
			},
		},
	}
	volumes = append(volumes, logicalRestoreMysqldVolumes(cluster)...)

	volumeMounts := []corev1.VolumeMount{
		{
			Name:      naming.BinVolumeName,
			MountPath: naming.BinVolumeMountPath,
		},
	}

	// ca bundle (this is used by the aws-cli to verify the connection to S3)
	if bcp.Status.S3.CABundle != nil {
		appendCABundleSecretVolume(&volumes, &volumeMounts, bcp.Status.S3.CABundle)
	}

	jobName := naming.RestoreJobName(cr, false)
	labels := naming.LabelsRestoreJob(cluster, jobName, bcp.Status.StorageName)

	job := &batchv1.Job{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "batch/v1",
			Kind:       "Job",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      jobName,
			Namespace: cr.Namespace,
			Labels:    labels,
			Finalizers: []string{
				naming.FinalizerKeepJob,
			},
		},
		Spec: batchv1.JobSpec{
			TTLSecondsAfterFinished: cluster.Spec.Backup.TTLSecondsAfterFinished,
			// A retry pod must not start while the failed one still holds
			// the first PXC pod's volume: two mysqld processes would then run
			// on one data directory.
			PodReplacementPolicy: new(batchv1.Failed),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: cluster.Spec.PXC.Annotations,
					Labels:      labels,
				},
				Spec: corev1.PodSpec{
					ImagePullSecrets: mergeImagePullSecrets(cluster.Spec.Backup.ImagePullSecrets, cluster.Spec.PXC.ImagePullSecrets),
					SecurityContext:  cluster.Spec.PXC.PodSecurityContext,
					// mysqld gets the PXC grace period to shut down cleanly.
					TerminationGracePeriodSeconds: cluster.Spec.PXC.TerminationGracePeriodSeconds,
					InitContainers: []corev1.Container{
						statefulset.BackupInitContainer(cluster, initImage, cluster.Spec.PXC.ContainerSecurityContext),
						logicalRestoreMysqldContainer(cluster),
					},
					Containers: []corev1.Container{
						{
							Name:            logicalContainerName,
							Image:           cluster.Spec.Backup.Image,
							ImagePullPolicy: cluster.Spec.Backup.ImagePullPolicy,
							Command:         []string{"bash", logicalRestoreScript},
							SecurityContext: cluster.Spec.PXC.ContainerSecurityContext,
							VolumeMounts:    volumeMounts,
							Env:             envs,
							Resources:       *cr.Spec.Resources.DeepCopy(),
						},
					},
					RestartPolicy:             corev1.RestartPolicyNever,
					Volumes:                   volumes,
					NodeSelector:              cluster.Spec.PXC.NodeSelector,
					Affinity:                  cluster.Spec.PXC.Affinity.Advanced,
					TopologySpreadConstraints: pxc.PodTopologySpreadConstraints(cluster.Spec.PXC.TopologySpreadConstraints, cluster.Spec.PXC.Labels),
					Tolerations:               cluster.Spec.PXC.Tolerations,
					SchedulerName:             cluster.Spec.PXC.SchedulerName,
					PriorityClassName:         cluster.Spec.PXC.PriorityClassName,
					ServiceAccountName:        cluster.Spec.PXC.ServiceAccountName,
					RuntimeClassName:          cluster.Spec.PXC.RuntimeClassName,
				},
			},
			BackoffLimit: new(int32(4)),
		},
	}

	podSpec := &job.Spec.Template.Spec
	addMysqlshConfigVolume(podSpec, &podSpec.Containers[0])

	if err := controllerutil.SetControllerReference(cr, job, scheme); err != nil {
		return nil, errors.Wrap(err, "set controller reference")
	}
	for i := range job.OwnerReferences {
		job.OwnerReferences[i].BlockOwnerDeletion = nil
	}

	return job, nil
}

func logicalRestoreMysqldContainer(cluster *api.PerconaXtraDBCluster) corev1.Container {
	return corev1.Container{
		Name:            logicalRestoreMysqldContainerName,
		Image:           cluster.Spec.PXC.Image,
		ImagePullPolicy: cluster.Spec.PXC.ImagePullPolicy,
		Command:         []string{"bash", logicalRestoreMysqldScript},
		RestartPolicy:   new(corev1.ContainerRestartPolicyAlways),
		Env: []corev1.EnvVar{
			{
				// the server_id of the first PXC pod, which keeps the data
				Name:  "SERVER_ID",
				Value: statefulset.ClusterHash(cluster) + "0",
			},
		},
		VolumeMounts: []corev1.VolumeMount{
			{
				Name:      naming.DataVolumeName,
				MountPath: "/var/lib/mysql",
			},
			{
				Name:      naming.BinVolumeName,
				MountPath: naming.BinVolumeMountPath,
			},
			{
				Name:      "config",
				MountPath: "/etc/percona-xtradb-cluster.conf.d",
			},
			{
				Name:      "auto-config",
				MountPath: "/etc/my.cnf.d",
			},
			{
				Name:      "ssl-internal",
				MountPath: "/etc/mysql/ssl-internal",
			},
			{
				Name:      "ssl",
				MountPath: "/etc/mysql/ssl",
			},
			{
				Name:      statefulset.VaultSecretVolumeName,
				MountPath: statefulset.VaultSecretMountPath,
			},
			{
				Name:      logicalRestoreMysqldTmpVolumeName,
				MountPath: "/tmp",
			},
		},
		StartupProbe: &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{
				Exec: &corev1.ExecAction{
					Command: []string{"mysqladmin", "--host=" + logicalRestoreHost, "--port=3306", "ping"},
				},
			},
			PeriodSeconds:    2,
			TimeoutSeconds:   5,
			FailureThreshold: 600,
		},
		Resources:       cluster.Spec.PXC.Resources,
		SecurityContext: cluster.Spec.PXC.ContainerSecurityContext,
	}
}

func logicalRestoreMysqldVolumes(cluster *api.PerconaXtraDBCluster) []corev1.Volume {
	return []corev1.Volume{
		{
			Name: naming.DataVolumeName,
			VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
					ClaimName: naming.DataVolumeName + "-" + cluster.Name + "-" + naming.ComponentPXC + "-0",
				},
			},
		},
		app.GetConfigVolumes("config", config.CustomConfigMapName(cluster.Name, naming.ComponentPXC)),
		app.GetConfigVolumes("auto-config", config.AutoTuneConfigMapName(cluster.Name, naming.ComponentPXC)),
		app.GetSecretVolumes("ssl-internal", cluster.Spec.PXC.SSLInternalSecretName, true),
		app.GetSecretVolumes("ssl", cluster.Spec.PXC.SSLSecretName, !cluster.TLSEnabled()),
		app.GetSecretVolumes(statefulset.VaultSecretVolumeName, cluster.Spec.PXC.VaultSecretName, true),
		app.GetTmpVolume(logicalRestoreMysqldTmpVolumeName),
	}
}

// mergeImagePullSecrets returns the pull secrets of every list, each once,
// in the order they first appear.
func mergeImagePullSecrets(lists ...[]corev1.LocalObjectReference) []corev1.LocalObjectReference {
	var merged []corev1.LocalObjectReference
	seen := make(map[string]struct{})
	for _, list := range lists {
		for _, secret := range list {
			if _, ok := seen[secret.Name]; ok {
				continue
			}
			seen[secret.Name] = struct{}{}
			merged = append(merged, secret)
		}
	}
	return merged
}
