package pxcrestore

import (
	"context"
	"testing"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	api "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/controller/pxcrestore/testutil"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/naming"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/app/statefulset"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/backup"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/backup/storage"
	fakestorage "github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/backup/storage/fake"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/version"
)

// TestOperatorRestart checks that the operator can catch up with the restore process after a restart.
// This test is run for each restore state. It runs reconcile twice for each state. Each reconcile operator should change the restore state.
// This test helps to eliminate errors such as creating an existing Pod without handling the AlreadyExists error.
func TestOperatorRestart(t *testing.T) {
	ctx := context.Background()

	const clusterName = "test-cluster"
	const namespace = "namespace"
	const backupName = clusterName + "-backup"
	const restoreName = clusterName + "-restore"
	const s3SecretName = "my-cluster-name-backup-s3"
	const azureSecretName = "my-cluster-name-backup-azure"

	states := []api.RestoreState{
		api.RestoreNew,
		api.RestoreStopCluster,
		api.RestoreRestore,
		api.RestoreStartCluster,
		api.RestorePITR,
	}

	bcp := testutil.ReadDefaultBackup(t, backupName, namespace)
	crSecret := testutil.ReadDefaultCRSecret(t, clusterName+"-secrets", namespace)
	cluster := testutil.ReadDefaultCR(t, clusterName, namespace)
	if err := cluster.CheckNSetDefaults(new(version.ServerVersion), logf.FromContext(ctx)); err != nil {
		t.Fatal(err)
	}
	cluster.Status.PXC.Status = api.AppStateReady
	cr := testutil.ReadDefaultRestore(t, restoreName, namespace)
	cr.Spec.BackupName = backupName
	cr.Spec.PXCCluster = clusterName

	tests := []struct {
		name    string
		bcp     *api.PerconaXtraDBClusterBackup
		objects []runtime.Object
	}{
		{
			name: "s3",
			bcp: testutil.UpdateResource(bcp, func(bcp *api.PerconaXtraDBClusterBackup) {
				bcp.Status.State = api.BackupSucceeded
				bcp.Status.Destination.SetS3Destination("some-dest", "dest")
				bcp.Spec.StorageName = "s3-us-west"
				bcp.Status.S3 = &api.BackupStorageS3Spec{
					Bucket:            "some-bucket",
					CredentialsSecret: s3SecretName,
				}
			}),
			objects: []runtime.Object{testutil.ReadDefaultS3Secret(t, s3SecretName, namespace)},
		},
		{
			name: "azure",
			bcp: testutil.UpdateResource(bcp, func(bcp *api.PerconaXtraDBClusterBackup) {
				bcp.Status.State = api.BackupSucceeded
				bcp.Status.Destination.SetAzureDestination("some-dest", "dest")
				bcp.Spec.StorageName = "azure-blob"
				bcp.Status.Azure = &api.BackupStorageAzureSpec{
					ContainerPath:     "some-bucket",
					CredentialsSecret: azureSecretName,
				}
			}),
			objects: []runtime.Object{
				testutil.UpdateResource(testutil.ReadDefaultS3Secret(t, azureSecretName, namespace), func(secret *corev1.Secret) {
					secret.Data = map[string][]byte{
						"AZURE_STORAGE_ACCOUNT_NAME": []byte("some-account"),
						"AZURE_STORAGE_ACCOUNT_KEY":  []byte("some-key"),
					}
				}),
			},
		},
		{
			name: "pvc",
			bcp: testutil.UpdateResource(bcp, func(bcp *api.PerconaXtraDBClusterBackup) {
				bcp.Status.State = api.BackupSucceeded
				bcp.Status.Destination.SetPVCDestination("some-dest")
				bcp.Status.StorageType = api.BackupStorageFilesystem
			}),
			objects: []runtime.Object{
				&corev1.Pod{
					TypeMeta: metav1.TypeMeta{
						APIVersion: "v1",
						Kind:       "Pod",
					},
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restore-src-" + cr.Name + "-" + cr.Spec.PXCCluster,
						Namespace: cr.Namespace,
					},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
					},
				},
				&corev1.Pod{
					TypeMeta: metav1.TypeMeta{
						APIVersion: "v1",
						Kind:       "Pod",
					},
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restore-src-" + cr.Name + "-" + cr.Spec.PXCCluster + "-verify",
						Namespace: cr.Namespace,
					},
					Status: corev1.PodStatus{
						Phase: corev1.PodSucceeded,
					},
				},
				backup.PVCRestoreService(cr, cluster),
			},
		},
	}

	for _, tt := range tests {
		for _, state := range states {
			if tt.bcp.Status.StorageType == api.BackupStorageFilesystem && state == api.RestorePITR {
				continue
			}
			t.Run(tt.name+" state "+string(state), func(t *testing.T) {
				cr := cr.DeepCopy()
				cluster := cluster.DeepCopy()
				if state == api.RestorePITR {
					cr.Spec.PITR = &api.PITR{
						BackupSource: &api.PXCBackupStatus{
							StorageName: tt.bcp.Spec.StorageName,
						},
					}
				}
				cr.Status.State = state
				objects := append(tt.objects, tt.bcp, cr, cluster, crSecret, &corev1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "pvc1",
						Namespace: namespace,
						Labels:    statefulset.NewNode(cluster).Labels(),
					},
				})
				cl := testutil.BuildFakeClient(objects...)

				r := reconciler(cl)
				r.newStorageClientFunc = func(ctx context.Context, opts storage.Options) (storage.Storage, error) {
					defaultFakeClient, err := fakestorage.NewStorage(ctx, opts)
					if err != nil {
						return nil, err
					}
					return &testutil.FakeStorageClient{Storage: defaultFakeClient}, nil
				}

				if state == api.RestoreRestore || state == api.RestorePITR {
					// the job the restore is waiting for in this state
					destination := tt.bcp.Status.Destination
					if tt.bcp.Status.StorageType == api.BackupStorageFilesystem {
						destination = ""
					}
					job, err := backup.RestoreJob(ctx, cr, tt.bcp, cluster, cluster.Spec.InitImage, cl.Scheme(), destination, state == api.RestorePITR)
					if err != nil {
						t.Fatal(err)
					}
					job.Status.Conditions = []batchv1.JobCondition{
						{
							Type:   batchv1.JobComplete,
							Status: corev1.ConditionTrue,
						},
					}
					if err := r.client.Create(ctx, job); err != nil {
						t.Fatal(err)
					}
				}

				nn := types.NamespacedName{
					Name:      cr.Name,
					Namespace: cr.Namespace,
				}
				req := reconcile.Request{
					NamespacedName: nn,
				}

				_, err := r.Reconcile(ctx, req)
				if err != nil {
					t.Fatal(err)
				}

				restore := new(api.PerconaXtraDBClusterRestore)
				if err := r.client.Get(ctx, nn, restore); err != nil {
					t.Fatal(err)
				}
				if restore.Status.State == state {
					t.Fatal("state not changed")
				}

				// Assuming that the operator restarted just before the status update
				restore.Status.State = state
				if err := r.client.Status().Update(ctx, restore); err != nil {
					t.Fatal(err)
				}
				_, err = r.Reconcile(ctx, req)
				if err != nil {
					t.Fatal(err)
				}

				if err := r.client.Get(ctx, nn, restore); err != nil {
					t.Fatal(err)
				}
				if restore.Status.State == state {
					t.Fatal("state not changed")
				}
			})
		}
	}
}

func TestReconcileLogicalRestore(t *testing.T) {
	completeJob := batchv1.JobStatus{
		Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}},
	}
	failedJob := batchv1.JobStatus{
		Conditions: []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Message: "BackoffLimitExceeded"}},
	}

	// restoreJob returns the restore job as it exists while a restore is running.
	restoreJob := func(t *testing.T, status batchv1.JobStatus) *batchv1.Job {
		return &batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{
				Name:      naming.RestoreJobName(newLogicalRestoreTestRestore(t), false),
				Namespace: logicalTestNamespace,
			},
			Status: status,
		}
	}

	// backupSourceWithoutType makes the restore point at the backup with
	// a backupSource that doesn't state the backup's type.
	backupSourceWithoutType := func(cr *api.PerconaXtraDBClusterRestore) {
		cr.Spec.BackupName = ""
		cr.Spec.BackupSource = &api.PXCBackupStatus{
			Destination: logicalTestDestination,
			StorageType: api.BackupStorageS3,
			S3: &api.BackupStorageS3Spec{
				Bucket:            "some-bucket",
				CredentialsSecret: logicalTestS3Secret,
			},
		}
	}

	// inState puts a logical restore in the given state.
	inState := func(state api.RestoreState) func(cr *api.PerconaXtraDBClusterRestore) {
		return func(cr *api.PerconaXtraDBClusterRestore) {
			cr.Status.State = state
			cr.Status.BackupType = api.BackupTypeLogical
		}
	}

	// recordedSizes puts a logical restore in the given state, with the sizes
	// it recorded when it started.
	recordedSizes := func(state api.RestoreState) func(cr *api.PerconaXtraDBClusterRestore) {
		return func(cr *api.PerconaXtraDBClusterRestore) {
			inState(state)(cr)
			cr.Status.PXCSize = 3
			cr.Status.HAProxySize = 3
			cr.Status.ProxySQLSize = 3
		}
	}

	// stoppedCluster is the cluster as the restore leaves it while it runs.
	stoppedCluster := func(cluster *api.PerconaXtraDBCluster) {
		cluster.Spec.Pause = true
		cluster.Status.Status = api.AppStatePaused
		cluster.Status.PXC.Status = api.AppStatePaused
	}

	// pxcVolumes returns the data volume claims of the cluster's three PXC pods.
	pxcVolumes := func(t *testing.T) []runtime.Object {
		cluster := newLogicalRestoreTestCluster(t)
		objects := []runtime.Object{}
		for _, name := range logicalTestPXCVolumes {
			objects = append(objects, &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      name,
					Namespace: logicalTestNamespace,
					Labels:    statefulset.NewNode(cluster).Labels(),
				},
			})
		}
		return objects
	}

	// clusterUnchanged checks that the reconcile left the cluster alone.
	clusterUnchanged := func(t *testing.T, before, after *api.PerconaXtraDBCluster) {
		assert.Equal(t, before.Spec, after.Spec)
	}

	tests := map[string]struct {
		// what exists before the reconcile
		cr           func(cr *api.PerconaXtraDBClusterRestore)
		cluster      func(cluster *api.PerconaXtraDBCluster)
		backupType   api.PXCBackupType
		storage      *logicalFakeStorage
		extraObjects func(t *testing.T) []runtime.Object
		noS3Secret   bool

		// what is expected after one reconcile
		expectedState      api.RestoreState
		expectedComments   string
		expectedBackupType api.PXCBackupType
		// expectRecordedSizes means the restore's status must hold the
		// cluster's sizes and unsafe flags.
		expectRecordedSizes bool
		// expectJob means this reconcile must have created the logical restore job.
		expectJob bool
		// expectedVolumes are the PXC data volume claims left. Nil means
		// they are not checked.
		expectedVolumes []string
		// checkCluster checks the cluster after the reconcile. Nil means the
		// cluster must be left alone.
		checkCluster func(t *testing.T, before, after *api.PerconaXtraDBCluster)
	}{
		"new restore records the cluster sizes and stops the cluster next": {
			backupType:          api.BackupTypeLogical,
			storage:             &logicalFakeStorage{objects: completeLogicalDump("")},
			expectedState:       api.RestoreStopCluster,
			expectedBackupType:  api.BackupTypeLogical,
			expectRecordedSizes: true,
		},
		"new restore from a storage that lists names with a leading slash stops the cluster next": {
			backupType:          api.BackupTypeLogical,
			storage:             &logicalFakeStorage{objects: completeLogicalDump("/")},
			expectedState:       api.RestoreStopCluster,
			expectedBackupType:  api.BackupTypeLogical,
			expectRecordedSizes: true,
		},
		"new restore from a backupSource without a type that points at a logical dump": {
			cr:                  backupSourceWithoutType,
			storage:             &logicalFakeStorage{objects: completeLogicalDump("")},
			expectedState:       api.RestoreStopCluster,
			expectedBackupType:  api.BackupTypeLogical,
			expectRecordedSizes: true,
		},
		"new restore of a cluster that is not ready stops the cluster next": {
			cluster: func(cluster *api.PerconaXtraDBCluster) {
				cluster.Status.Status = api.AppStateInit
				cluster.Status.PXC.Status = api.AppStateInit
			},
			backupType:          api.BackupTypeLogical,
			storage:             &logicalFakeStorage{objects: completeLogicalDump("")},
			expectedState:       api.RestoreStopCluster,
			expectedBackupType:  api.BackupTypeLogical,
			expectRecordedSizes: true,
		},
		"new restore from a backupSource without a type that points at an incomplete logical dump is rejected, not restored as a physical backup": {
			cr:                 backupSourceWithoutType,
			storage:            &logicalFakeStorage{objects: incompleteLogicalDump("")},
			expectedState:      api.RestoreFailed,
			expectedComments:   "backup not found or incomplete: no @.done.json object in " + string(logicalTestDestination),
			expectedBackupType: api.BackupTypeLogical,
		},
		"new restore from a backupSource without a type that points at an incomplete logical dump, listed with a leading slash, is rejected": {
			cr:                 backupSourceWithoutType,
			storage:            &logicalFakeStorage{objects: incompleteLogicalDump("/")},
			expectedState:      api.RestoreFailed,
			expectedComments:   "backup not found or incomplete: no @.done.json object in " + string(logicalTestDestination),
			expectedBackupType: api.BackupTypeLogical,
		},
		"new restore from a backupSource without a type waits while the bucket can't be listed": {
			cr:                 backupSourceWithoutType,
			storage:            &logicalFakeStorage{listErr: errors.New("connection refused")},
			expectedState:      api.RestoreStarting,
			expectedBackupType: "",
		},
		"point-in-time recovery is rejected": {
			cr: func(cr *api.PerconaXtraDBClusterRestore) {
				cr.Spec.PITR = &api.PITR{Type: "latest", BackupSource: &api.PXCBackupStatus{StorageName: "s3-us-west"}}
			},
			backupType:         api.BackupTypeLogical,
			storage:            &logicalFakeStorage{objects: completeLogicalDump("")},
			expectedState:      api.RestoreFailed,
			expectedComments:   "point-in-time recovery is not supported for logical backups",
			expectedBackupType: api.BackupTypeLogical,
		},
		"old crVersion is rejected": {
			cluster: func(cluster *api.PerconaXtraDBCluster) {
				cluster.Spec.CRVersion = "1.20.0"
			},
			backupType:         api.BackupTypeLogical,
			storage:            &logicalFakeStorage{objects: completeLogicalDump("")},
			expectedState:      api.RestoreFailed,
			expectedComments:   "logical restores require crVersion 1.21.0 or newer",
			expectedBackupType: api.BackupTypeLogical,
		},
		"backup that is incomplete is rejected": {
			backupType:         api.BackupTypeLogical,
			storage:            &logicalFakeStorage{objects: incompleteLogicalDump("")},
			expectedState:      api.RestoreFailed,
			expectedComments:   "backup not found or incomplete: no @.done.json object in " + string(logicalTestDestination),
			expectedBackupType: api.BackupTypeLogical,
		},
		"backup that is gone from the bucket is rejected": {
			backupType:         api.BackupTypeLogical,
			storage:            &logicalFakeStorage{},
			expectedState:      api.RestoreFailed,
			expectedComments:   "backup not found or incomplete: no @.done.json object in " + string(logicalTestDestination),
			expectedBackupType: api.BackupTypeLogical,
		},
		"bucket that can't be listed is rejected": {
			backupType:         api.BackupTypeLogical,
			storage:            &logicalFakeStorage{listErr: errors.New("access denied")},
			expectedState:      api.RestoreFailed,
			expectedComments:   "failed to validate backup existence: list backup objects: access denied",
			expectedBackupType: api.BackupTypeLogical,
		},
		"missing credentials secret is rejected": {
			backupType:         api.BackupTypeLogical,
			storage:            &logicalFakeStorage{objects: completeLogicalDump("")},
			noS3Secret:         true,
			expectedState:      api.RestoreFailed,
			expectedComments:   "failed to validate job: secrets my-cluster-name-backup-s3 not found",
			expectedBackupType: api.BackupTypeLogical,
		},
		"backup taken before the type existed is restored as a physical backup": {
			backupType: "",
			storage: &logicalFakeStorage{objects: []string{
				logicalTestListPath + "xtrabackup.stream.00000000000000000000",
			}},
			expectedState:       api.RestoreStopCluster,
			expectedBackupType:  api.BackupTypeFull,
			expectRecordedSizes: true,
		},
		"stopping the cluster pauses it, deletes the volumes of all pods but the first, and creates the job": {
			cr:                 recordedSizes(api.RestoreStopCluster),
			backupType:         api.BackupTypeLogical,
			storage:            &logicalFakeStorage{},
			extraObjects:       pxcVolumes,
			expectedState:      api.RestoreRestore,
			expectedBackupType: api.BackupTypeLogical,
			expectJob:          true,
			expectedVolumes:    []string{"datadir-test-cluster-pxc-0"},
			checkCluster: func(t *testing.T, before, after *api.PerconaXtraDBCluster) {
				assert.True(t, after.Spec.Pause)
				assert.Equal(t, before.Spec.PXC.Size, after.Spec.PXC.Size)
			},
		},
		"running restore keeps waiting for its job": {
			cr:                 recordedSizes(api.RestoreRestore),
			cluster:            stoppedCluster,
			backupType:         api.BackupTypeLogical,
			storage:            &logicalFakeStorage{},
			extraObjects:       func(t *testing.T) []runtime.Object { return []runtime.Object{restoreJob(t, batchv1.JobStatus{})} },
			expectedState:      api.RestoreRestore,
			expectedBackupType: api.BackupTypeLogical,
		},
		"running restore starts the cluster when its job completes": {
			cr:                 recordedSizes(api.RestoreRestore),
			cluster:            stoppedCluster,
			backupType:         api.BackupTypeLogical,
			storage:            &logicalFakeStorage{},
			extraObjects:       func(t *testing.T) []runtime.Object { return []runtime.Object{restoreJob(t, completeJob)} },
			expectedState:      api.RestoreStartCluster,
			expectedBackupType: api.BackupTypeLogical,
		},
		"running restore fails when its job fails, and leaves the cluster paused": {
			cr:                 recordedSizes(api.RestoreRestore),
			cluster:            stoppedCluster,
			backupType:         api.BackupTypeLogical,
			storage:            &logicalFakeStorage{},
			extraObjects:       func(t *testing.T) []runtime.Object { return []runtime.Object{restoreJob(t, failedJob)} },
			expectedState:      api.RestoreFailed,
			expectedComments:   "job restore-job-test-restore-test-cluster failed: BackoffLimitExceeded",
			expectedBackupType: api.BackupTypeLogical,
			checkCluster: func(t *testing.T, before, after *api.PerconaXtraDBCluster) {
				assert.Equal(t, before.Spec, after.Spec)
				assert.True(t, after.Spec.Pause)
			},
		},
		"running logical restore stays logical when the bucket no longer has the dump": {
			cr: func(cr *api.PerconaXtraDBClusterRestore) {
				backupSourceWithoutType(cr)
				recordedSizes(api.RestoreRestore)(cr)
			},
			cluster:            stoppedCluster,
			storage:            &logicalFakeStorage{},
			extraObjects:       func(t *testing.T) []runtime.Object { return []runtime.Object{restoreJob(t, completeJob)} },
			expectedState:      api.RestoreStartCluster,
			expectedBackupType: api.BackupTypeLogical,
		},
		"starting the cluster unpauses it with the recorded sizes": {
			cr: recordedSizes(api.RestoreStartCluster),
			cluster: func(cluster *api.PerconaXtraDBCluster) {
				stoppedCluster(cluster)
				cluster.Spec.PXC.Size = 1
				cluster.Spec.HAProxy.Size = 0
				cluster.Spec.Unsafe.PXCSize = true
			},
			backupType:         api.BackupTypeLogical,
			storage:            &logicalFakeStorage{},
			expectedState:      api.RestoreStartCluster,
			expectedBackupType: api.BackupTypeLogical,
			checkCluster: func(t *testing.T, before, after *api.PerconaXtraDBCluster) {
				assert.False(t, after.Spec.Pause)
				assert.Equal(t, int32(3), after.Spec.PXC.Size)
				assert.Equal(t, int32(3), after.Spec.HAProxy.Size)
				assert.Equal(t, int32(3), after.Spec.ProxySQL.Size)
				assert.Equal(t, api.UnsafeFlags{}, after.Spec.Unsafe)
			},
		},
		"starting the cluster waits until the cluster is ready": {
			cr: recordedSizes(api.RestoreStartCluster),
			cluster: func(cluster *api.PerconaXtraDBCluster) {
				cluster.Status.Status = api.AppStateInit
				cluster.Status.PXC.Status = api.AppStateInit
			},
			backupType:         api.BackupTypeLogical,
			storage:            &logicalFakeStorage{},
			expectedState:      api.RestoreStartCluster,
			expectedBackupType: api.BackupTypeLogical,
		},
		"starting the cluster succeeds once the cluster is ready": {
			cr:                 recordedSizes(api.RestoreStartCluster),
			backupType:         api.BackupTypeLogical,
			storage:            &logicalFakeStorage{},
			expectedState:      api.RestoreSucceeded,
			expectedBackupType: api.BackupTypeLogical,
		},
		"second restore on the same cluster is rejected while a logical one is running": {
			backupType: api.BackupTypeLogical,
			storage:    &logicalFakeStorage{objects: completeLogicalDump("")},
			extraObjects: func(t *testing.T) []runtime.Object {
				other := newLogicalRestoreTestRestore(t)
				other.Name = "other-restore"
				other.Status.State = api.RestoreRestore
				other.Status.BackupType = api.BackupTypeLogical
				return []runtime.Object{other}
			},
			expectedState:    api.RestoreFailed,
			expectedComments: "unable to continue, concurrent restore job other-restore running now",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()

			cr := newLogicalRestoreTestRestore(t)
			if tt.cr != nil {
				tt.cr(cr)
			}
			cluster := newLogicalRestoreTestCluster(t)
			if tt.cluster != nil {
				tt.cluster(cluster)
			}
			clusterBefore := cluster.DeepCopy()

			objects := []runtime.Object{
				cr,
				cluster,
				testutil.ReadDefaultCRSecret(t, logicalTestCluster+"-secrets", logicalTestNamespace),
			}
			if !tt.noS3Secret {
				objects = append(objects, testutil.ReadDefaultS3Secret(t, logicalTestS3Secret, logicalTestNamespace))
			}
			if cr.Spec.BackupSource == nil {
				objects = append(objects, newLogicalRestoreTestBackup(t, tt.backupType))
			}
			if tt.extraObjects != nil {
				objects = append(objects, tt.extraObjects(t)...)
			}
			hadJob := false
			for _, object := range objects {
				if _, ok := object.(*batchv1.Job); ok {
					hadJob = true
				}
			}

			cl := testutil.BuildFakeClient(objects...)
			r := reconciler(cl)
			r.newStorageClientFunc = newLogicalFakeStorageFunc(tt.storage)

			// the reconciler reports failures through the restore status, so its error is not checked here
			_, _ = r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cr)})

			reconciled := new(api.PerconaXtraDBClusterRestore)
			require.NoError(t, cl.Get(ctx, client.ObjectKeyFromObject(cr), reconciled))
			assert.Equal(t, tt.expectedState, reconciled.Status.State)
			assert.Equal(t, tt.expectedComments, reconciled.Status.Comments)
			assert.Equal(t, tt.expectedBackupType, reconciled.Status.BackupType)

			if tt.expectRecordedSizes {
				assert.Equal(t, clusterBefore.Spec.PXC.Size, reconciled.Status.PXCSize)
				assert.Equal(t, clusterBefore.Spec.HAProxy.Size, reconciled.Status.HAProxySize)
				assert.Equal(t, clusterBefore.Spec.ProxySQL.Size, reconciled.Status.ProxySQLSize)
				assert.Equal(t, clusterBefore.Spec.Unsafe, reconciled.Status.Unsafe)
			}

			clusterAfter := new(api.PerconaXtraDBCluster)
			require.NoError(t, cl.Get(ctx, client.ObjectKeyFromObject(cluster), clusterAfter))
			checkCluster := tt.checkCluster
			if checkCluster == nil {
				checkCluster = clusterUnchanged
			}
			checkCluster(t, clusterBefore, clusterAfter)

			if tt.expectedVolumes != nil {
				pvcs := new(corev1.PersistentVolumeClaimList)
				require.NoError(t, cl.List(ctx, pvcs, client.InNamespace(logicalTestNamespace)))
				names := []string{}
				for _, pvc := range pvcs.Items {
					names = append(names, pvc.Name)
				}
				assert.Equal(t, tt.expectedVolumes, names)
			}

			jobs := new(batchv1.JobList)
			require.NoError(t, cl.List(ctx, jobs, client.InNamespace(logicalTestNamespace)))
			if !tt.expectJob {
				if !hadJob {
					assert.Empty(t, jobs.Items, "no job must be created")
				}
				return
			}

			require.Len(t, jobs.Items, 1)
			job := jobs.Items[0]
			assert.Equal(t, naming.RestoreJobName(cr, false), job.Name)
			podSpec := job.Spec.Template.Spec
			require.Len(t, podSpec.Containers, 1)
			container := podSpec.Containers[0]
			assert.Equal(t, "mysqlsh", container.Name)
			assert.Equal(t, []string{"bash", "/opt/percona/backup/logical-restore.sh"}, container.Command)
			assert.Contains(t, container.Env, corev1.EnvVar{Name: "PXC_HOST", Value: "127.0.0.1"})
			require.Len(t, podSpec.InitContainers, 2)
			assert.Equal(t, "mysqld", podSpec.InitContainers[1].Name)
		})
	}
}

// TestOperatorRestartLogical checks that the operator catches up with
// a logical restore after a restart, in each state of the restore. Each
// state is reconciled twice, as if the operator restarted just before it
// saved the new state, and each reconcile must move the restore forward.
func TestOperatorRestartLogical(t *testing.T) {
	states := []api.RestoreState{
		api.RestoreStarting,
		api.RestoreStopCluster,
		api.RestoreRestore,
		api.RestoreStartCluster,
	}

	tests := map[api.RestoreState]struct {
		expectedState api.RestoreState
	}{
		api.RestoreStarting:     {expectedState: api.RestoreStopCluster},
		api.RestoreStopCluster:  {expectedState: api.RestoreRestore},
		api.RestoreRestore:      {expectedState: api.RestoreStartCluster},
		api.RestoreStartCluster: {expectedState: api.RestoreSucceeded},
	}

	for _, state := range states {
		tt := tests[state]
		t.Run(string(state), func(t *testing.T) {
			ctx := t.Context()

			cr := newLogicalRestoreTestRestore(t)
			cr.Status.State = state
			cr.Status.BackupType = api.BackupTypeLogical
			cluster := newLogicalRestoreTestCluster(t)

			objects := []runtime.Object{
				cr,
				cluster,
				newLogicalRestoreTestBackup(t, api.BackupTypeLogical),
				testutil.ReadDefaultCRSecret(t, logicalTestCluster+"-secrets", logicalTestNamespace),
				testutil.ReadDefaultS3Secret(t, logicalTestS3Secret, logicalTestNamespace),
				&corev1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{
						Name:      logicalTestPXCVolumes[0],
						Namespace: logicalTestNamespace,
						Labels:    statefulset.NewNode(cluster).Labels(),
					},
				},
			}
			if state == api.RestoreRestore {
				// the job the restore is waiting for in this state
				objects = append(objects, &batchv1.Job{
					ObjectMeta: metav1.ObjectMeta{
						Name:      naming.RestoreJobName(cr, false),
						Namespace: logicalTestNamespace,
					},
					Status: batchv1.JobStatus{
						Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}},
					},
				})
			}

			cl := testutil.BuildFakeClient(objects...)
			r := reconciler(cl)
			r.newStorageClientFunc = newLogicalFakeStorageFunc(&logicalFakeStorage{objects: completeLogicalDump("")})
			req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cr)}

			for range 2 {
				_, err := r.Reconcile(ctx, req)
				require.NoError(t, err)

				restore := new(api.PerconaXtraDBClusterRestore)
				require.NoError(t, cl.Get(ctx, req.NamespacedName, restore))
				assert.Equal(t, tt.expectedState, restore.Status.State)
				assert.Empty(t, restore.Status.Comments)

				// the operator restarted just before it saved the new state
				restore.Status.State = state
				require.NoError(t, cl.Status().Update(ctx, restore))
			}

			if state == api.RestoreStopCluster {
				jobs := new(batchv1.JobList)
				require.NoError(t, cl.List(ctx, jobs, client.InNamespace(logicalTestNamespace)))
				assert.Len(t, jobs.Items, 1)
			}
		})
	}
}
