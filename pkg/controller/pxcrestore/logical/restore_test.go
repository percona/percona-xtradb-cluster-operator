package logical

import (
	"context"
	"testing"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	api "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/controller/pxcrestore/common"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/controller/pxcrestore/testutil"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/naming"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/version"
)

const testDestination = api.PXCBackupDestination("s3://some-bucket/test-cluster-2026-11-10-10:00:00-logical")

func TestValidate(t *testing.T) {
	tests := map[string]struct {
		cr          func(cr *api.PerconaXtraDBClusterRestore)
		cluster     func(cluster *api.PerconaXtraDBCluster)
		bcp         func(bcp *api.PerconaXtraDBClusterBackup)
		expectedErr string
	}{
		"valid restore": {},
		"point-in-time recovery is requested": {
			cr: func(cr *api.PerconaXtraDBClusterRestore) {
				cr.Spec.PITR = &api.PITR{Type: "latest"}
			},
			expectedErr: "point-in-time recovery is not supported for logical backups",
		},
		"crVersion is too old": {
			cluster: func(cluster *api.PerconaXtraDBCluster) {
				cluster.Spec.CRVersion = "1.20.0"
			},
			expectedErr: "logical restores require crVersion 1.21.0 or newer",
		},
		"backup is on azure": {
			bcp: func(bcp *api.PerconaXtraDBClusterBackup) {
				bcp.Status.Destination = "azure://some-container/test-cluster-2026-11-10-10:00:00-logical"
			},
			expectedErr: "logical backups are supported only on s3 storage",
		},
		"backup is on a pvc": {
			bcp: func(bcp *api.PerconaXtraDBClusterBackup) {
				bcp.Status.Destination = "pvc/xb-test-backup"
			},
			expectedErr: "logical backups are supported only on s3 storage",
		},
		// the restore stops the cluster, so the cluster doesn't have to be ready
		"cluster is initializing": {
			cluster: func(cluster *api.PerconaXtraDBCluster) {
				cluster.Status.Status = api.AppStateInit
			},
		},
		"cluster is paused": {
			cluster: func(cluster *api.PerconaXtraDBCluster) {
				cluster.Spec.Pause = true
				cluster.Status.Status = api.AppStatePaused
			},
		},
		"PXC 5.7": {
			cluster: func(cluster *api.PerconaXtraDBCluster) {
				cluster.Status.PXC.Version = "5.7.44-31.65"
			},
			expectedErr: "logical restores require PXC 8.0 or newer, the cluster runs 5.7.44-31.65",
		},
		"PXC 8.0": {
			cluster: func(cluster *api.PerconaXtraDBCluster) {
				cluster.Status.PXC.Version = "8.0.42-33.1"
			},
		},
		"PXC 8.4": {
			cluster: func(cluster *api.PerconaXtraDBCluster) {
				cluster.Status.PXC.Version = "8.4.11-12.1"
			},
		},
		// the job's mysqld refuses versions it can't run, so an unknown
		// version is not a reason to fail the restore here
		"PXC version not known yet": {
			cluster: func(cluster *api.PerconaXtraDBCluster) {
				cluster.Status.PXC.Version = ""
			},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cr := &api.PerconaXtraDBClusterRestore{}
			cluster := &api.PerconaXtraDBCluster{
				Spec:   api.PerconaXtraDBClusterSpec{CRVersion: "1.21.0"},
				Status: api.PerconaXtraDBClusterStatus{Status: api.AppStateReady},
			}
			bcp := &api.PerconaXtraDBClusterBackup{
				Status: api.PXCBackupStatus{
					Type:        api.BackupTypeLogical,
					Destination: testDestination,
				},
			}
			if tt.cr != nil {
				tt.cr(cr)
			}
			if tt.cluster != nil {
				tt.cluster(cluster)
			}
			if tt.bcp != nil {
				tt.bcp(bcp)
			}

			err := validate(cr, cluster, bcp)
			if tt.expectedErr == "" {
				assert.NoError(t, err)
				return
			}
			assert.EqualError(t, err, tt.expectedErr)
		})
	}
}

func TestHasObject(t *testing.T) {
	const backupPath = "test-cluster-2026-11-10-10:00:00-logical/"

	completeDump := []string{
		backupPath + "@.json",
		backupPath + "@.sql",
		backupPath + "shop.json",
		backupPath + "shop@orders@@0.tsv.zst",
		backupPath + "@.done.json",
	}
	// interruptedDump is a dump MySQL Shell never finished: it has no @.done.json.
	interruptedDump := completeDump[:len(completeDump)-1]

	// withLeadingSlash returns the names as a storage whose bucket has a path lists them.
	withLeadingSlash := func(objects []string) []string {
		names := make([]string, 0, len(objects))
		for _, object := range objects {
			names = append(names, "/"+object)
		}
		return names
	}

	tests := map[string]struct {
		objects []string
		// expectedStarted is whether the dump-started object (@.json) is found.
		expectedStarted bool
		// expectedComplete is whether the dump-complete object (@.done.json) is found.
		expectedComplete bool
	}{
		"complete logical backup": {
			objects:          completeDump,
			expectedStarted:  true,
			expectedComplete: true,
		},
		"complete logical backup in a storage with a prefix": {
			objects:          withLeadingSlash(completeDump),
			expectedStarted:  true,
			expectedComplete: true,
		},
		"logical backup that was interrupted": {
			objects:          interruptedDump,
			expectedStarted:  true,
			expectedComplete: false,
		},
		"logical backup that was interrupted in a storage with a prefix": {
			objects:          withLeadingSlash(interruptedDump),
			expectedStarted:  true,
			expectedComplete: false,
		},
		"physical backup": {
			objects: []string{
				backupPath + "xtrabackup.stream.00000000000000000000",
			},
		},
		"markers of another backup": {
			objects: []string{
				"other-backup/@.json",
				"other-backup/@.done.json",
			},
		},
		"markers of a schema inside the backup are not the dump's": {
			objects: []string{
				backupPath + "shop/@.json",
				backupPath + "shop/@.done.json",
			},
		},
		"mydumper metadata object is not a marker": {
			objects: []string{
				backupPath + "metadata",
			},
		},
		"no objects": {
			objects: nil,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			bcp := &api.PerconaXtraDBClusterBackup{
				Status: api.PXCBackupStatus{Destination: testDestination},
			}

			assert.Equal(t, tt.expectedStarted, hasObject(tt.objects, bcp, dumpStartedObject))
			assert.Equal(t, tt.expectedComplete, hasObject(tt.objects, bcp, dumpCompleteObject))
		})
	}
}

func TestReconcileStateRestore(t *testing.T) {
	const (
		clusterName = "test-cluster"
		namespace   = "namespace"
	)

	completeJob := batchv1.JobStatus{
		Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}},
	}
	failedJob := batchv1.JobStatus{
		Conditions: []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Message: "BackoffLimitExceeded"}},
	}

	tests := map[string]struct {
		jobStatus     batchv1.JobStatus
		pitrEnabled   bool
		invalidateErr error

		expectedState      api.RestoreState
		expectedComments   string
		expectedInvalidate bool
	}{
		"running job": {
			expectedState: api.RestoreRestore,
		},
		"running job with pitr enabled doesn't invalidate the binlog cache": {
			pitrEnabled:   true,
			expectedState: api.RestoreRestore,
		},
		"completed job starts the cluster": {
			jobStatus:     completeJob,
			expectedState: api.RestoreStartCluster,
		},
		"completed job with pitr enabled invalidates the binlog cache": {
			jobStatus:          completeJob,
			pitrEnabled:        true,
			expectedState:      api.RestoreStartCluster,
			expectedInvalidate: true,
		},
		"completed job starts the cluster even if the binlog cache can't be invalidated": {
			jobStatus:          completeJob,
			pitrEnabled:        true,
			invalidateErr:      errors.New("access denied"),
			expectedState:      api.RestoreStartCluster,
			expectedInvalidate: true,
		},
		"failed job fails the restore": {
			jobStatus:        failedJob,
			pitrEnabled:      true,
			expectedState:    api.RestoreFailed,
			expectedComments: "job restore-job-test-restore-test-cluster failed: BackoffLimitExceeded",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()

			cluster := testutil.ReadDefaultCR(t, clusterName, namespace)
			require.NoError(t, cluster.CheckNSetDefaults(new(version.ServerVersion), logf.FromContext(ctx)))
			cluster.Spec.Pause = true
			cluster.Spec.Backup.PITR.Enabled = tt.pitrEnabled

			cr := testutil.ReadDefaultRestore(t, "test-restore", namespace)
			cr.Spec.PXCCluster = clusterName
			cr.Status.State = api.RestoreRestore
			cr.Status.BackupType = api.BackupTypeLogical

			job := &batchv1.Job{
				ObjectMeta: metav1.ObjectMeta{
					Name:      naming.RestoreJobName(cr, false),
					Namespace: namespace,
				},
				Status: tt.jobStatus,
			}
			cl := testutil.BuildFakeClient(cr, cluster, job)

			c := NewController(common.Options{
				Client:  cl,
				Scheme:  cl.Scheme(),
				CR:      cr,
				Cluster: cluster,
			})
			invalidated := false
			c.invalidateBinlogCache = func(_ context.Context, _ client.Client, got *api.PerconaXtraDBCluster) error {
				invalidated = true
				assert.Equal(t, cluster.Name, got.Name)
				return tt.invalidateErr
			}

			require.NoError(t, c.Restore(ctx))

			assert.Equal(t, tt.expectedState, cr.Status.State)
			assert.Equal(t, tt.expectedComments, cr.Status.Comments)
			assert.Equal(t, tt.expectedInvalidate, invalidated)

			// the cluster stays paused, whatever the job's outcome
			clusterAfter := new(api.PerconaXtraDBCluster)
			require.NoError(t, cl.Get(ctx, client.ObjectKeyFromObject(cluster), clusterAfter))
			assert.True(t, clusterAfter.Spec.Pause)
		})
	}
}
