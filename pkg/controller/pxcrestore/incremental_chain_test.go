package pxcrestore

import (
	"context"
	"path"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	api "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/backup/storage"
	mockstorage "github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/backup/storage/mock"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/version"
)

func TestRestorerIncrementalChain(t *testing.T) {
	const (
		namespace = "namespace"
		baseName  = "c1-2026-11-03-10:00:00-full"
		incr1     = "c1-2026-11-03-11:00:00-incr"
		incr2     = "c1-2026-11-03-12:00:00-incr"
	)

	newBackup := func(dest string, bcpType api.PXCBackupType) *api.PerconaXtraDBClusterBackup {
		bcp := &api.PerconaXtraDBClusterBackup{
			ObjectMeta: metav1.ObjectMeta{Name: "target-backup", Namespace: namespace},
			Spec:       api.PXCBackupSpec{PXCCluster: "c1", StorageName: "s3-us-west"},
			Status: api.PXCBackupStatus{
				State:       api.BackupSucceeded,
				Type:        bcpType,
				Destination: api.PXCBackupDestination(dest),
				S3:          &api.BackupStorageS3Spec{CredentialsSecret: "s3-secret"},
			},
		}
		if bcp.Status.Destination.StorageTypePrefix() == api.AzureBlobStoragePrefix {
			bcp.Spec.StorageName = "azure-blob"
			bcp.Status.S3 = nil
			bcp.Status.Azure = &api.BackupStorageAzureSpec{CredentialsSecret: "azure-secret"}
		}
		return bcp
	}

	tests := map[string]struct {
		bcp         *api.PerconaXtraDBClusterBackup
		baseMissing bool
		wantChain   *api.RestoreIncrementalChain
		// wantListed are the object-storage paths listed, in order.
		wantListed []string
		wantErr    string
	}{
		"a full restore has no chain and lists nothing": {
			bcp: newBackup("s3://my-bucket/pfx/"+baseName, api.BackupTypeFull),
		},
		"an incremental on s3 resolves its chain and checks its base": {
			bcp: newBackup("s3://my-bucket/pfx/"+baseName+".incr/"+incr2, api.BackupTypeIncremental),
			wantChain: &api.RestoreIncrementalChain{
				Base:         api.PXCBackupDestination("s3://my-bucket/pfx/" + baseName),
				Incrementals: []string{"pfx/" + baseName + ".incr/" + incr1, "pfx/" + baseName + ".incr/" + incr2},
			},
			wantListed: []string{"pfx/" + baseName + ".incr", "pfx/" + baseName},
		},
		"an incremental on azure resolves its chain and checks its base": {
			bcp: newBackup("azure://my-container/pfx/"+baseName+".incr/"+incr2, api.BackupTypeIncremental),
			wantChain: &api.RestoreIncrementalChain{
				Base:         api.PXCBackupDestination("azure://my-container/pfx/" + baseName),
				Incrementals: []string{"pfx/" + baseName + ".incr/" + incr1, "pfx/" + baseName + ".incr/" + incr2},
			},
			wantListed: []string{"pfx/" + baseName + ".incr", "pfx/" + baseName},
		},
		"an incremental on s3 whose base is missing is refused": {
			bcp:         newBackup("s3://my-bucket/pfx/"+baseName+".incr/"+incr2, api.BackupTypeIncremental),
			baseMissing: true,
			wantListed:  []string{"pfx/" + baseName + ".incr", "pfx/" + baseName},
			wantErr: "base backup s3://my-bucket/pfx/" + baseName +
				" of incremental backup s3://my-bucket/pfx/" + baseName + ".incr/" + incr2 + " not found",
		},
		"an incremental on azure whose base is missing is refused": {
			bcp:         newBackup("azure://my-container/pfx/"+baseName+".incr/"+incr2, api.BackupTypeIncremental),
			baseMissing: true,
			wantListed:  []string{"pfx/" + baseName + ".incr", "pfx/" + baseName},
			wantErr: "base backup azure://my-container/pfx/" + baseName +
				" of incremental backup azure://my-container/pfx/" + baseName + ".incr/" + incr2 + " not found",
		},
		"an incremental on gcs is refused before storage is listed": {
			bcp:     newBackup("gs://my-bucket/pfx/"+baseName+".incr/"+incr2, api.BackupTypeIncremental),
			wantErr: "incremental backups are only supported on s3 and azure storages",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			// Model the real clients: ListObjects resolves its argument against
			// the prefix last set.
			clientPrefix := ""
			var listed []string
			stg := new(mockstorage.Storage)
			stg.On("SetPrefix", mock.Anything).Run(func(args mock.Arguments) {
				clientPrefix = args.String(0)
			}).Return()
			stg.On("GetPrefix").Return(func() string { return clientPrefix })
			stg.On("ListObjects", mock.Anything, mock.Anything).Return(func(_ context.Context, prefix string) ([]string, error) {
				fullPath := path.Join(clientPrefix, prefix)
				listed = append(listed, fullPath)
				switch fullPath {
				case "pfx/" + baseName + ".incr":
					return chainListing(prefix, incrObject{incr1, true}, incrObject{incr2, true}), nil
				case "pfx/" + baseName:
					if tt.baseMissing {
						return nil, nil
					}
					return []string{prefix + "xtrabackup_checkpoints.00000000000000000000"}, nil
				}
				return nil, nil
			})

			opts := &restorerOptions{
				cr:  &api.PerconaXtraDBClusterRestore{ObjectMeta: metav1.ObjectMeta{Name: "r", Namespace: namespace}},
				bcp: tt.bcp,
				k8sClient: buildFakeClient(tt.bcp,
					&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "azure-secret", Namespace: namespace}}),
				newStorageClient: func(context.Context, storage.Options) (storage.Storage, error) {
					return stg, nil
				},
			}

			// t.Context() carries no feature gate, so the LSN check is skipped
			// here: TestValidateIncrementalChainLSNs covers it.
			chain, err := opts.IncrementalChain(t.Context())

			assert.Equal(t, tt.wantListed, listed)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				assert.Nil(t, chain)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantChain, chain)
		})
	}
}

// After the chain is resolved in the Starting state, building the restore job
// (in StopCluster, once the cluster is down) must use the recorded chain and
// never list storage again.
func TestCloudRestoreJobUsesRecordedChain(t *testing.T) {
	const (
		clusterName = "test-cluster"
		namespace   = "namespace"
		baseName    = "c1-2026-11-03-10:00:00-full"
		incr1       = "c1-2026-11-03-11:00:00-incr"
		incr2       = "c1-2026-11-03-12:00:00-incr"
	)

	recorded := &api.RestoreIncrementalChain{
		Base:         api.PXCBackupDestination("s3://my-bucket/pfx/" + baseName),
		Incrementals: []string{"pfx/" + baseName + ".incr/" + incr1, "pfx/" + baseName + ".incr/" + incr2},
	}

	tests := map[string]struct {
		chain   *api.RestoreIncrementalChain
		wantErr string
	}{
		"the job applies the chain recorded in the status": {
			chain: recorded,
		},
		"an incremental restore without a recorded chain is refused": {
			wantErr: "incremental restore namespace/test-cluster-restore has no backup chain recorded in its status",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()

			cluster := readDefaultCR(t, clusterName, namespace)
			require.NoError(t, cluster.CheckNSetDefaults(new(version.ServerVersion), logf.FromContext(ctx)))

			bcp := readDefaultBackup(t, clusterName+"-backup", namespace)
			bcp.Spec.StorageName = "s3-us-west"
			bcp.Status.Type = api.BackupTypeIncremental
			bcp.Status.Destination = api.PXCBackupDestination("s3://my-bucket/pfx/" + baseName + ".incr/" + incr2)
			bcp.Status.S3 = &api.BackupStorageS3Spec{Bucket: "my-bucket", CredentialsSecret: "s3-secret"}
			bcp.Status.State = api.BackupSucceeded

			cr := readDefaultRestore(t, clusterName+"-restore", namespace)
			cr.Spec.BackupName = bcp.Name
			cr.Status.IncrementalChain = tt.chain
			require.NoError(t, cr.CheckNsetDefaults())

			r := reconciler(buildFakeClient(cluster, bcp, cr))
			r.newStorageClientFunc = func(context.Context, storage.Options) (storage.Storage, error) {
				t.Fatal("building the restore job must not touch storage")
				return nil, nil
			}

			restorer, err := r.getRestorer(ctx, cr, bcp, cluster)
			require.NoError(t, err)

			job, err := restorer.Job(ctx)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)

			env := map[string]string{}
			for _, e := range job.Spec.Template.Spec.Containers[0].Env {
				env[e.Name] = e.Value
			}
			assert.Equal(t, "my-bucket/pfx/"+baseName, env["S3_BUCKET_URL"], "the job restores the recorded base")
			assert.Equal(t,
				"pfx/"+baseName+".incr/"+incr1+",pfx/"+baseName+".incr/"+incr2,
				env["BACKUP_INCREMENTALS_DEST"], "the job applies the recorded incrementals")
		})
	}
}

// validate is where the chain is resolved: it records the chain in the
// restore's status and lists the chain directory only once, even though it
// also builds the restore job.
func TestValidateRecordsIncrementalChain(t *testing.T) {
	const (
		clusterName = "test-cluster"
		namespace   = "namespace"
		baseName    = "c1-2026-11-03-10:00:00-full"
		incr1       = "c1-2026-11-03-11:00:00-incr"
		incr2       = "c1-2026-11-03-12:00:00-incr"
	)
	chainDir := "pfx/" + baseName + ".incr"

	tests := map[string]struct {
		target    string
		wantChain *api.RestoreIncrementalChain
	}{
		"an incremental restore records the chain up to its target": {
			target: incr2,
			wantChain: &api.RestoreIncrementalChain{
				Base:         api.PXCBackupDestination("s3://my-bucket/pfx/" + baseName),
				Incrementals: []string{chainDir + "/" + incr1, chainDir + "/" + incr2},
			},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()

			cluster := readDefaultCR(t, clusterName, namespace)
			require.NoError(t, cluster.CheckNSetDefaults(new(version.ServerVersion), logf.FromContext(ctx)))

			bcp := readDefaultBackup(t, clusterName+"-backup", namespace)
			bcp.Spec.StorageName = "s3-us-west"
			bcp.Status.Type = api.BackupTypeIncremental
			bcp.Status.Destination = api.PXCBackupDestination("s3://my-bucket/" + chainDir + "/" + tt.target)
			// No credentials secret, so ValidateJob skips its secret checks.
			bcp.Status.S3 = &api.BackupStorageS3Spec{Bucket: "my-bucket"}
			bcp.Status.State = api.BackupSucceeded

			cr := readDefaultRestore(t, clusterName+"-restore", namespace)
			cr.Spec.BackupName = bcp.Name
			require.NoError(t, cr.CheckNsetDefaults())

			clientPrefix := ""
			listed := map[string]int{}
			stg := new(mockstorage.Storage)
			stg.On("SetPrefix", mock.Anything).Run(func(args mock.Arguments) {
				clientPrefix = args.String(0)
			}).Return()
			stg.On("GetPrefix").Return(func() string { return clientPrefix })
			stg.On("ListObjects", mock.Anything, mock.Anything).Return(func(_ context.Context, prefix string) ([]string, error) {
				fullPath := path.Join(clientPrefix, prefix)
				listed[fullPath]++
				if fullPath == chainDir {
					return chainListing(prefix, incrObject{incr1, true}, incrObject{incr2, true}), nil
				}
				return []string{prefix + "some-object"}, nil
			})

			r := reconciler(buildFakeClient(cluster, bcp, cr))
			r.newStorageClientFunc = func(context.Context, storage.Options) (storage.Storage, error) {
				return stg, nil
			}
			restorer, err := r.getRestorer(ctx, cr, bcp, cluster)
			require.NoError(t, err)

			require.NoError(t, validate(ctx, restorer, cr))

			assert.Equal(t, tt.wantChain, cr.Status.IncrementalChain)
			assert.Equal(t, 1, listed[chainDir], "the chain directory must be listed once")
		})
	}
}
