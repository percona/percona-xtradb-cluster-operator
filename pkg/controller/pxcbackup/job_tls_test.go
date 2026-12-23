package pxcbackup

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	api "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/naming"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/version"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/xtrabackup"
)

func sidecarCluster(crVersion string) *api.PerconaXtraDBCluster {
	cluster := incrCluster(crVersion, true)
	cluster.Spec.InitContainer = api.InitContainerSpec{Image: "init-image", Resources: &corev1.ResourceRequirements{}}
	cluster.Status.Status = api.AppStateReady
	cluster.Status.PXC = api.AppStatus{Size: 3, Ready: 3}
	return cluster
}

// reconcilableCluster also passes the defaults check in Reconcile.
func reconcilableCluster() *api.PerconaXtraDBCluster {
	cluster := sidecarCluster("1.21.0")
	cluster.Spec.SecretsName = "cluster1-secrets"
	cluster.Spec.PXC.Image = "pxc-image"
	cluster.Spec.PXC.Size = 3
	cluster.Spec.PXC.VolumeSpec = &api.VolumeSpec{EmptyDir: &corev1.EmptyDirVolumeSource{}}
	cluster.Spec.HAProxy = &api.HAProxySpec{PodSpec: api.PodSpec{Enabled: true, Size: 3, Image: "haproxy-image"}}
	cluster.Spec.Backup.Image = "backup-image"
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
			cr := sidecarBackup(api.BackupRunning)
			r := incrReconciler(t, cluster, cr, suspendedJob(cr, tt.jobTLS), sidecarPod(incrBaseSourcePod, tt.podTLS))

			deleted, err := r.resumeJobIfNeeded(ctx, cr, cluster)
			require.NoError(t, err)
			assert.Equal(t, tt.wantRecreate, deleted)

			job, err := r.getBackupJob(ctx, cr)
			if !tt.wantRecreate {
				require.NoError(t, err)
				assert.Equal(t, ptr.To(false), job.Spec.Suspend)
				assert.Equal(t, api.BackupStarting, cr.Status.State)
				return
			}
			require.True(t, k8serrors.IsNotFound(err), "the old job is deleted, got %v", err)
			assert.Equal(t, api.BackupSuspended, cr.Status.State)

			// The next reconcile then creates a job that fits the sidecar.
			_, err = r.createBackupJob(ctx, cr, cluster, incrS3Storage())
			require.NoError(t, err)
			job, err = r.getBackupJob(ctx, cr)
			require.NoError(t, err)
			assert.Equal(t, tt.podTLS, xtrabackup.JobUsesTLS(job))
			assert.Nil(t, job.Spec.Suspend)
		})
	}
}

// Right after the old job is deleted, the cache still returns it. That copy
// must not be taken for a live job.
func TestReconcileRecreatesJobWithStaleCache(t *testing.T) {
	ctx := contextWithSidecarGate(t, true)
	cr := sidecarBackup(api.BackupSuspended)
	cr.Spec.RunningDeadlineSeconds = ptr.To(int64(3600))
	oldJob := suspendedJob(cr, false)
	r := incrReconciler(t, reconcilableCluster(), cr, oldJob, sidecarPod(incrBaseSourcePod, true))
	r.serverVersion = &version.ServerVersion{Platform: version.PlatformKubernetes}

	stale := false
	r.client = interceptor.NewClient(r.client.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if job, ok := obj.(*batchv1.Job); ok && stale {
				oldJob.DeepCopyInto(job)
				return nil
			}
			return cl.Get(ctx, key, obj, opts...)
		},
		Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			stale = true
			return cl.Delete(ctx, obj, opts...)
		},
	})
	key := client.ObjectKeyFromObject(cr)
	state := func() api.PXCBackupState {
		got := new(api.PerconaXtraDBClusterBackup)
		require.NoError(t, r.client.Get(ctx, key, got))
		return got.Status.State
	}

	_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
	require.NoError(t, err)
	require.True(t, stale, "the old job is deleted")
	assert.Equal(t, api.BackupSuspended, state())

	stale = false
	_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
	require.NoError(t, err)
	assert.Equal(t, api.BackupStarting, state())
	job, err := r.getBackupJob(ctx, cr)
	require.NoError(t, err)
	assert.True(t, xtrabackup.JobUsesTLS(job))
}

// A scale down can remove the source pod while its backup runs. The job's
// result must still be picked up. An incremental backup asks the sidecar for
// its start LSN before the job is created, so it notices a missing pod first.
func TestReconcileExistingJobWithoutSourcePod(t *testing.T) {
	ctx := contextWithSidecarGate(t, true)
	cluster := reconcilableCluster()
	cr := incrementalBackup("incr-1", api.BackupRunning, 1, withoutCompletedAt(), withSourcePod(incrBaseSourcePod))
	job := suspendedJob(cr, true)
	job.Spec.Suspend = nil
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
	r := incrReconciler(t, cluster, cr, job)
	r.serverVersion = &version.ServerVersion{Platform: version.PlatformKubernetes}

	key := client.ObjectKeyFromObject(cr)
	_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
	require.NoError(t, err)

	got := new(api.PerconaXtraDBClusterBackup)
	require.NoError(t, r.client.Get(ctx, key, got))
	assert.Equal(t, api.BackupFailed, got.Status.State)
	assert.Empty(t, got.Status.Error, "failed because of the job, not the lookup")
}

// The job retries a few times and then fails, so the backup ends too.
func TestCreateBackupJobWithoutSourcePod(t *testing.T) {
	ctx := contextWithSidecarGate(t, true)

	for crVersion, wantTLS := range map[string]bool{"1.21.0": true, "1.20.0": false} {
		t.Run(crVersion, func(t *testing.T) {
			cluster := sidecarCluster(crVersion)
			cr := sidecarBackup(api.BackupNew)
			r := incrReconciler(t, cluster, cr)

			job, err := r.createBackupJob(ctx, cr, cluster, incrS3Storage())
			require.NoError(t, err)
			assert.Equal(t, wantTLS, xtrabackup.JobUsesTLS(job))
		})
	}
}
