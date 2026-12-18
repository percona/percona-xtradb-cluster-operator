package server

import (
	"path/filepath"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/percona/percona-xtradb-cluster-operator/pkg/naming"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/xtrabackup/api"
)

// backupLogPath returns the path of a backup's log file.
func backupLogPath(backupName string) (string, error) {
	if backupName == "" || backupName == "." || backupName == ".." || filepath.Base(backupName) != backupName {
		return "", status.Errorf(codes.InvalidArgument, "invalid backup_name %q", backupName)
	}
	return filepath.Join(naming.BackupLogDir, backupName+".log"), nil
}

func validateBackupConfig(cfg *api.BackupConfig) error {
	if cfg == nil {
		return status.Error(codes.InvalidArgument, "backup_config is required")
	}

	ok := false
	switch cfg.Type {
	case api.BackupStorageType_S3:
		ok = cfg.S3 != nil
	case api.BackupStorageType_AZURE:
		ok = cfg.Azure != nil
	case api.BackupStorageType_GCS:
		ok = cfg.Gcs != nil
	}
	if !ok {
		return status.Errorf(codes.InvalidArgument, "backup_config has no settings for storage type %s", cfg.Type)
	}
	return nil
}
