package pxcrestore

import (
	"context"
	"time"

	"github.com/pkg/errors"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	k8sretry "k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/naming"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/backup/storage"
)

func getBackupFromBackupSource(cr *api.PerconaXtraDBClusterRestore) (*api.PerconaXtraDBClusterBackup, error) {
	if cr.Spec.BackupSource == nil {
		return nil, nil
	}
	status := cr.Spec.BackupSource.DeepCopy()
	status.State = api.BackupSucceeded
	status.CompletedAt = nil
	status.LastScheduled = nil
	addMissingDestinationPrefix(status)

	if status.Type == "" && status.Destination.IsIncremental() {
		status.Type = api.BackupTypeIncremental
	}

	if cr.Spec.PITR != nil {
		// In case of BackupSource, we do not know the latest restorable time,
		// so we assume the user provides a valid date and set it here so that validation
		// can pass.
		if cr.Spec.PITR.Type == api.PITRTypeDate {
			parsedTime, err := time.Parse(time.DateTime, cr.Spec.PITR.Date)
			if err != nil {
				return nil, errors.Wrap(err, "parse datetime")
			}
			status.LatestRestorableTime = &metav1.Time{Time: parsedTime}
		}
	}

	return &api.PerconaXtraDBClusterBackup{
		ObjectMeta: metav1.ObjectMeta{
			Name:      cr.Name,
			Namespace: cr.Namespace,
		},
		Spec: api.PXCBackupSpec{
			PXCCluster:  cr.Spec.PXCCluster,
			StorageName: cr.Spec.BackupSource.StorageName,
		},
		Status: *status,
	}, nil

}

// addMissingDestinationPrefix adds the s3:// or azure:// prefix to a backupSource
// destination that has none, using the storage section set in backupSource.
// The restorer is chosen by the destination prefix, so without it the restore
// fails with "unknown backup storage type".
func addMissingDestinationPrefix(status *api.PXCBackupStatus) {
	if status.Destination.StorageTypePrefix() != "" {
		return
	}

	switch status.GetStorageType(nil) {
	case api.BackupStorageS3:
		status.Destination = api.PXCBackupDestination(api.AwsBlobStoragePrefix + status.Destination.String())
	case api.BackupStorageAzure:
		status.Destination = api.PXCBackupDestination(api.AzureBlobStoragePrefix + status.Destination.String())
	}
}

func getBackup(ctx context.Context, cl client.Client, cr *api.PerconaXtraDBClusterRestore) (*api.PerconaXtraDBClusterBackup, error) {
	if cr.Spec.BackupSource != nil {
		return getBackupFromBackupSource(cr)
	}

	bcp := &api.PerconaXtraDBClusterBackup{}
	if err := cl.Get(ctx, types.NamespacedName{Name: cr.Spec.BackupName, Namespace: cr.Namespace}, bcp); err != nil {
		return bcp, errors.Wrapf(err, "get backup %s", cr.Spec.BackupName)
	}
	if bcp.Status.State != api.BackupSucceeded {
		return bcp, errors.Errorf("backup %s didn't finished yet, current state: %s", bcp.Name, bcp.Status.State)
	}

	return bcp, nil
}

func setStatus(ctx context.Context, cl client.Client, cr *api.PerconaXtraDBClusterRestore) error {
	err := k8sretry.RetryOnConflict(k8sretry.DefaultRetry, func() error {
		restore := new(api.PerconaXtraDBClusterRestore)
		if err := cl.Get(ctx, client.ObjectKeyFromObject(cr), restore); err != nil {
			return err
		}

		if restore.Status.State == api.RestoreSucceeded {
			tm := metav1.NewTime(time.Now())
			cr.Status.CompletedAt = &tm
		}
		restore.Status = cr.Status

		return cl.Status().Update(ctx, restore)
	})
	if err != nil {
		return errors.Wrap(err, "send update")
	}

	return nil
}

func isOtherRestoreInProgress(ctx context.Context, cl client.Client, cr *api.PerconaXtraDBClusterRestore) (*api.PerconaXtraDBClusterRestore, error) {
	rJobsList := &api.PerconaXtraDBClusterRestoreList{}
	if err := cl.List(
		ctx,
		rJobsList,
		&client.ListOptions{
			Namespace: cr.Namespace,
		},
	); err != nil {
		return nil, errors.Wrap(err, "get restore jobs list")
	}

	for _, j := range rJobsList.Items {
		if j.Spec.PXCCluster == cr.Spec.PXCCluster &&
			j.Name != cr.Name && j.Status.State != api.RestoreFailed &&
			j.Status.State != api.RestoreSucceeded {
			return &j, nil
		}
	}
	return nil, nil
}

func isJobFinished(checkJob *batchv1.Job) (bool, error) {
	for _, c := range checkJob.Status.Conditions {
		if c.Status != corev1.ConditionTrue {
			continue
		}

		switch c.Type {
		case batchv1.JobComplete:
			return true, nil
		case batchv1.JobFailed:
			return false, errors.Errorf("job %s failed: %s", checkJob.Name, c.Message)
		}
	}
	return false, nil
}

func (r *ReconcilePerconaXtraDBClusterRestore) isPITRReady(ctx context.Context, cluster *api.PerconaXtraDBCluster, bcp *api.PerconaXtraDBClusterBackup) (bool, error) {
	cond := meta.FindStatusCondition(bcp.Status.Conditions, api.BackupConditionPITRReady)
	if cond != nil && cond.Status == metav1.ConditionFalse {
		return false, nil
	}

	opts, err := storage.GetOptionsFromBackup(ctx, r.client, cluster, bcp)
	if err != nil {
		return false, errors.Wrap(err, "failed to get storage options")
	}

	stg, err := r.newStorageClientFunc(ctx, opts)
	if err != nil {
		return false, errors.Wrap(err, "new storage")
	}

	destination := bcp.Status.Destination
	if destination.IsIncremental() {
		// Binlog gaps are recorded only on full backups.
		destination = destination.IncrementalBaseDestination()
		_, basePrefix := destination.BucketAndPrefix()
		stg.SetPrefix(basePrefix)
	}

	filepath := destination.BackupName() + "." + naming.PITRNotReady
	objReader, err := stg.GetObject(ctx, filepath)
	if err == nil {
		objReader.Close()
		return false, nil
	}
	if errors.Is(err, storage.ErrObjectNotFound) {
		return true, nil
	}

	return false, errors.Wrap(err, "get pitr-not-ready file from storage")
}
