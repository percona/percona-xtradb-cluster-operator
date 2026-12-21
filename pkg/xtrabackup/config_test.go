package xtrabackup

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	pxcv1 "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"
	xbscapi "github.com/percona/percona-xtradb-cluster-operator/pkg/xtrabackup/api"
)

func TestBackupConfigForDestination(t *testing.T) {
	const namespace = "pxc"
	const predecessor = "prefix/cluster1-2026-11-03-10:00:00-full"

	scheme := runtime.NewScheme()
	require.NoError(t, pxcv1.SchemeBuilder.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))

	secret := func(name string, data map[string][]byte) *corev1.Secret {
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			Data:       data,
		}
	}

	backup := func(status pxcv1.PXCBackupStatus, opts ...*pxcv1.BackupContainerOptions) *pxcv1.PerconaXtraDBClusterBackup {
		bcp := &pxcv1.PerconaXtraDBClusterBackup{
			ObjectMeta: metav1.ObjectMeta{Name: "backup1", Namespace: namespace},
			Spec:       pxcv1.PXCBackupSpec{PXCCluster: "cluster1", StorageName: "s3-us-west"},
			Status:     status,
		}
		if len(opts) > 0 {
			bcp.Spec.ContainerOptions = opts[0]
		}
		return bcp
	}

	encryptArgs := []string{"--encrypt=AES256", "--encrypt-key-file=/etc/key"}

	clusterWithStorageOptions := func(opts *pxcv1.BackupContainerOptions) *pxcv1.PerconaXtraDBCluster {
		return &pxcv1.PerconaXtraDBCluster{
			Spec: pxcv1.PerconaXtraDBClusterSpec{
				Backup: &pxcv1.BackupSpec{
					Storages: map[string]*pxcv1.BackupStorageSpec{
						"s3-us-west": {Type: pxcv1.BackupStorageS3, ContainerOptions: opts},
					},
				},
			},
		}
	}

	s3Status := pxcv1.PXCBackupStatus{
		StorageType: pxcv1.BackupStorageS3,
		S3:          &pxcv1.BackupStorageS3Spec{Bucket: "my-bucket", CredentialsSecret: "s3-creds"},
	}

	tests := map[string]struct {
		backup  *pxcv1.PerconaXtraDBClusterBackup
		cluster *pxcv1.PerconaXtraDBCluster
		secrets []*corev1.Secret
		assert  func(t *testing.T, cfg *xbscapi.BackupConfig)
		wantErr string
	}{
		"s3 carries the bucket and the resolved credentials": {
			backup: backup(pxcv1.PXCBackupStatus{
				StorageType: pxcv1.BackupStorageS3,
				S3: &pxcv1.BackupStorageS3Spec{
					Bucket:            "my-bucket/prefix",
					Region:            "us-west-1",
					EndpointURL:       "https://minio:9000",
					CredentialsSecret: "s3-creds",
				},
			}),
			secrets: []*corev1.Secret{secret("s3-creds", map[string][]byte{
				"AWS_ACCESS_KEY_ID":     []byte("key-id"),
				"AWS_SECRET_ACCESS_KEY": []byte("secret-key"),
			})},
			assert: func(t *testing.T, cfg *xbscapi.BackupConfig) {
				assert.Equal(t, xbscapi.BackupStorageType_S3, cfg.Type)
				require.NotNil(t, cfg.S3)
				assert.Equal(t, "my-bucket", cfg.S3.Bucket)
				assert.Equal(t, "us-west-1", cfg.S3.Region)
				assert.Equal(t, "https://minio:9000", cfg.S3.EndpointUrl)
				assert.Equal(t, "key-id", cfg.S3.AccessKey)
				assert.Equal(t, "secret-key", cfg.S3.SecretKey)
				assert.Nil(t, cfg.Azure)
			},
		},
		"azure carries the container and the resolved credentials": {
			backup: backup(pxcv1.PXCBackupStatus{
				StorageType: pxcv1.BackupStorageAzure,
				Azure: &pxcv1.BackupStorageAzureSpec{
					ContainerPath:     "my-container/prefix",
					Endpoint:          "https://azurite:10000",
					CredentialsSecret: "azure-creds",
				},
			}),
			secrets: []*corev1.Secret{secret("azure-creds", map[string][]byte{
				"AZURE_STORAGE_ACCOUNT_NAME": []byte("account"),
				"AZURE_STORAGE_ACCOUNT_KEY":  []byte("account-key"),
			})},
			assert: func(t *testing.T, cfg *xbscapi.BackupConfig) {
				assert.Equal(t, xbscapi.BackupStorageType_AZURE, cfg.Type)
				require.NotNil(t, cfg.Azure)
				assert.Equal(t, "my-container", cfg.Azure.ContainerName)
				assert.Equal(t, "account", cfg.Azure.StorageAccount)
				assert.Equal(t, "account-key", cfg.Azure.AccessKey)
				assert.Nil(t, cfg.S3)
			},
		},
		// The sidecar works out its decryption flags from these, so an
		// encrypted backup is unreadable if they are dropped.
		"container args are carried through": {
			backup: backup(
				pxcv1.PXCBackupStatus{
					StorageType: pxcv1.BackupStorageS3,
					S3:          &pxcv1.BackupStorageS3Spec{Bucket: "my-bucket", CredentialsSecret: "s3-creds"},
				},
				&pxcv1.BackupContainerOptions{
					Args: pxcv1.BackupContainerArgs{
						Xtrabackup: []string{"--encrypt=AES256", "--encrypt-key-file=/etc/key"},
					},
				},
			),
			secrets: []*corev1.Secret{secret("s3-creds", map[string][]byte{})},
			assert: func(t *testing.T, cfg *xbscapi.BackupConfig) {
				require.NotNil(t, cfg.ContainerOptions)
				require.NotNil(t, cfg.ContainerOptions.Args)
				assert.Equal(t,
					[]string{"--encrypt=AES256", "--encrypt-key-file=/etc/key"},
					cfg.ContainerOptions.Args.Xtrabackup)
			},
		},
		"storage container args are used when the backup sets none": {
			backup: backup(s3Status),
			cluster: clusterWithStorageOptions(&pxcv1.BackupContainerOptions{
				Args: pxcv1.BackupContainerArgs{Xtrabackup: encryptArgs},
			}),
			secrets: []*corev1.Secret{secret("s3-creds", map[string][]byte{})},
			assert: func(t *testing.T, cfg *xbscapi.BackupConfig) {
				require.NotNil(t, cfg.ContainerOptions)
				require.NotNil(t, cfg.ContainerOptions.Args)
				assert.Equal(t, encryptArgs, cfg.ContainerOptions.Args.Xtrabackup)
			},
		},
		"backup container args win over the storage's": {
			backup: backup(s3Status, &pxcv1.BackupContainerOptions{
				Args: pxcv1.BackupContainerArgs{Xtrabackup: encryptArgs},
			}),
			cluster: clusterWithStorageOptions(&pxcv1.BackupContainerOptions{
				Args: pxcv1.BackupContainerArgs{Xtrabackup: []string{"--encrypt=AES128", "--encrypt-key-file=/etc/other"}},
			}),
			secrets: []*corev1.Secret{secret("s3-creds", map[string][]byte{})},
			assert: func(t *testing.T, cfg *xbscapi.BackupConfig) {
				require.NotNil(t, cfg.ContainerOptions)
				require.NotNil(t, cfg.ContainerOptions.Args)
				assert.Equal(t, encryptArgs, cfg.ContainerOptions.Args.Xtrabackup)
			},
		},
		"no container args anywhere leaves them unset": {
			backup:  backup(s3Status),
			cluster: clusterWithStorageOptions(nil),
			secrets: []*corev1.Secret{secret("s3-creds", map[string][]byte{})},
			assert: func(t *testing.T, cfg *xbscapi.BackupConfig) {
				assert.Nil(t, cfg.ContainerOptions)
			},
		},
		// Rejected by GetOptionsFromBackup before the storage switch here is
		// reached - it only ever yields S3 or Azure options, so this function's
		// own default arm is unreachable and stays as a guard.
		"a backup with no recorded storage is rejected upstream": {
			backup:  backup(pxcv1.PXCBackupStatus{StorageType: pxcv1.BackupStorageFilesystem}),
			wantErr: "get storage options",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tt.backup)
			for _, s := range tt.secrets {
				builder = builder.WithObjects(s)
			}

			cfg, err := BackupConfigForDestination(t.Context(), builder.Build(), tt.cluster, tt.backup, predecessor)

			if tt.wantErr != "" {
				require.Error(t, err)
				assert.ErrorContains(t, err, tt.wantErr)
				return
			}

			require.NoError(t, err)

			// Always the backup being continued, never the one being taken.
			assert.Equal(t, predecessor, cfg.Destination)
			tt.assert(t, cfg)
		})
	}
}
