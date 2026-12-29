package server

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/percona/percona-xtradb-cluster-operator/pkg/xtrabackup/api"
)

func TestGetCurrentBackupConfig(t *testing.T) {
	tests := map[string]struct {
		current  *api.BackupConfig
		expected *api.BackupConfig
	}{
		"no backup is running": {
			expected: &api.BackupConfig{},
		},
		"running backup is reported without its credentials": {
			current: &api.BackupConfig{
				Destination: "prefix/backup",
				Type:        api.BackupStorageType_S3,
				S3:          &api.S3Config{AccessKey: "access", SecretKey: "secret"},
			},
			expected: &api.BackupConfig{
				Destination: "prefix/backup",
				Type:        api.BackupStorageType_S3,
			},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			s := new(appServer)
			if tt.current != nil {
				s.backupStatus.setBackupConfig(tt.current)
			}

			got, err := s.GetCurrentBackupConfig(t.Context(), &api.GetCurrentBackupConfigRequest{})
			require.NoError(t, err)
			assert.True(t, proto.Equal(tt.expected, got), "got %v", got)
		})
	}
}
