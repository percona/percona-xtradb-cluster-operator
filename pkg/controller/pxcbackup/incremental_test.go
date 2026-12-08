package pxcbackup

import (
	"context"
	"io"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	k8sErrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	api "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/features"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/naming"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/backup"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/backup/storage"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/xtrabackup"
	xbscapi "github.com/percona/percona-xtradb-cluster-operator/pkg/xtrabackup/api"
)

const (
	incrNamespace     = "pxc"
	incrClusterName   = "cluster1"
	incrStorageName   = "s3-us-west"
	incrBaseLeaf      = "cluster1-2026-11-03-10:00:00-full"
	incrBaseDest      = "s3://bucket/prefix/" + incrBaseLeaf
	incrBaseSourcePod = "cluster1-pxc-1"
)

var incrStartedAt = time.Date(2026, 11, 3, 9, 30, 0, 0, time.UTC)

// ---------------------------------------------------------------------------
// fixtures
// ---------------------------------------------------------------------------

func incrS3Storage() *api.BackupStorageSpec {
	return &api.BackupStorageSpec{
		Type: api.BackupStorageS3,
		S3:   &api.BackupStorageS3Spec{Bucket: "bucket/prefix", Region: "us-west-1"},
	}
}

func incrCluster(crVersion string, allowParallel bool) *api.PerconaXtraDBCluster {
	return &api.PerconaXtraDBCluster{
		ObjectMeta: metav1.ObjectMeta{Name: incrClusterName, Namespace: incrNamespace},
		Spec: api.PerconaXtraDBClusterSpec{
			CRVersion: crVersion,
			Backup: &api.BackupSpec{
				AllowParallel: ptr.To(allowParallel),
				Storages:      map[string]*api.BackupStorageSpec{incrStorageName: incrS3Storage()},
			},
		},
	}
}

type backupOption func(*api.PerconaXtraDBClusterBackup)

func withBackupType(backupType api.PXCBackupType) backupOption {
	return func(bcp *api.PerconaXtraDBClusterBackup) { bcp.Status.Type = backupType }
}

func withState(state api.PXCBackupState) backupOption {
	return func(bcp *api.PerconaXtraDBClusterBackup) { bcp.Status.State = state }
}

func withDestination(dest string) backupOption {
	return func(bcp *api.PerconaXtraDBClusterBackup) {
		bcp.Status.Destination = api.PXCBackupDestination(dest)
	}
}

func withBaseAnnotation(base string) backupOption {
	return func(bcp *api.PerconaXtraDBClusterBackup) {
		bcp.SetAnnotations(map[string]string{naming.AnnotationBaseBackupName: base})
	}
}

func withCompletedAt(minutes int) backupOption {
	return func(bcp *api.PerconaXtraDBClusterBackup) {
		t := metav1.NewTime(time.Date(2026, 11, 3, 10, 0, 0, 0, time.UTC).Add(time.Duration(minutes) * time.Minute))
		bcp.Status.CompletedAt = &t
	}
}

// withoutCompletedAt clears the completion time, which is the real shape of a
// backup that has not succeeded: the controller only ever records one when the
// job completes.
func withoutCompletedAt() backupOption {
	return func(bcp *api.PerconaXtraDBClusterBackup) {
		bcp.Status.CompletedAt = nil
	}
}

func withCreatedAt(minutes int) backupOption {
	return func(bcp *api.PerconaXtraDBClusterBackup) {
		bcp.CreationTimestamp = metav1.NewTime(time.Date(2026, 11, 3, 10, 0, 0, 0, time.UTC).Add(time.Duration(minutes) * time.Minute))
	}
}

func withDeletionTimestamp() backupOption {
	return func(bcp *api.PerconaXtraDBClusterBackup) {
		t := metav1.NewTime(time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC))
		bcp.SetDeletionTimestamp(&t)
		bcp.SetFinalizers([]string{naming.FinalizerDeleteBackup})
	}
}

func withStorageSpec(stg *api.BackupStorageSpec) backupOption {
	return func(bcp *api.PerconaXtraDBClusterBackup) {
		bcp.Status.StorageType = stg.Type
		bcp.Status.S3 = stg.S3
		bcp.Status.Azure = stg.Azure
	}
}

// withSourcePod records the pod a backup was taken from, as the reconciler does
// once the backup Job is built.
func withSourcePod(pod string) backupOption {
	return func(bcp *api.PerconaXtraDBClusterBackup) { bcp.Status.SourcePod = pod }
}

// withSpecSourcePod pins a backup to a pod the way a user does, via the spec.
func withSpecSourcePod(pod string) backupOption {
	return func(bcp *api.PerconaXtraDBClusterBackup) { bcp.Spec.SourcePod = pod }
}

func withExplicitBase(name string) backupOption {
	return func(bcp *api.PerconaXtraDBClusterBackup) {
		bcp.Spec.IncrementalBaseBackupName = ptr.To(name)
	}
}

func incrBackup(name string, opts ...backupOption) *api.PerconaXtraDBClusterBackup {
	bcp := &api.PerconaXtraDBClusterBackup{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         incrNamespace,
			CreationTimestamp: metav1.NewTime(time.Date(2026, 11, 3, 9, 0, 0, 0, time.UTC)),
		},
		Spec: api.PXCBackupSpec{
			PXCCluster:  incrClusterName,
			StorageName: incrStorageName,
		},
	}
	// Every backup that has got as far as having a destination also has its
	// storage recorded: prepareStatus writes the two together.
	withStorageSpec(incrS3Storage())(bcp)
	for _, opt := range opts {
		opt(bcp)
	}
	return bcp
}

// fullBackup builds a succeeded full backup that an incremental can chain onto.
//
// It records a source pod because a base without one cannot be chained onto at
// all: an incremental has to run on the same node as its base, so the
// reconciler refuses a base whose node it cannot determine.
func fullBackup(name, dest string, completedAt int, opts ...backupOption) *api.PerconaXtraDBClusterBackup {
	base := []backupOption{
		withBackupType(api.BackupTypeFull),
		withState(api.BackupSucceeded),
		withDestination(dest),
		withStorageSpec(incrS3Storage()),
		withCompletedAt(completedAt),
		withSourcePod(incrBaseSourcePod),
	}
	return incrBackup(name, append(base, opts...)...)
}

// incrementalBackup builds an incremental backup already chained to incrBaseLeaf.
func incrementalBackup(name string, state api.PXCBackupState, completedAt int, opts ...backupOption) *api.PerconaXtraDBClusterBackup {
	base := []backupOption{
		withBackupType(api.BackupTypeIncremental),
		withState(state),
		withBaseAnnotation(incrBaseLeaf),
		withDestination(incrBaseDest + ".incr/cluster1-2026-11-03-1" + string(rune('0'+completedAt%10)) + ":00:00-incr"),
		withStorageSpec(incrS3Storage()),
		withCompletedAt(completedAt),
	}
	return incrBackup(name, append(base, opts...)...)
}

// stubSidecar stands in for the xtrabackup sidecar on a PXC node. toLSN is what
// GetBackupInfo answers with; err is what it fails with instead.
type stubSidecar struct {
	toLSN string
	// backupUUID and nodeUUID are the server_uuid of the node the backup was
	// taken from and that of the node answering. The sidecar only reports them;
	// the operator decides what a mismatch means.
	backupUUID string
	nodeUUID   string
	err        error
	// seen records the destinations it was asked about.
	seen []string
}

func (s *stubSidecar) GetBackupInfo(_ context.Context, in *xbscapi.GetBackupInfoRequest, _ ...grpc.CallOption) (*xbscapi.BackupInfo, error) {
	s.seen = append(s.seen, in.GetBackupConfig().GetDestination())
	if s.err != nil {
		return nil, s.err
	}
	return &xbscapi.BackupInfo{
		ToLsn:            s.toLSN,
		BackupServerUuid: s.backupUUID,
		NodeServerUuid:   s.nodeUUID,
	}, nil
}

func stubSidecarFunc(stub *stubSidecar) xtrabackup.NewClientFunc {
	return func(_ context.Context, _ string) (xtrabackup.Client, func() error, error) {
		return stub, func() error { return nil }, nil
	}
}

// incrReconciler builds a reconciler over a fake client that carries the
// cluster-name field index every chain helper lists through, mirroring the
// manager-side registration in pkg/controller/pxc/controller.go.
func incrReconciler(t *testing.T, objs ...client.Object) *ReconcilePerconaXtraDBClusterBackup {
	t.Helper()

	scheme := runtime.NewScheme()
	require.NoError(t, api.SchemeBuilder.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, batchv1.AddToScheme(scheme))

	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objs...).
		WithStatusSubresource(&api.PerconaXtraDBClusterBackup{}).
		WithIndex(&api.PerconaXtraDBClusterBackup{}, backup.PXCClusterBackupField, func(obj client.Object) []string {
			bcp, ok := obj.(*api.PerconaXtraDBClusterBackup)
			if !ok {
				return nil
			}
			return []string{bcp.Spec.PXCCluster}
		}).
		Build()

	return &ReconcilePerconaXtraDBClusterBackup{client: cl, scheme: scheme}
}

func contextWithSidecarGate(t *testing.T, enabled bool) context.Context {
	t.Helper()

	gate := features.NewGate()
	if enabled {
		require.NoError(t, gate.Set(string(features.XtrabackupSidecar)+"=true"))
	}
	return features.NewContextWithGate(context.Background(), gate)
}

// ---------------------------------------------------------------------------
// validation gates
// ---------------------------------------------------------------------------

func TestValidateIncrementalBackup(t *testing.T) {
	pvcStorage := &api.BackupStorageSpec{
		Type:   api.BackupStorageFilesystem,
		Volume: &api.VolumeSpec{PersistentVolumeClaim: &corev1.PersistentVolumeClaimSpec{}},
	}
	gcsStorage := &api.BackupStorageSpec{Type: api.BackupStorageType("gcs")}
	azureStorage := &api.BackupStorageSpec{
		Type:  api.BackupStorageAzure,
		Azure: &api.BackupStorageAzureSpec{ContainerPath: "container/prefix"},
	}

	tests := map[string]struct {
		backupType    api.PXCBackupType
		crVersion     string
		sidecarGate   bool
		storage       *api.BackupStorageSpec
		allowParallel bool
		expectedErr   string
	}{
		"incremental backup with everything in place": {
			backupType:  api.BackupTypeIncremental,
			sidecarGate: true,
			storage:     incrS3Storage(),
		},
		"incremental backup on azure storage": {
			backupType:  api.BackupTypeIncremental,
			sidecarGate: true,
			storage:     azureStorage,
		},
		"incremental backup with the sidecar gate off": {
			backupType:  api.BackupTypeIncremental,
			sidecarGate: false,
			storage:     incrS3Storage(),
			expectedErr: "require the 'XtrabackupSidecar' feature gate",
		},
		"incremental backup on pvc storage": {
			backupType:  api.BackupTypeIncremental,
			sidecarGate: true,
			storage:     pvcStorage,
			expectedErr: `not supported on storage "s3-us-west" of type "filesystem"`,
		},
		"incremental backup on gcs storage": {
			backupType:  api.BackupTypeIncremental,
			sidecarGate: true,
			storage:     gcsStorage,
			expectedErr: `of type "gcs"`,
		},
		"incremental backup with allowParallel": {
			backupType:    api.BackupTypeIncremental,
			sidecarGate:   true,
			storage:       incrS3Storage(),
			allowParallel: true,
		},
		"incremental backup on a cluster below 1.21.0": {
			backupType:  api.BackupTypeIncremental,
			crVersion:   "1.20.0",
			sidecarGate: true,
			storage:     incrS3Storage(),
			expectedErr: "require crVersion 1.21.0 or newer",
		},
		"full backup with the sidecar gate off": {
			backupType:  api.BackupTypeFull,
			sidecarGate: false,
			storage:     incrS3Storage(),
		},
		"full backup on pvc storage": {
			backupType:  api.BackupTypeFull,
			sidecarGate: true,
			storage:     pvcStorage,
		},
		"full backup on gcs storage": {
			backupType:  api.BackupTypeFull,
			sidecarGate: true,
			storage:     gcsStorage,
		},
		"full backup with allowParallel": {
			backupType:    api.BackupTypeFull,
			sidecarGate:   true,
			storage:       incrS3Storage(),
			allowParallel: true,
		},
		"backup with an empty status type is a full backup": {
			backupType:    "",
			sidecarGate:   false,
			storage:       pvcStorage,
			allowParallel: true,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			crVersion := tt.crVersion
			if crVersion == "" {
				crVersion = "1.21.0"
			}

			ctx := contextWithSidecarGate(t, tt.sidecarGate)
			cr := incrBackup("backup1", withBackupType(tt.backupType))

			err := validateIncrementalBackup(ctx, cr, incrCluster(crVersion, tt.allowParallel), tt.storage)
			if tt.expectedErr == "" {
				require.NoError(t, err)
				return
			}

			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.expectedErr)
		})
	}
}

func TestBackupNeedsLease(t *testing.T) {
	tests := map[string]struct {
		backupType    api.PXCBackupType
		allowParallel bool
		want          bool
	}{
		"full backup, parallel disallowed": {
			backupType: api.BackupTypeFull,
			want:       true,
		},
		"full backup, parallel allowed": {
			backupType:    api.BackupTypeFull,
			allowParallel: true,
			want:          false,
		},
		"incremental backup, parallel disallowed": {
			backupType: api.BackupTypeIncremental,
			want:       true,
		},
		"incremental backup ignores allowParallel": {
			backupType:    api.BackupTypeIncremental,
			allowParallel: true,
			want:          true,
		},
		"a legacy backup with no recorded type counts as full": {
			backupType:    "",
			allowParallel: true,
			want:          false,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cr := incrBackup("backup1", withBackupType(tt.backupType))

			assert.Equal(t, tt.want, backupNeedsLease(cr, incrCluster("1.21.0", tt.allowParallel)))
		})
	}
}

// TestBackupLeaseHolderStale covers when the cluster's backup lock may be taken
// away from whoever currently holds it.
func TestBackupLeaseHolderStale(t *testing.T) {
	const holderUID = "11111111-1111-1111-1111-111111111111"

	tests := map[string]struct {
		holderState    api.PXCBackupState
		holderDeleting bool
		holderMissing  bool
		// identityOverride replaces the identity asked about; nil asks about
		// the holder backup itself.
		identityOverride *string
		want             bool
	}{
		"a running holder keeps the lease": {
			holderState: api.BackupRunning,
			want:        false,
		},
		"a starting holder keeps the lease": {
			holderState: api.BackupStarting,
			want:        false,
		},
		"a suspended holder keeps the lease": {
			holderState: api.BackupSuspended,
			want:        false,
		},
		"a succeeded holder is stale": {
			holderState: api.BackupSucceeded,
			want:        true,
		},
		"a failed holder is stale": {
			holderState: api.BackupFailed,
			want:        true,
		},
		"a holder being deleted is stale": {
			holderState:    api.BackupRunning,
			holderDeleting: true,
			want:           true,
		},
		"a holder that no longer exists is stale": {
			holderState:   api.BackupRunning,
			holderMissing: true,
			want:          true,
		},
		"an empty holder identity is stale": {
			holderState:      api.BackupRunning,
			identityOverride: ptr.To(""),
			want:             true,
		},
		// A backup recreated under an old name gets a fresh UID, so an
		// identity carrying the old one names an object that is gone.
		"an identity naming a different UID is stale": {
			holderState:      api.BackupRunning,
			identityOverride: ptr.To("holder-99999999-9999-9999-9999-999999999999"),
			want:             true,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			opts := []backupOption{withState(tt.holderState)}
			if tt.holderDeleting {
				opts = append(opts, withDeletionTimestamp())
			}
			bcp := incrBackup("holder", opts...)
			bcp.UID = holderUID

			var objs []client.Object
			if !tt.holderMissing {
				objs = append(objs, bcp)
			}
			r := incrReconciler(t, objs...)

			identity := naming.BackupHolderId(bcp)
			if tt.identityOverride != nil {
				identity = *tt.identityOverride
			}

			stale, err := r.backupLeaseHolderStale(incrNamespace)(t.Context(), identity)
			require.NoError(t, err)
			assert.Equal(t, tt.want, stale)
		})
	}
}

func TestEnsureFinalizers(t *testing.T) {
	tests := map[string]struct {
		backupType    api.PXCBackupType
		allowParallel bool
		want          []string
	}{
		"full backup, parallel disallowed": {
			backupType: api.BackupTypeFull,
			want:       []string{naming.FinalizerReleaseLock},
		},
		"full backup, parallel allowed": {
			backupType:    api.BackupTypeFull,
			allowParallel: true,
		},
		"incremental backup, parallel allowed": {
			backupType:    api.BackupTypeIncremental,
			allowParallel: true,
			want:          []string{naming.FinalizerDeleteBackup, naming.FinalizerReleaseLock},
		},
		"incremental backup, parallel disallowed": {
			backupType: api.BackupTypeIncremental,
			want:       []string{naming.FinalizerReleaseLock, naming.FinalizerDeleteBackup},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cr := incrBackup("backup1", withBackupType(tt.backupType))
			cluster := incrCluster("1.21.0", tt.allowParallel)
			r := incrReconciler(t, cr, cluster)

			require.NoError(t, r.ensureFinalizers(t.Context(), cluster, cr))
			assert.ElementsMatch(t, tt.want, cr.GetFinalizers())

			// read back from API and ensure same finalizers
			stored := new(api.PerconaXtraDBClusterBackup)
			require.NoError(t, r.client.Get(t.Context(), client.ObjectKeyFromObject(cr), stored))
			assert.ElementsMatch(t, cr.GetFinalizers(), stored.GetFinalizers())
		})
	}
}

// TestEnsureFinalizersIsIdempotent checks a second pass neither duplicates a
// finalizer nor issues a write, since it runs on every reconcile.
func TestEnsureFinalizersIsIdempotent(t *testing.T) {
	cr := incrBackup("backup1", withBackupType(api.BackupTypeIncremental))
	cluster := incrCluster("1.21.0", true)
	r := incrReconciler(t, cr, cluster)

	require.NoError(t, r.ensureFinalizers(t.Context(), cluster, cr))
	first := append([]string(nil), cr.GetFinalizers()...)

	before := new(api.PerconaXtraDBClusterBackup)
	require.NoError(t, r.client.Get(t.Context(), client.ObjectKeyFromObject(cr), before))

	require.NoError(t, r.ensureFinalizers(t.Context(), cluster, cr))
	assert.Equal(t, first, cr.GetFinalizers())

	after := new(api.PerconaXtraDBClusterBackup)
	require.NoError(t, r.client.Get(t.Context(), client.ObjectKeyFromObject(cr), after))
	assert.Equal(t, before.GetResourceVersion(), after.GetResourceVersion(),
		"a pass that changes nothing must not write")
}

func TestSetIncrementalBase(t *testing.T) {
	newerBase := "s3://bucket/prefix/cluster1-2026-11-03-11:00:00-full"

	tests := map[string]struct {
		cr           *api.PerconaXtraDBClusterBackup
		existing     []client.Object
		expectedBase string
		// expectedPin is the node the backup must end up tied to; empty skips
		// the check.
		expectedPin string
		expectedErr string
	}{
		"resolves the newest succeeded full backup in the storage": {
			cr: incrBackup("incr-1", withBackupType(api.BackupTypeIncremental)),
			existing: []client.Object{
				fullBackup("full-old", "s3://bucket/prefix/cluster1-2026-11-03-08:00:00-full", 1),
				fullBackup("full-new", incrBaseDest, 2),
			},
			expectedBase: incrBaseLeaf,
		},
		"honors an explicitly named base": {
			cr: incrBackup("incr-1", withBackupType(api.BackupTypeIncremental), withExplicitBase("full-old")),
			existing: []client.Object{
				fullBackup("full-old", incrBaseDest, 1),
				fullBackup("full-new", newerBase, 2),
			},
			expectedBase: incrBaseLeaf,
		},
		"never recomputes an annotation that is already set": {
			cr: incrBackup("incr-1",
				withBackupType(api.BackupTypeIncremental),
				withBaseAnnotation(incrBaseLeaf),
			),
			existing: []client.Object{
				fullBackup("full-base", incrBaseDest, 1),
				fullBackup("full-new", newerBase, 5, withSourcePod("cluster1-pxc-2")),
			},
			expectedBase: incrBaseLeaf,
			expectedPin:  incrBaseSourcePod,
		},
		"full backups are left alone": {
			cr: incrBackup("full-1", withBackupType(api.BackupTypeFull)),
			existing: []client.Object{
				fullBackup("full-new", incrBaseDest, 2),
			},
			expectedBase: "",
		},
		"fails when the cluster has no full backup": {
			cr:          incrBackup("incr-1", withBackupType(api.BackupTypeIncremental)),
			expectedErr: "no full backup found in storage",
		},
		"fails when the only full backup did not succeed": {
			cr: incrBackup("incr-1", withBackupType(api.BackupTypeIncremental)),
			existing: []client.Object{
				incrBackup("full-running",
					withBackupType(api.BackupTypeFull),
					withState(api.BackupRunning),
					withDestination(incrBaseDest),
					withStorageSpec(incrS3Storage()),
				),
			},
			expectedErr: "no full backup found in storage",
		},
		"fails when the named base is itself an incremental backup": {
			cr: incrBackup("incr-2", withBackupType(api.BackupTypeIncremental), withExplicitBase("incr-1")),
			existing: []client.Object{
				incrementalBackup("incr-1", api.BackupSucceeded, 2),
			},
			expectedErr: "only a full backup can be the base of a chain",
		},
		"fails when the base is in a different storage": {
			cr: incrBackup("incr-1", withBackupType(api.BackupTypeIncremental), withExplicitBase("full-elsewhere")),
			existing: []client.Object{
				incrBackup("full-elsewhere",
					withBackupType(api.BackupTypeFull),
					withState(api.BackupSucceeded),
					withDestination("s3://other-bucket/cluster1-2026-11-03-10:00:00-full"),
					withStorageSpec(&api.BackupStorageSpec{
						Type: api.BackupStorageS3,
						S3:   &api.BackupStorageS3Spec{Bucket: "other-bucket"},
					}),
					withCompletedAt(1),
				),
			},
			expectedErr: "which is not the storage of incremental backup",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			objs := append([]client.Object{tt.cr}, tt.existing...)
			r := incrReconciler(t, objs...)

			err := r.setIncrementalBase(t.Context(), tt.cr, incrCluster("1.21.0", false), incrS3Storage())
			if tt.expectedErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectedErr)
				return
			}
			require.NoError(t, err)

			// The in-memory CR must carry the annotation: the destination is
			// derived from it a few lines later in the same reconcile.
			assert.Equal(t, tt.expectedBase, tt.cr.GetAnnotations()[naming.AnnotationBaseBackupName])

			persisted := new(api.PerconaXtraDBClusterBackup)
			require.NoError(t, r.client.Get(t.Context(), client.ObjectKeyFromObject(tt.cr), persisted))
			assert.Equal(t, tt.expectedBase, persisted.GetAnnotations()[naming.AnnotationBaseBackupName])

			if tt.expectedPin != "" {
				assert.Equal(t, tt.expectedPin, tt.cr.Spec.SourcePod,
					"the node the backup is tied to must come from the base the annotation names")
			}
		})
	}
}

func TestSetIncrementalBaseAnnotationPinsSourcePod(t *testing.T) {
	tests := map[string]struct {
		incremental *api.PerconaXtraDBClusterBackup
		base        *api.PerconaXtraDBClusterBackup
		wantPin     string
		wantErr     string
	}{
		"incremental inherits the pod its base was taken from": {
			incremental: incrBackup("incr-1", withBackupType(api.BackupTypeIncremental)),
			base:        fullBackup("full-1", incrBaseDest, 1),
			wantPin:     incrBaseSourcePod,
		},
		"a base whose pod was never recorded cannot be chained onto": {
			incremental: incrBackup("incr-1", withBackupType(api.BackupTypeIncremental)),
			base:        fullBackup("full-1", incrBaseDest, 1, withSourcePod("")),
			wantErr:     "source cannot be known",
		},
		"an explicit pin is overridden by the pod the base was taken from": {
			incremental: incrBackup("incr-1",
				withBackupType(api.BackupTypeIncremental),
				withSpecSourcePod("cluster1-pxc-2"),
			),
			base:    fullBackup("full-1", incrBaseDest, 1),
			wantPin: incrBaseSourcePod,
		},
		"an explicit pin is honored when the base has no recorded pod": {
			incremental: incrBackup("incr-1",
				withBackupType(api.BackupTypeIncremental),
				withSpecSourcePod("cluster1-pxc-2"),
			),
			base:    fullBackup("full-1", incrBaseDest, 1, withSourcePod("")),
			wantPin: "cluster1-pxc-2",
		},
		"a full backup is never pinned to anything": {
			incremental: incrBackup("full-2", withBackupType(api.BackupTypeFull)),
			base:        fullBackup("full-1", incrBaseDest, 1),
			wantPin:     "",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			r := incrReconciler(t, tt.incremental, tt.base)

			err := r.setIncrementalBase(t.Context(), tt.incremental, incrCluster("1.21.0", false), incrS3Storage())

			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				// A backup that cannot be pinned must not be left half-resolved.
				assert.NotContains(t, tt.incremental.GetAnnotations(), naming.AnnotationBaseBackupName)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.wantPin, tt.incremental.Spec.SourcePod,
				"the pod the backup Job will be sent to")
		})
	}
}

func TestSourcePodReachesTheBackupJob(t *testing.T) {
	tests := map[string]struct {
		specSourcePod string
		wantPod       string
	}{
		"pinned to the base's pod":    {specSourcePod: incrBaseSourcePod, wantPod: incrBaseSourcePod},
		"pinned to a user-chosen pod": {specSourcePod: "cluster1-pxc-2", wantPod: "cluster1-pxc-2"},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cr := incrBackup("incr-1",
				withBackupType(api.BackupTypeIncremental),
				withSpecSourcePod(tt.specSourcePod),
			)
			cluster := incrCluster("1.21.0", false)

			node, err := backup.GetNodeForBackup(t.Context(), incrReconciler(t, cr).client, cluster, cr)
			require.NoError(t, err)

			assert.Equal(t, tt.wantPod, node.Pod)
			// The host is the pod's FQDN, so a chain cannot silently drift to
			// another node even when a proxy would have offered one.
			assert.Contains(t, node.FQDN, tt.wantPod)
		})
	}
}

// ---------------------------------------------------------------------------
// destination
// ---------------------------------------------------------------------------

func TestSetBackupDestination(t *testing.T) {
	azureStorage := &api.BackupStorageSpec{
		Type:  api.BackupStorageAzure,
		Azure: &api.BackupStorageAzureSpec{ContainerPath: "container/prefix"},
	}

	tests := map[string]struct {
		cr          *api.PerconaXtraDBClusterBackup
		storage     *api.BackupStorageSpec
		expected    string
		expectedErr string
	}{
		"full backup on s3 keeps the legacy layout": {
			cr:       incrBackup("full-1", withBackupType(api.BackupTypeFull)),
			storage:  incrS3Storage(),
			expected: "s3://bucket/prefix/cluster1-2026-11-03-09:30:00-full",
		},
		"backup with an empty status type is a full backup": {
			cr:       incrBackup("full-1"),
			storage:  incrS3Storage(),
			expected: "s3://bucket/prefix/cluster1-2026-11-03-09:30:00-full",
		},
		"full backup on azure keeps the legacy layout": {
			cr:       incrBackup("full-1", withBackupType(api.BackupTypeFull)),
			storage:  azureStorage,
			expected: "azure://container/prefix/cluster1-2026-11-03-09:30:00-full",
		},
		"incremental backup nests under the chain directory of its base": {
			cr: incrBackup("incr-1",
				withBackupType(api.BackupTypeIncremental),
				withBaseAnnotation(incrBaseLeaf),
			),
			storage:  incrS3Storage(),
			expected: "s3://bucket/prefix/" + incrBaseLeaf + ".incr/cluster1-2026-11-03-09:30:00-incr",
		},
		"incremental backup on azure nests under the chain directory too": {
			cr: incrBackup("incr-1",
				withBackupType(api.BackupTypeIncremental),
				withBaseAnnotation(incrBaseLeaf),
			),
			storage:  azureStorage,
			expected: "azure://container/prefix/" + incrBaseLeaf + ".incr/cluster1-2026-11-03-09:30:00-incr",
		},
		"incremental backup without a resolved base is a programming error": {
			cr:          incrBackup("incr-1", withBackupType(api.BackupTypeIncremental)),
			storage:     incrS3Storage(),
			expectedErr: "has no percona.com/base-backup-name annotation",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			err := setBackupDestination(tt.cr, tt.storage, nil, incrStartedAt)
			if tt.expectedErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectedErr)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.expected, tt.cr.Status.Destination.String())
		})
	}
}

// TestBackupDestinationIsComputedOnce covers the guard in createBackupJob: the
// destination carries a timestamp and, for an incremental backup, the base
// annotation, so recomputing it would point status at a path the running Job is
// not writing to.
func TestBackupDestinationIsComputedOnce(t *testing.T) {
	tests := map[string]struct {
		cr       *api.PerconaXtraDBClusterBackup
		expected string
	}{
		"full backup": {
			cr: incrBackup("full-1",
				withBackupType(api.BackupTypeFull),
				withDestination("s3://bucket/prefix/cluster1-2026-11-03-08:59:59-full"),
			),
			expected: "s3://bucket/prefix/cluster1-2026-11-03-08:59:59-full",
		},
		"incremental backup": {
			cr: incrBackup("incr-1",
				withBackupType(api.BackupTypeIncremental),
				withBaseAnnotation(incrBaseLeaf),
				withDestination(incrBaseDest+".incr/cluster1-2026-11-03-08:59:59-incr"),
			),
			expected: incrBaseDest + ".incr/cluster1-2026-11-03-08:59:59-incr",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			// This is the guard createBackupJob applies; a second pass must not
			// reach setBackupDestination at all.
			if tt.cr.Status.Destination == "" {
				require.NoError(t, setBackupDestination(tt.cr, incrS3Storage(), nil, incrStartedAt))
			}

			assert.Equal(t, tt.expected, tt.cr.Status.Destination.String())
		})
	}
}

// ---------------------------------------------------------------------------
// predecessor selection
// ---------------------------------------------------------------------------

const (
	defaultStubLSN = "27660845"
	// defaultStubUUID is the server_uuid both sides report when nothing has
	// been rebuilt, so the usual case compares two real values rather than
	// passing on two empty ones.
	defaultStubUUID = "3f7a1c2e-9b4d-11ef-8a1b-0242ac110002"
)

func TestIncrementalStartLSN(t *testing.T) {
	incrDest := func(hour int) string {
		return incrBaseDest + ".incr/cluster1-2026-11-03-1" + string(rune('0'+hour%10)) + ":00:00-incr"
	}

	tests := map[string]struct {
		cr    *api.PerconaXtraDBClusterBackup
		chain []client.Object
		// sidecar overrides the stub; nil means one that answers normally.
		sidecar         *stubSidecar
		expectTransient bool
		// expected is the predecessor the sidecar should be asked about;
		// empty means no predecessor, so no LSN and no call at all.
		expected    string
		expectedErr string
	}{
		"full backup has no predecessor": {
			cr:       incrBackup("full-1", withBackupType(api.BackupTypeFull), withDestination(incrBaseDest)),
			expected: "",
		},
		"first incremental in a chain starts from the base": {
			cr: incrBackup("incr-1",
				withBackupType(api.BackupTypeIncremental),
				withBaseAnnotation(incrBaseLeaf),
				withDestination(incrDest(1)),
				withState(api.BackupStarting),
			),
			expected: "prefix/" + incrBaseLeaf,
		},
		"later incremental starts from the newest succeeded member of the chain": {
			cr: incrBackup("incr-3",
				withBackupType(api.BackupTypeIncremental),
				withBaseAnnotation(incrBaseLeaf),
				withDestination(incrDest(3)),
				withState(api.BackupStarting),
			),
			chain: []client.Object{
				incrementalBackup("incr-1", api.BackupSucceeded, 1),
				incrementalBackup("incr-2", api.BackupSucceeded, 2),
			},
			expected: "prefix/" + incrBaseLeaf + ".incr/cluster1-2026-11-03-12:00:00-incr",
		},
		"a failed tail is refused rather than skipped": {
			cr: incrBackup("incr-3",
				withBackupType(api.BackupTypeIncremental),
				withBaseAnnotation(incrBaseLeaf),
				withDestination(incrDest(3)),
				withState(api.BackupStarting),
			),
			chain: []client.Object{
				incrementalBackup("incr-1", api.BackupSucceeded, 1),
				incrementalBackup("incr-2", api.BackupFailed, 2),
			},
			expectedErr: "is not succeeded, so this chain cannot be extended",
		},
		"a chain whose newest member is being deleted is refused": {
			cr: incrBackup("incr-3",
				withBackupType(api.BackupTypeIncremental),
				withBaseAnnotation(incrBaseLeaf),
				withDestination(incrDest(3)),
				withState(api.BackupStarting),
			),
			chain: []client.Object{
				incrementalBackup("incr-1", api.BackupSucceeded, 1),
				incrementalBackup("incr-2", api.BackupSucceeded, 2, withDeletionTimestamp()),
			},
			expectedErr: "is being deleted",
		},
		//
		"a chain of only failed incrementals is refused too": {
			cr: incrBackup("incr-2",
				withBackupType(api.BackupTypeIncremental),
				withBaseAnnotation(incrBaseLeaf),
				withDestination(incrDest(2)),
				withState(api.BackupStarting),
			),
			chain: []client.Object{
				incrementalBackup("incr-1", api.BackupFailed, 1),
			},
			expectedErr: "is not succeeded, so this chain cannot be extended",
		},
		"incrementals of another chain are not considered": {
			cr: incrBackup("incr-1",
				withBackupType(api.BackupTypeIncremental),
				withBaseAnnotation(incrBaseLeaf),
				withDestination(incrDest(1)),
				withState(api.BackupStarting),
			),
			chain: []client.Object{
				incrBackup("other-incr",
					withBackupType(api.BackupTypeIncremental),
					withState(api.BackupSucceeded),
					withBaseAnnotation("cluster1-2026-11-02-10:00:00-full"),
					withDestination("s3://bucket/prefix/cluster1-2026-11-02-10:00:00-full.incr/cluster1-2026-11-02-11:00:00-incr"),
					withCompletedAt(9),
				),
			},
			expected: "prefix/" + incrBaseLeaf,
		},
		// The sidecar's own refusals - a missing or unreadable file - arrive as
		// Unknown and are real answers: the backup fails on them.
		"a refusal from the sidecar fails the backup": {
			cr: incrBackup("incr-1",
				withBackupType(api.BackupTypeIncremental),
				withBaseAnnotation(incrBaseLeaf),
				withDestination(incrDest(1)),
				withState(api.BackupStarting),
			),
			sidecar:     &stubSidecar{err: status.Error(codes.Unknown, "read backup-my.cnf: no such object")},
			expectedErr: "read backup-my.cnf",
		},
		// Not reaching the sidecar says nothing about the chain, and failing
		// here would close it. The starting deadline still bounds the retries.
		"an unreachable sidecar is retried, not failed": {
			cr: incrBackup("incr-1",
				withBackupType(api.BackupTypeIncremental),
				withBaseAnnotation(incrBaseLeaf),
				withDestination(incrDest(1)),
				withState(api.BackupStarting),
			),
			sidecar:         &stubSidecar{err: status.Error(codes.Unavailable, "connection refused")},
			expectTransient: true,
			expectedErr:     "could not be reached",
		},
		"a sidecar that times out is retried too": {
			cr: incrBackup("incr-1",
				withBackupType(api.BackupTypeIncremental),
				withBaseAnnotation(incrBaseLeaf),
				withDestination(incrDest(1)),
				withState(api.BackupStarting),
			),
			sidecar:         &stubSidecar{err: status.Error(codes.DeadlineExceeded, "context deadline exceeded")},
			expectTransient: true,
			expectedErr:     "could not be reached",
		},
		// The node was rebuilt by an SST since the predecessor was taken, so its
		// LSNs describe data this node no longer holds. Extending the chain
		// would produce a delta that cannot be prepared.
		"a predecessor taken before an SST fails the backup": {
			cr: incrBackup("incr-1",
				withBackupType(api.BackupTypeIncremental),
				withBaseAnnotation(incrBaseLeaf),
				withDestination(incrDest(1)),
				withState(api.BackupStarting),
			),
			sidecar: &stubSidecar{
				toLSN:      defaultStubLSN,
				backupUUID: defaultStubUUID,
				nodeUUID:   "9c2b4d6f-1a3e-11f0-b7c5-0242ac110003",
			},
			expectedErr: "has been replaced since",
		},
		// A sidecar from an older release reports neither uuid. The check then
		// compares two empty values and passes, leaving such a cluster as it
		// behaved before the check existed.
		"a sidecar that reports no server_uuids is not second-guessed": {
			cr: incrBackup("incr-1",
				withBackupType(api.BackupTypeIncremental),
				withBaseAnnotation(incrBaseLeaf),
				withDestination(incrDest(1)),
				withState(api.BackupStarting),
			),
			sidecar:  &stubSidecar{toLSN: defaultStubLSN},
			expected: "prefix/" + incrBaseLeaf,
		},
		// An answer, but not a usable one: better to say so than hand
		// xtrabackup an empty --incremental-lsn.
		"an empty to_lsn fails the backup": {
			cr: incrBackup("incr-1",
				withBackupType(api.BackupTypeIncremental),
				withBaseAnnotation(incrBaseLeaf),
				withDestination(incrDest(1)),
				withState(api.BackupStarting),
			),
			sidecar:     &stubSidecar{toLSN: ""},
			expectedErr: "reported an empty to_lsn",
		},
		"an incremental without a destination cannot be placed": {
			cr: incrBackup("incr-1",
				withBackupType(api.BackupTypeIncremental),
				withBaseAnnotation(incrBaseLeaf),
			),
			expectedErr: "has no destination recorded",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cluster := incrCluster("1.21.0", true)

			// The base always exists in practice: setIncrementalBase resolved
			// it before writing the annotation these backups carry.
			objs := []client.Object{tt.cr, cluster, fullBackup("base-full", incrBaseDest, 0)}
			objs = append(objs, tt.chain...)

			// prepareStatus pins the source node before the job is built, so by
			// the time this runs there is always one.
			if tt.cr.GetType() == api.BackupTypeIncremental && tt.cr.Status.SourcePod == "" {
				withSourcePod(incrBaseSourcePod)(tt.cr)
			}

			r := incrReconciler(t, objs...)

			sidecar := tt.sidecar
			if sidecar == nil {
				sidecar = &stubSidecar{
					toLSN:      defaultStubLSN,
					backupUUID: defaultStubUUID,
					nodeUUID:   defaultStubUUID,
				}
			}
			r.newXtrabackupClientFunc = stubSidecarFunc(sidecar)

			lsn, err := r.incrementalStartLSN(t.Context(), tt.cr, cluster)
			if tt.expectedErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectedErr)
				if tt.expectTransient {
					assert.ErrorIs(t, err, errTransient,
						"an unreachable sidecar must not fail the backup, since a failed member closes the chain")
				} else {
					assert.NotErrorIs(t, err, errTransient)
				}
				return
			}

			require.NoError(t, err)

			if tt.expected == "" {
				// A full backup continues nothing, so the sidecar is not asked.
				assert.Empty(t, lsn)
				assert.Empty(t, sidecar.seen)
				return
			}

			assert.Equal(t, defaultStubLSN, lsn)

			// The LSN must come from the backup being continued, not from some
			// other member of the chain.
			assert.Equal(t, []string{tt.expected}, sidecar.seen)
		})
	}
}

// ---------------------------------------------------------------------------
// chain-safe deletion
// ---------------------------------------------------------------------------

func TestCanDeleteIncrementalBackup(t *testing.T) {
	tests := map[string]struct {
		target      string
		chain       []client.Object
		expected    bool
		expectedErr string
	}{
		"a full backup is always deletable": {
			target: "full-1",
			chain: []client.Object{
				fullBackup("full-1", incrBaseDest, 1),
				incrementalBackup("incr-1", api.BackupSucceeded, 2),
			},
			expected: true,
		},
		"the tail of a chain is deletable": {
			target: "incr-3",
			chain: []client.Object{
				incrementalBackup("incr-1", api.BackupSucceeded, 1),
				incrementalBackup("incr-2", api.BackupSucceeded, 2),
				incrementalBackup("incr-3", api.BackupSucceeded, 3),
			},
			expected: true,
		},
		"a middle member of a chain is refused": {
			target: "incr-2",
			chain: []client.Object{
				incrementalBackup("incr-1", api.BackupSucceeded, 1),
				incrementalBackup("incr-2", api.BackupSucceeded, 2),
				incrementalBackup("incr-3", api.BackupSucceeded, 3),
			},
			expected: false,
		},
		"an unfinished tail still blocks the member underneath it": {
			target: "incr-1",
			chain: []client.Object{
				incrementalBackup("incr-1", api.BackupSucceeded, 1),
				incrementalBackup("incr-2", api.BackupRunning, 2, withoutCompletedAt(), withCreatedAt(2)),
			},
			expected: false,
		},
		// The running backup was asked for before the one underneath it
		// finished, which is what happens whenever a second backup waits on the
		// backup lease. Judged by creation time it looks like the older of the
		// two, and the member it is about to be built on looks like the tail.
		"a backup waiting on the lease blocks the member it will be built on": {
			target: "incr-1",
			chain: []client.Object{
				incrementalBackup("incr-1", api.BackupSucceeded, 50, withCreatedAt(10)),
				incrementalBackup("incr-2", api.BackupRunning, 0, withoutCompletedAt(), withCreatedAt(20)),
			},
			expected: false,
		},
		"a backup still waiting on the lease blocks it too": {
			target: "incr-1",
			chain: []client.Object{
				incrementalBackup("incr-1", api.BackupSucceeded, 50, withCreatedAt(10)),
				incrementalBackup("incr-2", api.BackupNew, 0, withoutCompletedAt(), withCreatedAt(20)),
			},
			expected: false,
		},
		// A failed backup is terminal: it will never be appended to the chain,
		// nothing reads an LSN from it, and restore skips it for want of a
		// completion marker. Letting it block would strand the real tail, since
		// nothing reaps failed backups on its own.
		"a failed member does not block the tail": {
			target: "incr-1",
			chain: []client.Object{
				incrementalBackup("incr-1", api.BackupSucceeded, 1),
				incrementalBackup("incr-2", api.BackupFailed, 0, withoutCompletedAt(), withCreatedAt(2)),
			},
			expected: true,
		},
		"a failed backup is itself deletable, wherever it sits": {
			target: "incr-2",
			chain: []client.Object{
				incrementalBackup("incr-1", api.BackupSucceeded, 1),
				incrementalBackup("incr-2", api.BackupFailed, 0, withoutCompletedAt(), withCreatedAt(2)),
				incrementalBackup("incr-3", api.BackupSucceeded, 3),
			},
			expected: true,
		},
		"a running backup is itself deletable: nothing is chained onto it yet": {
			target: "incr-2",
			chain: []client.Object{
				incrementalBackup("incr-1", api.BackupSucceeded, 1),
				incrementalBackup("incr-2", api.BackupRunning, 0, withoutCompletedAt(), withCreatedAt(2)),
			},
			expected: true,
		},
		"a member being deleted still blocks the one underneath it": {
			target: "incr-1",
			chain: []client.Object{
				incrementalBackup("incr-1", api.BackupSucceeded, 1),
				incrementalBackup("incr-2", api.BackupSucceeded, 2, withDeletionTimestamp()),
			},
			expected: false,
		},
		"the only member of a chain is deletable": {
			target: "incr-1",
			chain: []client.Object{
				incrementalBackup("incr-1", api.BackupSucceeded, 1),
			},
			expected: true,
		},
		"a succeeded member with no completion time is an error": {
			target: "incr-1",
			chain: []client.Object{
				incrementalBackup("incr-1", api.BackupSucceeded, 1),
				incrementalBackup("incr-2", api.BackupSucceeded, 0, withoutCompletedAt()),
			},
			expectedErr: "is succeeded but completedAt is not set",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			r := incrReconciler(t, tt.chain...)

			target := new(api.PerconaXtraDBClusterBackup)
			require.NoError(t, r.client.Get(t.Context(), client.ObjectKey{Namespace: incrNamespace, Name: tt.target}, target))

			can, err := r.canDeleteIncrementalBackup(t.Context(), target)
			if tt.expectedErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectedErr)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.expected, can)
		})
	}
}

func TestDeleteDependentIncrementalBackups(t *testing.T) {
	tests := map[string]struct {
		target string
		chain  []client.Object
		// expectedDone reports whether the base's own objects may now be deleted.
		expectedDone bool
		// expectedDeleted is the dependent that must have been deleted by this
		// call: exactly one, and always one that canDeleteIncrementalBackup
		// will let through, or the cascade waits on a deletion its own
		// finalizer refuses to carry out.
		expectedDeleted string
		expectedRemain  []string
	}{
		"a full backup with no dependents is done immediately": {
			target:       "full-1",
			chain:        []client.Object{fullBackup("full-1", incrBaseDest, 1)},
			expectedDone: true,
		},
		"an incremental backup has no dependents to cascade to": {
			target: "incr-1",
			chain: []client.Object{
				incrementalBackup("incr-1", api.BackupSucceeded, 1),
				incrementalBackup("incr-2", api.BackupSucceeded, 2),
			},
			expectedDone:   true,
			expectedRemain: []string{"incr-1", "incr-2"},
		},
		"the newest dependent is deleted first, one per call": {
			target: "full-1",
			chain: []client.Object{
				fullBackup("full-1", incrBaseDest, 1),
				incrementalBackup("incr-1", api.BackupSucceeded, 2),
				incrementalBackup("incr-2", api.BackupSucceeded, 3),
				incrementalBackup("incr-3", api.BackupSucceeded, 4),
			},
			expectedDone:    false,
			expectedDeleted: "incr-3",
			expectedRemain:  []string{"full-1", "incr-1", "incr-2"},
		},
		"unfinished dependents are cascaded to as well": {
			target: "full-1",
			chain: []client.Object{
				fullBackup("full-1", incrBaseDest, 1),
				incrementalBackup("incr-1", api.BackupSucceeded, 2),
				incrementalBackup("incr-2", api.BackupFailed, 0, withoutCompletedAt(), withCreatedAt(3)),
			},
			expectedDone:    false,
			expectedDeleted: "incr-2",
			expectedRemain:  []string{"full-1", "incr-1"},
		},
		// Nothing is ever chained onto a backup that did not succeed, so it can
		// always go, while the succeeded tail underneath it cannot while the
		// running one is still there to be appended after it. Picking by
		// completion time alone would reach for the succeeded one first and then
		// wait on a deletion its finalizer refuses.
		"a running dependent is taken before the succeeded tail": {
			target: "full-1",
			chain: []client.Object{
				fullBackup("full-1", incrBaseDest, 1),
				incrementalBackup("incr-1", api.BackupSucceeded, 50, withCreatedAt(10)),
				incrementalBackup("incr-2", api.BackupRunning, 0, withoutCompletedAt(), withCreatedAt(20)),
			},
			expectedDone:    false,
			expectedDeleted: "incr-2",
			expectedRemain:  []string{"full-1", "incr-1"},
		},
		"a dependent that is already terminating is waited for": {
			target: "full-1",
			chain: []client.Object{
				fullBackup("full-1", incrBaseDest, 1),
				incrementalBackup("incr-1", api.BackupSucceeded, 2),
				incrementalBackup("incr-2", api.BackupSucceeded, 3, withDeletionTimestamp()),
			},
			expectedDone:   false,
			expectedRemain: []string{"full-1", "incr-1", "incr-2"},
		},
		"incrementals of another chain are not cascaded to": {
			target: "full-1",
			chain: []client.Object{
				fullBackup("full-1", incrBaseDest, 1),
				incrBackup("other-incr",
					withBackupType(api.BackupTypeIncremental),
					withState(api.BackupSucceeded),
					withBaseAnnotation("cluster1-2026-11-02-10:00:00-full"),
					withCompletedAt(9),
				),
			},
			expectedDone:   true,
			expectedRemain: []string{"full-1", "other-incr"},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			r := incrReconciler(t, tt.chain...)

			target := new(api.PerconaXtraDBClusterBackup)
			require.NoError(t, r.client.Get(t.Context(), client.ObjectKey{Namespace: incrNamespace, Name: tt.target}, target))

			done, err := r.deleteDependentIncrementalBackups(t.Context(), target)
			require.NoError(t, err)
			assert.Equal(t, tt.expectedDone, done)

			list := new(api.PerconaXtraDBClusterBackupList)
			require.NoError(t, r.client.List(t.Context(), list, client.InNamespace(incrNamespace)))

			remaining := make([]string, 0, len(list.Items))
			for i := range list.Items {
				remaining = append(remaining, list.Items[i].Name)
			}
			sort.Strings(remaining)

			if tt.expectedRemain != nil {
				expected := append([]string(nil), tt.expectedRemain...)
				sort.Strings(expected)
				assert.Equal(t, expected, remaining)
			}
			if tt.expectedDeleted != "" {
				assert.NotContains(t, remaining, tt.expectedDeleted)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// object storage cleanup
// ---------------------------------------------------------------------------

// fakeStorage is a storage.Storage that serves a fixed set of object keys with
// the same raw prefix matching the real S3 and Azure clients use, and records
// every prefix it was asked to list.
type fakeStorage struct {
	prefix  string
	objects []string

	listed  []string
	deleted []string
}

func (s *fakeStorage) ListObjects(_ context.Context, prefix string) ([]string, error) {
	s.listed = append(s.listed, prefix)

	found := []string{}
	for _, object := range s.objects {
		if strings.HasPrefix(object, prefix) {
			found = append(found, object)
		}
	}
	return found, nil
}

func (s *fakeStorage) DeleteObject(_ context.Context, name string) error {
	s.deleted = append(s.deleted, name)
	return nil
}

func (s *fakeStorage) GetObject(context.Context, string) (io.ReadCloser, error) { return nil, nil }

func (s *fakeStorage) PutObject(context.Context, string, io.Reader, int64) error { return nil }

func (s *fakeStorage) SetPrefix(prefix string) { s.prefix = prefix }

func (s *fakeStorage) GetPrefix() string { return s.prefix }

var _ storage.Storage = new(fakeStorage)

// TestRemoveBackupObjects pins the anchored directory listing: deleting a full
// backup must not reach into the sibling "<full>.incr/" chain directory, or the
// base takes its whole chain with it before the cascade ever runs.
func TestRemoveBackupObjects(t *testing.T) {
	const full = "cluster1-2026-11-03-10:00:00-full"

	chainObjects := []string{
		full + ".incr/cluster1-2026-11-03-11:00:00-incr/xtrabackup_info.00000000000000000000",
		full + ".incr/cluster1-2026-11-03-11:00:00-incr/ibdata1.00000000000000000000",
		full + ".incr/cluster1-2026-11-03-11:00:00-incr.md5",
	}

	tests := map[string]struct {
		destination     string
		objects         []string
		expectedDeleted []string
		forbidden       []string
	}{
		"a full backup deletes its own directory and siblings only": {
			destination: full,
			objects: append([]string{
				full + "/xtrabackup_info.00000000000000000000",
				full + "/ibdata1.00000000000000000000",
				full + ".md5",
				full + ".meta.json",
				full + ".sst_info/sst_info.00000000000000000000",
				full + ".sst_info.md5",
			}, chainObjects...),
			expectedDeleted: []string{
				full + "/xtrabackup_info.00000000000000000000",
				full + "/ibdata1.00000000000000000000",
				full + ".md5",
				full + ".meta.json",
				full + "." + naming.PITRNotReady,
				full + ".sst_info/sst_info.00000000000000000000",
				full + ".sst_info.md5",
			},
			forbidden: chainObjects,
		},
		"an incremental backup deletes its own directory inside the chain": {
			destination: full + ".incr/cluster1-2026-11-03-11:00:00-incr",
			objects:     chainObjects,
			expectedDeleted: []string{
				full + ".incr/cluster1-2026-11-03-11:00:00-incr/xtrabackup_info.00000000000000000000",
				full + ".incr/cluster1-2026-11-03-11:00:00-incr/ibdata1.00000000000000000000",
				full + ".incr/cluster1-2026-11-03-11:00:00-incr.md5",
				full + ".incr/cluster1-2026-11-03-11:00:00-incr.meta.json",
				full + ".incr/cluster1-2026-11-03-11:00:00-incr." + naming.PITRNotReady,
				full + ".incr/cluster1-2026-11-03-11:00:00-incr.sst_info.md5",
			},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			s := &fakeStorage{objects: tt.objects}

			require.NoError(t, removeBackupObjects(t.Context(), s, tt.destination)())

			assert.ElementsMatch(t, tt.expectedDeleted, s.deleted)

			for _, object := range tt.forbidden {
				assert.NotContains(t, s.deleted, object, "object of another backup was deleted")
			}

			// Every listing must be anchored to a directory boundary, otherwise
			// the chain directory is swept in with the backup directory.
			for _, prefix := range s.listed {
				assert.True(t, strings.HasSuffix(prefix, "/"), "listing %q is not anchored to a directory", prefix)
				for _, object := range tt.forbidden {
					assert.False(t, strings.HasPrefix(object, prefix), "listing %q reaches into another backup", prefix)
				}
			}
		})
	}
}

func TestBackupObjectPrefix(t *testing.T) {
	tests := map[string]struct {
		destination  string
		clientPrefix string
		expected     string
	}{
		"full backup under a prefix": {
			destination:  incrBaseDest,
			clientPrefix: "prefix/",
			expected:     incrBaseLeaf,
		},
		"full backup without a prefix": {
			destination:  "s3://bucket/" + incrBaseLeaf,
			clientPrefix: "",
			expected:     incrBaseLeaf,
		},
		"incremental backup keeps its chain directory": {
			destination:  incrBaseDest + ".incr/cluster1-2026-11-03-11:00:00-incr",
			clientPrefix: "prefix/",
			expected:     incrBaseLeaf + ".incr/cluster1-2026-11-03-11:00:00-incr",
		},
		"incremental backup when the client is scoped to the chain directory": {
			destination:  incrBaseDest + ".incr/cluster1-2026-11-03-11:00:00-incr",
			clientPrefix: "prefix/" + incrBaseLeaf + ".incr/",
			expected:     "cluster1-2026-11-03-11:00:00-incr",
		},
		"incremental backup without a prefix": {
			destination:  "s3://bucket/" + incrBaseLeaf + ".incr/cluster1-2026-11-03-11:00:00-incr",
			clientPrefix: "",
			expected:     incrBaseLeaf + ".incr/cluster1-2026-11-03-11:00:00-incr",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			dest := api.PXCBackupDestination(tt.destination)
			assert.Equal(t, tt.expected, backupObjectPrefix(&dest, tt.clientPrefix))
		})
	}
}

// pvcBackup builds a backup stored on a PVC. The chain checks in
// runBackupFinalizers are storage-independent, and a PVC-backed backup lets the
// test run the whole finalizer, deletion step included, without an object
// storage client.
func pvcBackup(name string, opts ...backupOption) (*api.PerconaXtraDBClusterBackup, *corev1.PersistentVolumeClaim) {
	pvcName := name + "-pvc"

	base := []backupOption{
		withState(api.BackupSucceeded),
		withDestination(api.PVCStoragePrefix + pvcName),
		func(bcp *api.PerconaXtraDBClusterBackup) {
			bcp.Status.StorageType = api.BackupStorageFilesystem
			bcp.Status.PVC = &corev1.PersistentVolumeClaimSpec{}
		},
		withDeletionTimestamp(),
	}

	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: pvcName, Namespace: incrNamespace},
	}

	return incrBackup(name, append(base, opts...)...), pvc
}

// TestRunBackupFinalizersChainOrdering covers the order the delete-backup
// finalizer runs in: refuse a mid-chain incremental, then cascade a full
// backup's dependents, and only then remove the backup's own data. Refusing
// means re-appending the finalizer - this runs detached in a goroutine and
// rebuilds the finalizer list, so a finalizer that is not re-appended is gone.
func TestRunBackupFinalizersChainOrdering(t *testing.T) {
	tailIncr, tailPVC := pvcBackup("incr-tail",
		withBackupType(api.BackupTypeIncremental),
		withBaseAnnotation(incrBaseLeaf),
		withCompletedAt(3),
	)
	lonelyFull, lonelyPVC := pvcBackup("full-lonely",
		withBackupType(api.BackupTypeFull),
		withCompletedAt(1),
	)

	tests := map[string]struct {
		target             *api.PerconaXtraDBClusterBackup
		objects            []client.Object
		expectedFinalizers []string
		// expectedGone is a dependent the cascade must have deleted.
		expectedGone string
	}{
		"a mid-chain incremental is refused and keeps its finalizer": {
			target: incrementalBackup("incr-2", api.BackupSucceeded, 2, withDeletionTimestamp()),
			objects: []client.Object{
				incrementalBackup("incr-1", api.BackupSucceeded, 1),
				incrementalBackup("incr-3", api.BackupSucceeded, 3),
			},
			expectedFinalizers: []string{naming.FinalizerDeleteBackup},
		},
		"a full backup with dependents deletes the newest one and keeps its finalizer": {
			target: incrBackup("full-1",
				withBackupType(api.BackupTypeFull),
				withState(api.BackupSucceeded),
				withDestination(incrBaseDest),
				withStorageSpec(incrS3Storage()),
				withCompletedAt(1),
				withDeletionTimestamp(),
			),
			objects: []client.Object{
				incrementalBackup("incr-1", api.BackupSucceeded, 2),
				incrementalBackup("incr-2", api.BackupSucceeded, 3),
			},
			expectedFinalizers: []string{naming.FinalizerDeleteBackup},
			expectedGone:       "incr-2",
		},
		"the tail of a chain is deleted and drops its finalizer": {
			target:             tailIncr,
			objects:            []client.Object{tailPVC, incrementalBackup("incr-1", api.BackupSucceeded, 1)},
			expectedFinalizers: nil,
		},
		"a full backup with no dependents is deleted and drops its finalizer": {
			target:             lonelyFull,
			objects:            []client.Object{lonelyPVC},
			expectedFinalizers: nil,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			r := incrReconciler(t, append([]client.Object{tt.target}, tt.objects...)...)
			r.chLimit = make(chan struct{}, 1)
			r.bcpDeleteInProgress = new(sync.Map)
			r.chLimit <- struct{}{}

			cr := new(api.PerconaXtraDBClusterBackup)
			require.NoError(t, r.client.Get(t.Context(), client.ObjectKeyFromObject(tt.target), cr))

			r.runBackupFinalizers(t.Context(), cr)

			assert.Equal(t, tt.expectedFinalizers, cr.GetFinalizers())

			if tt.expectedGone != "" {
				gone := new(api.PerconaXtraDBClusterBackup)
				err := r.client.Get(t.Context(), client.ObjectKey{Namespace: incrNamespace, Name: tt.expectedGone}, gone)
				assert.True(t, k8sErrors.IsNotFound(err), "the newest dependent must have been deleted, got %v", err)
			}
		})
	}
}

// TestWriteStatus covers how writeStatus guards against stale reads. The
// status update carries the resourceVersion this reconcile last saw, so the API
// server refuses it if anyone else wrote the backup since, while writes made by
// this reconcile itself keep the version current and do not trip the check.
func TestWriteStatus(t *testing.T) {
	const (
		storedDest   = "s3://bucket/prefix/cluster1-2026-11-03-10:00:00-full"
		computedDest = "s3://bucket/prefix/cluster1-2026-11-03-11:00:00-full"
		sourcePod    = "cluster1-pxc-1"
	)

	type reconcileStep func(t *testing.T, r *ReconcilePerconaXtraDBClusterBackup, cr *api.PerconaXtraDBClusterBackup, observed *api.PXCBackupStatus)

	addFinalizer := func(t *testing.T, r *ReconcilePerconaXtraDBClusterBackup, cr *api.PerconaXtraDBClusterBackup, _ *api.PXCBackupStatus) {
		orig := cr.DeepCopy()
		controllerutil.AddFinalizer(cr, naming.FinalizerReleaseLock)
		require.NoError(t, r.client.Patch(t.Context(), cr, client.MergeFrom(orig)))
	}
	writeSourcePod := func(t *testing.T, r *ReconcilePerconaXtraDBClusterBackup, cr *api.PerconaXtraDBClusterBackup, observed *api.PXCBackupStatus) {
		cr.Status.SourcePod = sourcePod
		require.NoError(t, r.writeStatus(t.Context(), cr, observed))
	}

	setRunning := func(bcp *api.PerconaXtraDBClusterBackup) {
		bcp.Status.State = api.BackupRunning
	}
	addPITRCondition := func(bcp *api.PerconaXtraDBClusterBackup) {
		bcp.Status.Conditions = append(bcp.Status.Conditions, metav1.Condition{
			Type:               api.BackupConditionPITRReady,
			Status:             metav1.ConditionFalse,
			Reason:             "BinlogGapDetected",
			LastTransitionTime: metav1.Now(),
		})
	}

	tests := map[string]struct {
		// earlierStep is something this reconcile wrote before the write under test.
		earlierStep reconcileStep
		// concurrentWrite is applied to the backup by another client after this
		// reconcile read it and before the write under test. nil means nobody else wrote.
		concurrentWrite func(bcp *api.PerconaXtraDBClusterBackup)
		computedDest    string

		wantConflict   bool
		wantNoWrite    bool
		wantStoredDest string
		wantState      api.PXCBackupState
		wantConditions int
		wantSourcePod  string
	}{
		"writes when nobody wrote since the read": {
			computedDest:   computedDest,
			wantStoredDest: computedDest,
			wantState:      api.BackupStarting,
		},
		"refuses when another reconcile moved the state on": {
			concurrentWrite: setRunning,
			computedDest:    computedDest,
			wantConflict:    true,
			wantStoredDest:  storedDest,
			wantState:       api.BackupRunning,
		},
		"refuses when another controller added a condition": {
			concurrentWrite: addPITRCondition,
			computedDest:    computedDest,
			wantConflict:    true,
			wantStoredDest:  storedDest,
			wantState:       api.BackupStarting,
			wantConditions:  1,
		},
		"writes nothing when this reconcile changed nothing": {
			computedDest:   storedDest,
			wantNoWrite:    true,
			wantStoredDest: storedDest,
			wantState:      api.BackupStarting,
		},
		"accepts the write after this reconcile patched the backup's metadata": {
			earlierStep:    addFinalizer,
			computedDest:   computedDest,
			wantStoredDest: computedDest,
			wantState:      api.BackupStarting,
		},
		"accepts a second status write in the same reconcile": {
			earlierStep:    writeSourcePod,
			computedDest:   computedDest,
			wantStoredDest: computedDest,
			wantState:      api.BackupStarting,
			wantSourcePod:  sourcePod,
		},
		"refuses a second status write when another client wrote in between": {
			earlierStep:     writeSourcePod,
			concurrentWrite: setRunning,
			computedDest:    computedDest,
			wantConflict:    true,
			wantStoredDest:  storedDest,
			wantState:       api.BackupRunning,
			wantSourcePod:   sourcePod,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			stored := incrBackup("backup-1",
				withBackupType(api.BackupTypeFull),
				withState(api.BackupStarting),
				withDestination(storedDest),
			)
			r := incrReconciler(t, stored)

			// What this reconcile read.
			cr := new(api.PerconaXtraDBClusterBackup)
			require.NoError(t, r.client.Get(t.Context(), client.ObjectKeyFromObject(stored), cr))
			observed := cr.Status.DeepCopy()

			if tt.earlierStep != nil {
				tt.earlierStep(t, r, cr, observed)
			}

			if tt.concurrentWrite != nil {
				other := new(api.PerconaXtraDBClusterBackup)
				require.NoError(t, r.client.Get(t.Context(), client.ObjectKeyFromObject(stored), other))
				tt.concurrentWrite(other)
				require.NoError(t, r.client.Status().Update(t.Context(), other))
			}

			versionBeforeWrite := new(api.PerconaXtraDBClusterBackup)
			require.NoError(t, r.client.Get(t.Context(), client.ObjectKeyFromObject(stored), versionBeforeWrite))

			// What this reconcile computed from its read.
			cr.Status.Destination = api.PXCBackupDestination(tt.computedDest)

			err := r.writeStatus(t.Context(), cr, observed)
			if tt.wantConflict {
				require.True(t, k8sErrors.IsConflict(err), "want a conflict, got %v", err)
			} else {
				require.NoError(t, err)
				assert.Equal(t, cr.Status, *observed, "observed must advance to what was written")
			}

			persisted := new(api.PerconaXtraDBClusterBackup)
			require.NoError(t, r.client.Get(t.Context(), client.ObjectKeyFromObject(stored), persisted))
			assert.Equal(t, tt.wantStoredDest, persisted.Status.Destination.String())
			assert.Equal(t, tt.wantState, persisted.Status.State)
			assert.Len(t, persisted.Status.Conditions, tt.wantConditions)
			assert.Equal(t, tt.wantSourcePod, persisted.Status.SourcePod)
			if tt.wantNoWrite {
				assert.Equal(t, versionBeforeWrite.ResourceVersion, persisted.ResourceVersion, "a no-op must not touch the API")
			}
		})
	}
}
