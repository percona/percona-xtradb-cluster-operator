package server

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/percona/percona-xtradb-cluster-operator/pkg/naming"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/xtrabackup/api"
)

func TestBackupLogPath(t *testing.T) {
	path, err := backupLogPath("cron-cluster1-s3-2026.12.17")
	require.NoError(t, err)
	assert.Equal(t, naming.BackupLogDir+"/cron-cluster1-s3-2026.12.17.log", path)

	for _, name := range []string{"", ".", "..", "../b", "/b", "a/b", "b/"} {
		t.Run(name, func(t *testing.T) {
			_, err := backupLogPath(name)
			assert.Equal(t, codes.InvalidArgument, status.Code(err))
		})
	}
}

func TestValidateBackupConfig(t *testing.T) {
	valid := []*api.BackupConfig{
		{Type: api.BackupStorageType_S3, S3: &api.S3Config{}},
		{Type: api.BackupStorageType_AZURE, Azure: &api.AzureConfig{}},
		{Type: api.BackupStorageType_GCS, Gcs: &api.GCSConfig{}},
	}
	for _, cfg := range valid {
		assert.NoError(t, validateBackupConfig(cfg))
	}

	invalid := []*api.BackupConfig{
		nil,
		{},
		{Type: api.BackupStorageType_AZURE, S3: &api.S3Config{}},
		{Type: api.BackupStorageType_GCS},
		{Type: api.BackupStorageType(99)},
	}
	for _, cfg := range invalid {
		assert.Equal(t, codes.InvalidArgument, status.Code(validateBackupConfig(cfg)))
	}
}
