package xtrabackup

import (
	"context"

	"github.com/pkg/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/backup/storage"
	xbscapi "github.com/percona/percona-xtradb-cluster-operator/pkg/xtrabackup/api"
)

// BackupConfigForDestination builds the config the xtrabackup sidecar needs to
// reach one object in a backup's storage.
func BackupConfigForDestination(
	ctx context.Context,
	cl client.Client,
	cluster *api.PerconaXtraDBCluster,
	backup *api.PerconaXtraDBClusterBackup,
	destination string,
) (*xbscapi.BackupConfig, error) {
	opts, err := storage.GetOptionsFromBackup(ctx, cl, cluster, backup)
	if err != nil {
		return nil, errors.Wrap(err, "get storage options")
	}

	cfg := &xbscapi.BackupConfig{
		Destination: destination,
		VerifyTls:   backup.Status.VerifyTLS == nil || *backup.Status.VerifyTLS,
	}

	containerOptions := backup.Spec.ContainerOptions
	if containerOptions == nil && cluster != nil && cluster.Spec.Backup != nil {
		if s, ok := cluster.Spec.Backup.Storages[backup.Spec.StorageName]; ok && s != nil {
			containerOptions = s.ContainerOptions
		}
	}

	if containerOptions != nil {
		args := containerOptions.Args
		cfg.ContainerOptions = &xbscapi.ContainerOptions{
			Args: &xbscapi.BackupContainerArgs{
				Xtrabackup: args.Xtrabackup,
				Xbcloud:    args.Xbcloud,
				Xbstream:   args.Xbstream,
			},
		}
	}

	switch o := opts.(type) {
	case *storage.S3Options:
		cfg.Type = xbscapi.BackupStorageType_S3
		cfg.S3 = &xbscapi.S3Config{
			Bucket:                o.BucketName,
			Region:                o.Region,
			EndpointUrl:           o.Endpoint,
			AccessKey:             o.AccessKeyID,
			SecretKey:             o.SecretAccessKey,
			SessionToken:          o.SessionToken,
			ForcePathStyle:        o.ForcePathStyle,
			SkipBucketExistsCheck: o.SkipBucketExistsCheck,
		}
	case *storage.AzureOptions:
		cfg.Type = xbscapi.BackupStorageType_AZURE
		cfg.Azure = &xbscapi.AzureConfig{
			ContainerName:  o.Container,
			EndpointUrl:    o.Endpoint,
			StorageAccount: o.StorageAccount,
			AccessKey:      o.AccessKey,
		}
	default:
		return nil, errors.Errorf("backup %s/%s is in storage %q, which the xtrabackup sidecar cannot be asked about",
			backup.GetNamespace(), backup.GetName(), backup.Status.StorageType)
	}

	return cfg, nil
}
