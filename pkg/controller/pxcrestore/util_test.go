package pxcrestore

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"
)

func TestGetBackupFromBackupSourceDestinationPrefix(t *testing.T) {
	tests := map[string]struct {
		source              api.PXCBackupStatus
		expectedDestination string
	}{
		"s3 without prefix": {
			source: api.PXCBackupStatus{
				Destination: "operator-testing/backup-full",
				S3:          &api.BackupStorageS3Spec{Bucket: "operator-testing"},
			},
			expectedDestination: "s3://operator-testing/backup-full",
		},
		"s3 with prefix": {
			source: api.PXCBackupStatus{
				Destination: "s3://operator-testing/backup-full",
				S3:          &api.BackupStorageS3Spec{Bucket: "operator-testing"},
			},
			expectedDestination: "s3://operator-testing/backup-full",
		},
		"azure without prefix": {
			source: api.PXCBackupStatus{
				Destination: "operator-testing/backup-full",
				Azure:       &api.BackupStorageAzureSpec{ContainerPath: "operator-testing"},
			},
			expectedDestination: "azure://operator-testing/backup-full",
		},
		"azure with prefix": {
			source: api.PXCBackupStatus{
				Destination: "azure://operator-testing/backup-full",
				Azure:       &api.BackupStorageAzureSpec{ContainerPath: "operator-testing"},
			},
			expectedDestination: "azure://operator-testing/backup-full",
		},
		"pvc is left as is": {
			source: api.PXCBackupStatus{
				Destination: "pvc/xb-backup",
				PVC:         &corev1.PersistentVolumeClaimSpec{},
			},
			expectedDestination: "pvc/xb-backup",
		},
		"no storage section is left as is": {
			source: api.PXCBackupStatus{
				Destination: "operator-testing/backup-full",
			},
			expectedDestination: "operator-testing/backup-full",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			source := tt.source
			cr := &api.PerconaXtraDBClusterRestore{
				ObjectMeta: metav1.ObjectMeta{Name: "restore", Namespace: "ns"},
				Spec: api.PerconaXtraDBClusterRestoreSpec{
					PXCCluster:   "cluster",
					BackupSource: &source,
				},
			}

			bcp, err := getBackupFromBackupSource(cr)
			require.NoError(t, err)

			assert.Equal(t, tt.expectedDestination, bcp.Status.Destination.String())
			assert.Equal(t, tt.source.Destination, cr.Spec.BackupSource.Destination, "restore spec must not be changed")
		})
	}
}
