package pxcbackup

import (
	"github.com/pkg/errors"

	api "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"
)

// isLogicalBackup reports whether the backup was requested as a logical one.
func isLogicalBackup(cr *api.PerconaXtraDBClusterBackup) bool {
	return cr.Spec.Type == api.BackupTypeLogical
}

// validateLogicalBackup checks that the cluster and the storage can be used
// for a logical backup.
func validateLogicalBackup(cluster *api.PerconaXtraDBCluster, storageName string, storageSpec *api.BackupStorageSpec) error {
	if cluster.CompareVersionWith("1.21.0") < 0 {
		return errors.Errorf("logical backups require crVersion 1.21.0 or newer")
	}

	if storageSpec.Type != api.BackupStorageS3 {
		return errors.Errorf("logical backups are supported only on s3 storage, storage %s has type %s", storageName, storageSpec.Type)
	}

	return nil
}
