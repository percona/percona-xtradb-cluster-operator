package pxcbackup

import (
	"context"
	"time"

	"github.com/pkg/errors"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	k8sErrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	api "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/naming"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc"
	xbscapi "github.com/percona/percona-xtradb-cluster-operator/pkg/xtrabackup/api"
)

const (
	// stopBackupTimeout is how long, since its deletion was requested, a backup is
	// waited for when it can't be confirmed that it has stopped, e.g. because a
	// node is down or the sidecar is from an older operator version. The backup
	// lock is held meanwhile, so this can't be unlimited.
	stopBackupTimeout = 5 * time.Minute

	sidecarRequestTimeout = 10 * time.Second

	xtrabackupSidecarContainer = "xtrabackup"
)

// stopBackup stops a backup that is being deleted, and reports whether it no
// longer writes to the storage. Until then neither its files nor its lock may
// be removed: the rest of the upload would end up in the cleaned directory.
func (r *ReconcilePerconaXtraDBClusterBackup) stopBackup(
	ctx context.Context,
	cr *api.PerconaXtraDBClusterBackup,
) (bool, error) {
	if cr.Status.State == api.BackupSucceeded {
		return true, nil
	}

	// The job of a failed backup may still be running, e.g. if its storage was
	// removed from the cluster in the meantime.
	deleted, err := r.deleteBackupJob(ctx, cr)
	if err != nil || !deleted {
		return false, errors.Wrap(err, "delete backup job")
	}

	log := logf.FromContext(ctx).WithValues("namespace", cr.Namespace, "name", cr.Name)
	timedOut := time.Since(cr.DeletionTimestamp.Time) > stopBackupTimeout

	active, err := r.hasActiveJobPods(ctx, cr)
	if err != nil {
		return false, errors.Wrap(err, "check backup job pods")
	}
	if active {
		if !timedOut {
			return false, nil
		}
		log.Info("Backup job pod is not terminated in time, not waiting for it", "timeout", stopBackupTimeout)
	}

	uploading, err := r.isSidecarUploading(ctx, cr)
	if err != nil {
		if !timedOut {
			return false, errors.Wrap(err, "check xtrabackup sidecar")
		}
		log.Info("Could not check if the backup is still uploading, not waiting for it",
			"timeout", stopBackupTimeout, "reason", err.Error())
	}

	return !uploading, nil
}

// deleteBackupJob deletes the job of the backup, and reports whether it was
// already gone.
func (r *ReconcilePerconaXtraDBClusterBackup) deleteBackupJob(
	ctx context.Context,
	cr *api.PerconaXtraDBClusterBackup,
) (bool, error) {
	err := r.cleanUpJob(ctx, cr)
	if err == nil {
		return false, nil
	}
	if !k8sErrors.IsNotFound(err) {
		return false, err
	}

	// The cache may not have a job that was just created, so confirm with the
	// API server that there is nothing to delete.
	err = r.client.Delete(ctx, &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      naming.BackupJobName(cr.Name),
			Namespace: cr.Namespace,
		},
	}, client.PropagationPolicy(metav1.DeletePropagationBackground))
	if k8sErrors.IsNotFound(err) {
		return true, nil
	}
	return false, err
}

func (r *ReconcilePerconaXtraDBClusterBackup) hasActiveJobPods(
	ctx context.Context,
	cr *api.PerconaXtraDBClusterBackup,
) (bool, error) {
	// Clusters below 1.16.0 use the "job-name" label.
	for _, label := range []string{naming.LabelPerconaBackupJobName, "job-name"} {
		pods := new(corev1.PodList)
		if err := r.client.List(ctx, pods,
			client.InNamespace(cr.Namespace),
			client.MatchingLabels{label: naming.BackupJobName(cr.Name)},
		); err != nil {
			return false, errors.Wrap(err, "list pods")
		}
		for _, pod := range pods.Items {
			if pod.Status.Phase != corev1.PodSucceeded && pod.Status.Phase != corev1.PodFailed {
				return true, nil
			}
		}
	}
	return false, nil
}

// isSidecarUploading reports whether the xtrabackup sidecar is still taking this
// backup. The upload runs in the PXC pod, and it's cancelled when the job pod
// disconnects, which the sidecar may not notice if the job's node went down.
func (r *ReconcilePerconaXtraDBClusterBackup) isSidecarUploading(
	ctx context.Context,
	cr *api.PerconaXtraDBClusterBackup,
) (bool, error) {
	// The source pod is set only for backups taken by the sidecar, and nothing is
	// uploaded before the destination is set.
	if cr.Status.SourcePod == "" || cr.Status.Destination == "" {
		return false, nil
	}

	pod := new(corev1.Pod)
	if err := r.client.Get(ctx, types.NamespacedName{Namespace: cr.Namespace, Name: cr.Status.SourcePod}, pod); err != nil {
		return false, errors.Wrap(client.IgnoreNotFound(err), "get source pod")
	}
	if !isSidecarRunning(pod) {
		return false, nil
	}

	cluster, err := r.getCluster(ctx, cr)
	if err != nil {
		if k8sErrors.IsNotFound(err) {
			// PXC pods are being deleted with the cluster.
			return false, nil
		}
		return false, err
	}

	password, err := r.xtrabackupPassword(ctx, cluster)
	if err != nil {
		return false, errors.Wrap(err, "get the xtrabackup user password")
	}

	host := pxc.NewSourceNode(cluster, cr.Status.SourcePod).FQDN
	sidecar, closeConn, err := r.newXtrabackupClientFunc(ctx, host, password)
	if err != nil {
		return false, errors.Wrapf(err, "connect to %s", host)
	}
	defer closeConn() //nolint:errcheck

	ctx, cancel := context.WithTimeout(ctx, sidecarRequestTimeout)
	defer cancel()

	current, err := sidecar.GetCurrentBackupConfig(ctx, &xbscapi.GetCurrentBackupConfigRequest{})
	if err != nil {
		return false, errors.Wrapf(err, "get current backup of %s", host)
	}

	return current.GetDestination() == cr.Status.Destination.PathWithoutBucket(), nil
}

func isSidecarRunning(pod *corev1.Pod) bool {
	for _, c := range pod.Status.ContainerStatuses {
		if c.Name == xtrabackupSidecarContainer {
			return c.State.Running != nil
		}
	}
	return false
}
