package pxcrestore

import (
	"context"
	"io"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	api "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/backup/storage"
	mockstorage "github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/backup/storage/mock"
)

const (
	pitrTestNamespace = "namespace"
	pitrTestFull      = "c1-2026-11-03-10:00:00-full"
	pitrTestIncr      = "c1-2026-11-03-11:00:00-incr"
)

func newPITRTestBackup(name string, bcpType api.PXCBackupType, dest string) *api.PerconaXtraDBClusterBackup {
	bcp := &api.PerconaXtraDBClusterBackup{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: pitrTestNamespace},
		Spec:       api.PXCBackupSpec{PXCCluster: "c1"},
		Status: api.PXCBackupStatus{
			State:       api.BackupSucceeded,
			Type:        bcpType,
			Destination: api.PXCBackupDestination(dest),
		},
	}
	if strings.HasPrefix(dest, api.AzureBlobStoragePrefix) {
		bcp.Status.StorageType = api.BackupStorageAzure
		bcp.Status.Azure = &api.BackupStorageAzureSpec{CredentialsSecret: "azure-secret"}
		return bcp
	}
	bcp.Status.StorageType = api.BackupStorageS3
	bcp.Status.S3 = &api.BackupStorageS3Spec{CredentialsSecret: "s3-secret"}
	return bcp
}

func TestIsPITRReady(t *testing.T) {
	const (
		full       = "s3://bucket/pfx/" + pitrTestFull
		incr       = full + ".incr/" + pitrTestIncr
		fullMarker = "pfx/" + pitrTestFull + ".pitr-not-ready"
	)

	withBucket := func(bcp *api.PerconaXtraDBClusterBackup, bucket string) *api.PerconaXtraDBClusterBackup {
		bcp.Status.S3.Bucket = bucket
		return bcp
	}

	tests := map[string]struct {
		bcp *api.PerconaXtraDBClusterBackup
		// marker is the bucket-relative path of the pitr-not-ready object, if any.
		marker   string
		expected bool
	}{
		"full without a gap": {
			bcp:      newPITRTestBackup("full", api.BackupTypeFull, full),
			expected: true,
		},
		"full with a gap": {
			bcp:    newPITRTestBackup("full", api.BackupTypeFull, full),
			marker: fullMarker,
		},
		"incremental without a gap": {
			bcp:      newPITRTestBackup("incr", api.BackupTypeIncremental, incr),
			expected: true,
		},
		"incremental, gap on its base": {
			bcp:    newPITRTestBackup("incr", api.BackupTypeIncremental, incr),
			marker: fullMarker,
		},
		"incremental with the bucket and prefix set in status, gap on its base": {
			bcp:    withBucket(newPITRTestBackup("incr", api.BackupTypeIncremental, incr), "bucket/pfx"),
			marker: fullMarker,
		},
		"incremental without a prefix, gap on its base": {
			bcp: newPITRTestBackup("incr", api.BackupTypeIncremental,
				"s3://bucket/"+pitrTestFull+".incr/"+pitrTestIncr),
			marker: pitrTestFull + ".pitr-not-ready",
		},
		"incremental on azure, gap on its base": {
			bcp: newPITRTestBackup("incr", api.BackupTypeIncremental,
				"azure://bucket/pfx/"+pitrTestFull+".incr/"+pitrTestIncr),
			marker: fullMarker,
		},
		"incremental, gap on another full": {
			bcp:      newPITRTestBackup("incr", api.BackupTypeIncremental, incr),
			marker:   "pfx/c1-2026-11-04-10:00:00-full.pitr-not-ready",
			expected: true,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			r := reconciler(buildFakeClient(
				&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "azure-secret", Namespace: pitrTestNamespace}},
			))
			r.newStorageClientFunc = func(_ context.Context, opts storage.Options) (storage.Storage, error) {
				// Like the real clients, resolve object names against the prefix.
				var prefix string
				switch o := opts.(type) {
				case *storage.S3Options:
					prefix = o.Prefix
				case *storage.AzureOptions:
					prefix = o.Prefix
				}
				stg := new(mockstorage.Storage)
				stg.On("SetPrefix", mock.Anything).Run(func(args mock.Arguments) {
					prefix = args.String(0)
				}).Return()
				stg.On("GetObject", mock.Anything, mock.Anything).Return(
					func(_ context.Context, objectName string) (io.ReadCloser, error) {
						if tt.marker != "" && path.Join(prefix, objectName) == tt.marker {
							return io.NopCloser(strings.NewReader("")), nil
						}
						return nil, storage.ErrObjectNotFound
					})
				return stg, nil
			}

			ready, err := r.isPITRReady(t.Context(), nil, tt.bcp)
			require.NoError(t, err)
			assert.Equal(t, tt.expected, ready)
		})
	}
}

func TestValidatePITRDateIncremental(t *testing.T) {
	const (
		full = "s3://bucket/pfx/" + pitrTestFull
		incr = full + ".incr/" + pitrTestIncr
	)

	at := func(value string) *metav1.Time {
		parsed, err := time.Parse(time.DateTime, value)
		require.NoError(t, err)
		return &metav1.Time{Time: parsed}
	}

	newFull := func(latest *metav1.Time) *api.PerconaXtraDBClusterBackup {
		bcp := newPITRTestBackup("full", api.BackupTypeFull, full)
		bcp.Status.CompletedAt = at("2026-11-03 10:05:00")
		bcp.Status.LatestRestorableTime = latest
		return bcp
	}

	incremental := newPITRTestBackup("incr", api.BackupTypeIncremental, incr)
	incremental.Status.CompletedAt = at("2026-11-03 11:05:00")

	fromIncremental := api.PerconaXtraDBClusterRestoreSpec{PXCCluster: "c1", BackupName: "incr"}
	fromSource := api.PerconaXtraDBClusterRestoreSpec{
		PXCCluster: "c1",
		BackupSource: &api.PXCBackupStatus{
			Destination: api.PXCBackupDestination(incr),
			S3:          &api.BackupStorageS3Spec{CredentialsSecret: "s3-secret"},
		},
	}

	latest := at("2026-11-03 13:00:00")

	tests := map[string]struct {
		spec    api.PerconaXtraDBClusterRestoreSpec
		pitr    *api.PITR
		base    *api.PerconaXtraDBClusterBackup
		wantErr string
	}{
		"date inside the window": {
			spec: fromIncremental,
			pitr: &api.PITR{Type: api.PITRTypeDate, Date: "2026-11-03 12:00:00"},
			base: newFull(latest),
		},
		"restoring to another cluster still finds the base": {
			spec: api.PerconaXtraDBClusterRestoreSpec{PXCCluster: "c2", BackupName: "incr"},
			pitr: &api.PITR{Type: api.PITRTypeDate, Date: "2026-11-03 12:00:00"},
			base: newFull(latest),
		},
		"date equal to the incremental's completion": {
			spec: fromIncremental,
			pitr: &api.PITR{Type: api.PITRTypeDate, Date: "2026-11-03 11:05:00"},
			base: newFull(latest),
		},
		"date before the incremental's completion": {
			spec:    fromIncremental,
			pitr:    &api.PITR{Type: api.PITRTypeDate, Date: "2026-11-03 10:30:00"},
			base:    newFull(latest),
			wantErr: "target datetime is before the completion time of the incremental backup",
		},
		"date after the base's latest restorable time": {
			spec:    fromIncremental,
			pitr:    &api.PITR{Type: api.PITRTypeDate, Date: "2026-11-03 14:00:00"},
			base:    newFull(latest),
			wantErr: "target datetime is after the latest restorable time",
		},
		"base has no latest restorable time": {
			spec:    fromIncremental,
			pitr:    &api.PITR{Type: api.PITRTypeDate, Date: "2026-11-03 12:00:00"},
			base:    newFull(nil),
			wantErr: "latest restorable time is not known",
		},
		"base object is missing": {
			spec:    fromIncremental,
			pitr:    &api.PITR{Type: api.PITRTypeDate, Date: "2026-11-03 12:00:00"},
			wantErr: "latest restorable time is not known",
		},
		"latest doesn't need the base": {
			spec: fromIncremental,
			pitr: &api.PITR{Type: "latest"},
		},
		"backupSource trusts the date": {
			spec: fromSource,
			pitr: &api.PITR{Type: api.PITRTypeDate, Date: "2026-11-03 12:00:00"},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			objs := []runtime.Object{incremental.DeepCopy()}
			if tt.base != nil {
				objs = append(objs, tt.base)
			}
			cl := buildFakeClient(objs...)

			cr := &api.PerconaXtraDBClusterRestore{
				ObjectMeta: metav1.ObjectMeta{Name: "restore", Namespace: pitrTestNamespace},
				Spec:       tt.spec,
			}
			cr.Spec.PITR = tt.pitr

			bcp, err := getBackup(t.Context(), cl, cr)
			require.NoError(t, err)

			stg := new(mockstorage.Storage)
			stg.On("SetPrefix", mock.Anything).Return()
			stg.On("GetPrefix").Return("")
			stg.On("ListObjects", mock.Anything, mock.Anything).Return([]string{"some-object"}, nil)

			restorer := &s3{&restorerOptions{
				cr:        cr,
				bcp:       bcp,
				k8sClient: cl,
				newStorageClient: func(context.Context, storage.Options) (storage.Storage, error) {
					return stg, nil
				},
			}}

			err = restorer.Validate(t.Context())
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}
