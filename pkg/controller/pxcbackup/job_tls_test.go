package pxcbackup

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/naming"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/xtrabackup"
)

// sidecarCluster is a ready cluster that full backups can be taken from.
func sidecarCluster(crVersion string) *api.PerconaXtraDBCluster {
	cluster := incrCluster(crVersion, true)
	cluster.Spec.InitContainer = api.InitContainerSpec{Image: "init-image", Resources: &corev1.ResourceRequirements{}}
	cluster.Status.Status = api.AppStateReady
	cluster.Status.PXC = api.AppStatus{Size: 3, Ready: 3}
	return cluster
}

func sidecarBackup(state api.PXCBackupState) *api.PerconaXtraDBClusterBackup {
	return fullBackup("full-1", incrBaseDest, 0,
		withState(state), withoutCompletedAt(), withSourcePod(incrBaseSourcePod), withStorageSpec(incrS3Storage()))
}

func suspendedJob(cr *api.PerconaXtraDBClusterBackup, tls bool) *batchv1.Job {
	container := corev1.Container{Name: naming.ContainerNameXtrabackup}
	if tls {
		container.Env = []corev1.EnvVar{{Name: naming.EnvXtrabackupTLSDirs, Value: naming.XtrabackupTLSDirs}}
	}
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:       naming.BackupJobName(cr.Name),
			Namespace:  cr.Namespace,
			Finalizers: []string{naming.FinalizerKeepJob},
		},
		Spec: batchv1.JobSpec{
			Suspend:  ptr.To(true),
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{container}}},
		},
		Status: batchv1.JobStatus{
			Conditions: []batchv1.JobCondition{{Type: batchv1.JobSuspended, Status: corev1.ConditionTrue}},
		},
	}
}

// The operator suspends a job while PXC pods restart. If TLS was turned on or
// off by that restart, the old job can't connect to the sidecar anymore.
func TestResumeJobAfterTLSChange(t *testing.T) {
	tests := map[string]struct {
		jobTLS       bool
		podTLS       bool
		gateDisabled bool
		wantRecreate bool
	}{
		"TLS was turned on":          {podTLS: true, wantRecreate: true},
		"TLS was turned off":         {jobTLS: true, wantRecreate: true},
		"still TLS":                  {jobTLS: true, podTLS: true},
		"still plaintext":            {},
		"the sidecar feature is off": {podTLS: true, gateDisabled: true},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			ctx := contextWithSidecarGate(t, !tt.gateDisabled)
			cluster := sidecarCluster("1.21.0")
			cr := sidecarBackup(api.BackupSuspended)
			r := incrReconciler(t, cluster, cr, suspendedJob(cr, tt.jobTLS), sidecarPod(incrBaseSourcePod, tt.podTLS))

			require.NoError(t, r.resumeJobIfNeeded(ctx, cr, cluster))

			job, err := r.getBackupJob(ctx, cr)
			if !tt.wantRecreate {
				require.NoError(t, err)
				assert.Equal(t, ptr.To(false), job.Spec.Suspend)
				assert.Equal(t, api.BackupStarting, cr.Status.State)
				return
			}
			require.True(t, k8serrors.IsNotFound(err), "the old job is deleted, got %v", err)
			assert.Equal(t, api.BackupSuspended, cr.Status.State)

			// The same reconcile then creates a job that fits the sidecar.
			_, err = r.createBackupJob(ctx, cr, cluster, incrS3Storage())
			require.NoError(t, err)
			job, err = r.getBackupJob(ctx, cr)
			require.NoError(t, err)
			assert.Equal(t, tt.podTLS, xtrabackup.JobUsesTLS(job))
			assert.Nil(t, job.Spec.Suspend)
		})
	}
}

// A scale down can remove the source pod while its backup runs. The job's
// result must still be picked up.
func TestCreateBackupJobWithoutSourcePod(t *testing.T) {
	ctx := contextWithSidecarGate(t, true)

	t.Run("an existing job's result is picked up", func(t *testing.T) {
		cluster := sidecarCluster("1.21.0")
		cr := sidecarBackup(api.BackupRunning)
		failed := suspendedJob(cr, true)
		failed.Spec.Suspend = nil
		failed.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
		r := incrReconciler(t, cluster, cr, failed)

		job, err := r.createBackupJob(ctx, cr, cluster, incrS3Storage())
		require.NoError(t, err)
		require.NoError(t, r.observeBackupJob(ctx, cr, job, cluster))
		assert.Equal(t, api.BackupFailed, cr.Status.State)
	})

	// The job retries a few times and then fails, so the backup ends too.
	for crVersion, wantTLS := range map[string]bool{"1.21.0": true, "1.20.0": false} {
		t.Run("a new job is still created, "+crVersion, func(t *testing.T) {
			cluster := sidecarCluster(crVersion)
			cr := sidecarBackup(api.BackupNew)
			r := incrReconciler(t, []client.Object{cluster, cr}...)

			job, err := r.createBackupJob(ctx, cr, cluster, incrS3Storage())
			require.NoError(t, err)
			assert.Equal(t, wantTLS, xtrabackup.JobUsesTLS(job))
		})
	}
}
