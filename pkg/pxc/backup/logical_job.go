package backup

import (
	"github.com/pkg/errors"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"

	api "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"
)

const (
	logicalContainerName    = "mysqlsh"
	mysqlshConfigVolumeName = "mysqlsh-config"
	mysqlshConfigMountPath  = "/tmp/mysqlsh"
	logicalBackupScript     = "/opt/percona/backup/logical-backup.sh"
)

// LogicalJobSpec returns the spec of a job that takes a logical backup with
// MySQL Shell. It is the physical backup job spec with a different container
// name and command, and a writable directory for MySQL Shell, so that pod
// settings stay the same for both backup types.
func (bcp *Backup) LogicalJobSpec(
	spec api.PXCBackupSpec,
	cluster *api.PerconaXtraDBCluster,
	job *batchv1.Job,
	initImage string,
) (batchv1.JobSpec, error) {
	jobSpec, err := bcp.JobSpec(spec, cluster, job, initImage)
	if err != nil {
		return batchv1.JobSpec{}, errors.Wrap(err, "get job spec")
	}

	if len(jobSpec.Template.Spec.Containers) == 0 {
		return batchv1.JobSpec{}, errors.New("no containers in job spec")
	}

	container := &jobSpec.Template.Spec.Containers[0]
	container.Name = logicalContainerName
	container.Command = []string{"bash", logicalBackupScript}
	addMysqlshConfigVolume(&jobSpec.Template.Spec, container)

	return jobSpec, nil
}

// addMysqlshConfigVolume gives the container an empty directory for MySQL
// Shell's configuration and log, and points MySQL Shell to it.
func addMysqlshConfigVolume(podSpec *corev1.PodSpec, container *corev1.Container) {
	container.Env = append(container.Env, corev1.EnvVar{
		Name:  "MYSQLSH_USER_CONFIG_HOME",
		Value: mysqlshConfigMountPath,
	})
	container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{
		Name:      mysqlshConfigVolumeName,
		MountPath: mysqlshConfigMountPath,
	})
	podSpec.Volumes = append(podSpec.Volumes, corev1.Volume{
		Name: mysqlshConfigVolumeName,
		VolumeSource: corev1.VolumeSource{
			EmptyDir: &corev1.EmptyDirVolumeSource{},
		},
	})
}
