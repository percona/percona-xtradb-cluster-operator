// Package logical restores logical (MySQL Shell) backups. Like a physical
// restore, it stops the cluster and keeps only the first PXC pod's data
// volume. A job then runs a standalone mysqld on that volume and loads the
// dump into it with MySQL Shell straight from the storage, and the cluster is
// started again, the other PXC pods joining by SST.
package logical

import (
	"context"
	"fmt"
	"strings"

	"github.com/pkg/errors"
	batchv1 "k8s.io/api/batch/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	api "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/controller/pxcrestore/common"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/k8s"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/naming"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/app/binlogcollector"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/backup"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/backup/storage"
)

const (
	// dumpStartedObject is the file MySQL Shell writes when a dump starts.
	// Its presence tells a logical backup apart from a physical one, whether
	// the dump is complete or not.
	dumpStartedObject = "@.json"
	// dumpCompleteObject is the file MySQL Shell writes last. Its presence
	// marks a logical backup as complete.
	dumpCompleteObject = "@.done.json"
)

// invalidateBinlogCacheFunc invalidates the cache of the cluster's binlog
// collector.
type invalidateBinlogCacheFunc func(ctx context.Context, cl client.Client, cluster *api.PerconaXtraDBCluster) error

type controller struct {
	common.Options

	invalidateBinlogCache invalidateBinlogCacheFunc
}

// NewController returns the controller that restores a logical backup.
func NewController(opts common.Options) *controller {
	return &controller{
		Options:               opts,
		invalidateBinlogCache: binlogcollector.InvalidateCache,
	}
}

func (c *controller) Restore(ctx context.Context) error {
	switch c.CR.Status.State {
	case api.RestoreStarting:
		return c.reconcileStateNew(ctx)
	case api.RestoreStopCluster:
		return c.reconcileStateStopCluster(ctx)
	case api.RestoreRestore:
		return c.reconcileStateRestore(ctx)
	case api.RestoreStartCluster:
		return c.reconcileStateStartCluster(ctx)
	}

	return errors.Errorf("unknown state of a logical restore: %s", c.CR.Status.State)
}

// IsLogicalBackup returns true if the backup in the storage is a logical backup.
func IsLogicalBackup(ctx context.Context, opts common.Options) (bool, error) {
	objects, err := listBackupObjects(ctx, opts)
	if err != nil {
		return false, err
	}

	return hasObject(objects, opts.Backup, dumpStartedObject), nil
}

// listBackupObjects lists the objects of the backup in its storage.
func listBackupObjects(ctx context.Context, opts common.Options) ([]string, error) {
	storageOpts, err := storage.GetOptionsFromBackup(ctx, opts.Client, opts.Cluster, opts.Backup)
	if err != nil {
		return nil, errors.Wrap(err, "get storage options")
	}

	s, err := opts.NewStorageClient(ctx, storageOpts)
	if err != nil {
		return nil, errors.Wrap(err, "create storage client")
	}

	objects, err := s.ListObjects(ctx, common.BackupListPath(s.GetPrefix(), opts.Backup.Status.Destination))
	if err != nil {
		return nil, errors.Wrap(err, "list backup objects")
	}

	return objects, nil
}

// hasObject reports whether the listed objects of the backup include the
// object with the given name, directly under the backup's directory.
func hasObject(objects []string, bcp *api.PerconaXtraDBClusterBackup, name string) bool {
	expected := bcp.Status.Destination.BackupName() + "/" + name
	for _, object := range objects {
		if strings.TrimPrefix(object, "/") == expected {
			return true
		}
	}
	return false
}

func validate(
	cr *api.PerconaXtraDBClusterRestore,
	cluster *api.PerconaXtraDBCluster,
	bcp *api.PerconaXtraDBClusterBackup,
) error {
	if cr.Spec.PITR != nil {
		return errors.New("point-in-time recovery is not supported for logical backups")
	}

	if cluster.CompareVersionWith("1.21.0") < 0 {
		return errors.New("logical restores require crVersion 1.21.0 or newer")
	}

	// TODO: support other storage types
	if bcp.Status.Destination.StorageTypePrefix() != api.AwsBlobStoragePrefix {
		return errors.New("logical backups are supported only on s3 storage")
	}

	if cluster.Status.PXC.Version != "" {
		cmp, err := cluster.CompareMySQLVersion("8.0.0")
		if err == nil && cmp < 0 {
			return errors.Errorf("logical restores require PXC 8.0 or newer, the cluster runs %s", cluster.Status.PXC.Version)
		}
	}

	return nil
}

func (c *controller) reconcileStateNew(ctx context.Context) error {
	log := logf.FromContext(ctx)
	cr, cluster, bcp := c.CR, c.Cluster, c.Backup

	if err := validate(cr, cluster, bcp); err != nil {
		common.FailRestore(cr, err.Error())
		return nil
	}

	objects, err := listBackupObjects(ctx, c.Options)
	if err != nil {
		common.FailRestore(cr, fmt.Sprintf("failed to validate backup existence: %s", err.Error()))
		return nil
	}
	if !hasObject(objects, bcp, dumpCompleteObject) {
		common.FailRestore(cr, fmt.Sprintf("backup not found or incomplete: no %s object in %s", dumpCompleteObject, bcp.Status.Destination))
		return nil
	}

	initImage, err := k8s.GetInitImage(ctx, cluster, c.Client)
	if err != nil {
		return errors.Wrap(err, "get init image")
	}

	job, err := backup.LogicalRestoreJob(ctx, cr, bcp, cluster, initImage, c.Scheme)
	if err != nil {
		common.FailRestore(cr, fmt.Sprintf("failed to create restore job: %s", err.Error()))
		return nil
	}

	if err := c.validateJob(ctx, job); err != nil {
		common.FailRestore(cr, fmt.Sprintf("failed to validate job: %s", err.Error()))
		return nil
	}

	common.RecordClusterSizes(cr, cluster)

	log.Info("stopping cluster", "cluster", cr.Spec.PXCCluster)
	cr.Status.State = api.RestoreStopCluster
	return nil
}

func (c *controller) validateJob(ctx context.Context, job *batchv1.Job) error {
	if c.Backup.Status.S3.CredentialsSecret == "" {
		return nil
	}

	return common.ValidateJobSecrets(ctx, c.Client, job)
}

func (c *controller) reconcileStateStopCluster(ctx context.Context) error {
	log := logf.FromContext(ctx)
	cr, cluster, bcp := c.CR, c.Cluster, c.Backup

	if err := common.StopCluster(ctx, c.Client, cluster); err != nil {
		return err
	}

	initImage, err := k8s.GetInitImage(ctx, cluster, c.Client)
	if err != nil {
		return errors.Wrap(err, "get init image")
	}

	job, err := backup.LogicalRestoreJob(ctx, cr, bcp, cluster, initImage, c.Scheme)
	if err != nil {
		common.FailRestore(cr, fmt.Sprintf("failed to create restore job: %s", err.Error()))
		return nil
	}

	log.Info("starting logical restore", "cluster", cr.Spec.PXCCluster, "backup", bcp.Name, "job", job.Name)
	if err := c.Client.Create(ctx, job); client.IgnoreAlreadyExists(err) != nil {
		return errors.Wrap(err, "create restore job")
	}

	cr.Status.State = api.RestoreRestore
	return nil
}

func (c *controller) reconcileStateRestore(ctx context.Context) error {
	log := logf.FromContext(ctx)
	cr, cluster := c.CR, c.Cluster

	job := new(batchv1.Job)
	if err := c.Client.Get(ctx, types.NamespacedName{
		Name:      naming.RestoreJobName(cr, false),
		Namespace: cr.Namespace,
	}, job); err != nil {
		return errors.Wrap(err, "failed to get restore job")
	}

	finished, err := common.IsJobFinished(job)
	if err != nil {
		common.FailRestore(cr, err.Error())
		return nil
	}
	if !finished {
		log.Info("Waiting for restore job to finish", "job", job.Name)
		return nil
	}

	// The restore is not in the binary logs, so the binlog collector has to
	// start over from the restored cluster.
	if cluster.Spec.Backup.PITR.Enabled {
		if err := c.invalidateBinlogCache(ctx, c.Client, cluster); err != nil {
			log.Error(err, "failed to invalidate binlog collector cache")
		}
	}

	log.Info("starting cluster", "cluster", cr.Spec.PXCCluster, "job", job.Name)
	cr.Status.State = api.RestoreStartCluster
	return nil
}

func (c *controller) reconcileStateStartCluster(ctx context.Context) error {
	log := logf.FromContext(ctx)
	cr := c.CR

	started, err := common.StartCluster(ctx, c.Client, cr, c.Cluster)
	if err != nil || !started {
		return err
	}

	log.Info("logical restore finished", "cluster", cr.Spec.PXCCluster)
	cr.Status.State = api.RestoreSucceeded
	return nil
}
