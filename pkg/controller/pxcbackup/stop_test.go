package pxcbackup

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	batchv1 "k8s.io/api/batch/v1"
	coordv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	k8sErrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/naming"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/users"
)

func stopTestJob(bcp *api.PerconaXtraDBClusterBackup) *batchv1.Job {
	return &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
		Name:       naming.BackupJobName(bcp.Name),
		Namespace:  bcp.Namespace,
		Finalizers: []string{naming.FinalizerKeepJob},
	}}
}

func stopTestJobPod(bcp *api.PerconaXtraDBClusterBackup, label string, phase corev1.PodPhase) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "job-pod",
			Namespace: bcp.Namespace,
			Labels:    map[string]string{label: naming.BackupJobName(bcp.Name)},
		},
		Status: corev1.PodStatus{Phase: phase},
	}
}

func stopTestSourcePod(sidecarRunning bool) *corev1.Pod {
	state := corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{}}
	if sidecarRunning {
		state = corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: incrBaseSourcePod, Namespace: incrNamespace},
		Status: corev1.PodStatus{
			Phase:             corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{{Name: "xtrabackup", State: state}},
		},
	}
}

func TestStopBackup(t *testing.T) {
	const jobNameLabel = naming.LabelPerconaBackupJobName

	deletedAgo := func(d time.Duration) backupOption {
		return func(bcp *api.PerconaXtraDBClusterBackup) {
			ts := metav1.NewTime(time.Now().Add(-d))
			bcp.SetDeletionTimestamp(&ts)
		}
	}
	unavailable := status.Error(codes.Unavailable, "down")
	unimplemented := status.Error(codes.Unimplemented, "not implemented")

	tests := map[string]struct {
		state api.PXCBackupState
		opts  []backupOption
		// objects are created next to the backup, its cluster and its secret.
		objects func(bcp *api.PerconaXtraDBClusterBackup) []client.Object
		// uploading makes the sidecar report this backup as its current one.
		uploading      bool
		uploadingOther bool
		sidecarErr     error
		want           bool
		wantErr        bool
		wantJobKept    bool
	}{
		"running job is deleted and waited for": {
			state: api.BackupRunning,
			objects: func(bcp *api.PerconaXtraDBClusterBackup) []client.Object {
				return []client.Object{stopTestJob(bcp)}
			},
			want: false,
		},
		"job is gone but its pod is still running": {
			state: api.BackupRunning,
			objects: func(bcp *api.PerconaXtraDBClusterBackup) []client.Object {
				return []client.Object{stopTestJobPod(bcp, jobNameLabel, corev1.PodRunning)}
			},
			want: false,
		},
		"pod of a cluster below 1.16.0 is still running": {
			state: api.BackupRunning,
			objects: func(bcp *api.PerconaXtraDBClusterBackup) []client.Object {
				return []client.Object{stopTestJobPod(bcp, "job-name", corev1.PodRunning)}
			},
			want: false,
		},
		"job of a failed backup is deleted and waited for": {
			state: api.BackupFailed,
			objects: func(bcp *api.PerconaXtraDBClusterBackup) []client.Object {
				return []client.Object{stopTestJob(bcp)}
			},
			want: false,
		},
		"failed backup waits for its pod too": {
			state: api.BackupFailed,
			objects: func(bcp *api.PerconaXtraDBClusterBackup) []client.Object {
				return []client.Object{stopTestJobPod(bcp, jobNameLabel, corev1.PodRunning)}
			},
			want: false,
		},
		"pod stuck past the timeout is not waited for": {
			state: api.BackupRunning,
			opts:  []backupOption{deletedAgo(2 * stopBackupTimeout)},
			objects: func(bcp *api.PerconaXtraDBClusterBackup) []client.Object {
				return []client.Object{stopTestJobPod(bcp, jobNameLabel, corev1.PodRunning)}
			},
			want: true,
		},
		"finished pod does not hold the deletion": {
			state: api.BackupRunning,
			objects: func(bcp *api.PerconaXtraDBClusterBackup) []client.Object {
				return []client.Object{stopTestJobPod(bcp, jobNameLabel, corev1.PodSucceeded)}
			},
			want: true,
		},
		"backup without a job": {
			state: api.BackupNew,
			want:  true,
		},
		"succeeded backup is not touched": {
			state: api.BackupSucceeded,
			objects: func(bcp *api.PerconaXtraDBClusterBackup) []client.Object {
				return []client.Object{stopTestJob(bcp)}
			},
			want:        true,
			wantJobKept: true,
		},
		"sidecar is still uploading this backup": {
			state: api.BackupRunning,
			opts:  []backupOption{withSourcePod(incrBaseSourcePod)},
			objects: func(*api.PerconaXtraDBClusterBackup) []client.Object {
				return []client.Object{stopTestSourcePod(true)}
			},
			uploading: true,
			want:      false,
		},
		"a confirmed upload is waited for past the timeout": {
			state: api.BackupRunning,
			opts:  []backupOption{withSourcePod(incrBaseSourcePod), deletedAgo(2 * stopBackupTimeout)},
			objects: func(*api.PerconaXtraDBClusterBackup) []client.Object {
				return []client.Object{stopTestSourcePod(true)}
			},
			uploading: true,
			want:      false,
		},
		"sidecar is uploading another backup": {
			state: api.BackupRunning,
			opts:  []backupOption{withSourcePod(incrBaseSourcePod)},
			objects: func(*api.PerconaXtraDBClusterBackup) []client.Object {
				return []client.Object{stopTestSourcePod(true)}
			},
			uploadingOther: true,
			want:           true,
		},
		"sidecar is idle": {
			state: api.BackupRunning,
			opts:  []backupOption{withSourcePod(incrBaseSourcePod)},
			objects: func(*api.PerconaXtraDBClusterBackup) []client.Object {
				return []client.Object{stopTestSourcePod(true)}
			},
			want: true,
		},
		"sidecar is too old to tell": {
			state: api.BackupRunning,
			opts:  []backupOption{withSourcePod(incrBaseSourcePod)},
			objects: func(*api.PerconaXtraDBClusterBackup) []client.Object {
				return []client.Object{stopTestSourcePod(true)}
			},
			sidecarErr: unimplemented,
			wantErr:    true,
		},
		"sidecar is too old to tell past the timeout": {
			state: api.BackupRunning,
			opts:  []backupOption{withSourcePod(incrBaseSourcePod), deletedAgo(2 * stopBackupTimeout)},
			objects: func(*api.PerconaXtraDBClusterBackup) []client.Object {
				return []client.Object{stopTestSourcePod(true)}
			},
			sidecarErr: unimplemented,
			want:       true,
		},
		"backup failed before it got a destination": {
			state: api.BackupFailed,
			opts: []backupOption{withSourcePod(incrBaseSourcePod), func(bcp *api.PerconaXtraDBClusterBackup) {
				bcp.Status.Destination = ""
			}},
			objects: func(*api.PerconaXtraDBClusterBackup) []client.Object {
				return []client.Object{stopTestSourcePod(true)}
			},
			want: true,
		},
		"sidecar doesn't answer": {
			state: api.BackupRunning,
			opts:  []backupOption{withSourcePod(incrBaseSourcePod)},
			objects: func(*api.PerconaXtraDBClusterBackup) []client.Object {
				return []client.Object{stopTestSourcePod(true)}
			},
			sidecarErr: unavailable,
			wantErr:    true,
		},
		"sidecar doesn't answer past the timeout": {
			state: api.BackupRunning,
			opts:  []backupOption{withSourcePod(incrBaseSourcePod), deletedAgo(2 * stopBackupTimeout)},
			objects: func(*api.PerconaXtraDBClusterBackup) []client.Object {
				return []client.Object{stopTestSourcePod(true)}
			},
			sidecarErr: unavailable,
			want:       true,
		},
		"sidecar container is not running": {
			state: api.BackupRunning,
			opts:  []backupOption{withSourcePod(incrBaseSourcePod)},
			objects: func(*api.PerconaXtraDBClusterBackup) []client.Object {
				return []client.Object{stopTestSourcePod(false)}
			},
			sidecarErr: unavailable,
			want:       true,
		},
		"source pod is gone": {
			state:      api.BackupRunning,
			opts:       []backupOption{withSourcePod(incrBaseSourcePod)},
			sidecarErr: unavailable,
			want:       true,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			opts := append([]backupOption{withDeletionTimestamp(), deletedAgo(time.Second)}, tt.opts...)
			bcp := incrementalBackup("incr-1", tt.state, 1, opts...)

			cluster := incrCluster("1.21.0", false)
			objs := []client.Object{bcp, cluster, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: naming.InternalSecretName(cluster), Namespace: incrNamespace},
				Data:       map[string][]byte{users.Xtrabackup: []byte("pass")},
			}}
			if tt.objects != nil {
				objs = append(objs, tt.objects(bcp)...)
			}
			r := incrReconciler(t, objs...)

			sidecar := &stubSidecar{err: tt.sidecarErr}
			if tt.uploading {
				sidecar.uploading = bcp.Status.Destination.PathWithoutBucket()
			}
			if tt.uploadingOther {
				sidecar.uploading = "prefix/another-backup"
			}
			r.newXtrabackupClientFunc = stubSidecarFunc(sidecar)

			stopped, err := r.stopBackup(t.Context(), bcp)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.want, stopped)

			err = r.client.Get(t.Context(), client.ObjectKeyFromObject(stopTestJob(bcp)), new(batchv1.Job))
			if tt.wantJobKept {
				require.NoError(t, err)
			} else {
				assert.True(t, k8sErrors.IsNotFound(err), "the job must be gone, got %v", err)
			}
		})
	}
}

// TestRunBackupFinalizersStopsBackup covers that the backup's data and lock are
// left alone until the backup has stopped.
func TestRunBackupFinalizersStopsBackup(t *testing.T) {
	finalizers := []string{naming.FinalizerReleaseLock, naming.FinalizerDeleteBackup}

	tests := map[string]struct {
		podPhase       corev1.PodPhase
		wantFinalizers []string
		// wantKept means that the data and the lock are still there.
		wantKept bool
	}{
		"still running": {
			podPhase:       corev1.PodRunning,
			wantFinalizers: finalizers,
			wantKept:       true,
		},
		"stopped": {
			podPhase: corev1.PodFailed,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			bcp, pvc := pvcBackup("full-1", withBackupType(api.BackupTypeFull), withState(api.BackupRunning),
				func(bcp *api.PerconaXtraDBClusterBackup) {
					now := metav1.Now()
					bcp.SetDeletionTimestamp(&now)
					bcp.SetFinalizers(finalizers)
				})

			lease := &coordv1.Lease{
				ObjectMeta: metav1.ObjectMeta{Name: naming.BackupLeaseName(bcp.Spec.PXCCluster), Namespace: bcp.Namespace},
				Spec:       coordv1.LeaseSpec{HolderIdentity: ptr.To(naming.BackupHolderId(bcp))},
			}

			r := incrReconciler(t, bcp, pvc, lease, stopTestJobPod(bcp, naming.LabelPerconaBackupJobName, tt.podPhase))
			r.chLimit = make(chan struct{}, 1)
			r.bcpDeleteInProgress = new(sync.Map)
			r.chLimit <- struct{}{}

			cr := new(api.PerconaXtraDBClusterBackup)
			require.NoError(t, r.client.Get(t.Context(), client.ObjectKeyFromObject(bcp), cr))
			r.runBackupFinalizers(t.Context(), cr)

			got := new(api.PerconaXtraDBClusterBackup)
			err := r.client.Get(t.Context(), client.ObjectKeyFromObject(bcp), got)
			require.NoError(t, client.IgnoreNotFound(err))
			assert.Equal(t, tt.wantFinalizers, got.GetFinalizers())

			for _, obj := range []client.Object{pvc, lease} {
				err := r.client.Get(t.Context(), client.ObjectKeyFromObject(obj), obj)
				if tt.wantKept {
					require.NoError(t, err)
				} else {
					assert.True(t, k8sErrors.IsNotFound(err), "%T must be deleted, got %v", obj, err)
				}
			}
		})
	}
}
