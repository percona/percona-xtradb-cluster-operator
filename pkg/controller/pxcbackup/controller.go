package pxcbackup

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pkg/errors"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	k8sErrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	k8sretry "k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/percona/percona-xtradb-cluster-operator/clientcmd"
	api "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/features"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/k8s"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/naming"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/app/binlogcollector"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/backup"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/backup/storage"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/users"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/version"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/xtrabackup"
	xbscapi "github.com/percona/percona-xtradb-cluster-operator/pkg/xtrabackup/api"
)

// Add creates a new PerconaXtraDBClusterBackup Controller and adds it to the Manager. The Manager will set fields on the Controller
// and Start it when the Manager is Started.
func Add(ctx context.Context, mgr manager.Manager) error {
	r, err := newReconciler(ctx, mgr)
	if err != nil {
		return err
	}

	return add(mgr, r)
}

// newReconciler returns a new reconcile.Reconciler
func newReconciler(ctx context.Context, mgr manager.Manager) (reconcile.Reconciler, error) {
	sv, err := version.Server(ctx)
	if err != nil {
		return nil, errors.Wrap(err, "get version")
	}

	limit := 10

	envLimStr := os.Getenv("S3_WORKERS_LIMIT")
	if envLimStr != "" {
		envLim, err := strconv.Atoi(envLimStr)
		if err != nil || envLim <= 0 {
			return nil, errors.Wrapf(err, "invalid S3_WORKERS_LIMIT value (%s), should be positive int", envLimStr)
		}

		limit = envLim
	}

	cli, err := clientcmd.NewClient()
	if err != nil {
		return nil, errors.Wrap(err, "create clientcmd")
	}

	return &ReconcilePerconaXtraDBClusterBackup{
		client:                  mgr.GetClient(),
		scheme:                  mgr.GetScheme(),
		serverVersion:           sv,
		clientcmd:               cli,
		chLimit:                 make(chan struct{}, limit),
		bcpDeleteInProgress:     new(sync.Map),
		newXtrabackupClientFunc: xtrabackup.NewClient,
	}, nil
}

// add adds a new Controller to mgr with r as the reconcile.Reconciler
func add(mgr manager.Manager, r reconcile.Reconciler) error {
	return builder.ControllerManagedBy(mgr).
		Named("pxcbackup-controller").
		For(&api.PerconaXtraDBClusterBackup{}).
		Complete(r)
}

var _ reconcile.Reconciler = &ReconcilePerconaXtraDBClusterBackup{}

// ReconcilePerconaXtraDBClusterBackup reconciles a PerconaXtraDBClusterBackup object
type ReconcilePerconaXtraDBClusterBackup struct {
	// This client, initialized using mgr.Client() above, is a split client
	// that reads objects from the cache and writes to the apiserver
	client client.Client
	scheme *runtime.Scheme

	serverVersion           *version.ServerVersion
	clientcmd               clientcmd.Client
	chLimit                 chan struct{}
	bcpDeleteInProgress     *sync.Map
	newXtrabackupClientFunc xtrabackup.NewClientFunc
}

// Reconcile reads that state of the cluster for a PerconaXtraDBClusterBackup object and makes changes based on the state read
// and what is in the PerconaXtraDBClusterBackup.Spec
// Note:
// The Controller will requeue the Request to be processed again if the returned error is non-nil or
// Result.Requeue is true, otherwise upon completion it will remove the work from the queue.
func (r *ReconcilePerconaXtraDBClusterBackup) Reconcile(
	ctx context.Context,
	request reconcile.Request,
) (rr reconcile.Result, err error) {
	log := logf.FromContext(ctx)

	rr = reconcile.Result{
		RequeueAfter: time.Second * 5,
	}

	// Fetch the PerconaXtraDBClusterBackup instance
	cr := &api.PerconaXtraDBClusterBackup{}
	err = r.client.Get(ctx, request.NamespacedName, cr)
	if err != nil {
		if k8sErrors.IsNotFound(err) {
			// Request object not found, could have been deleted after reconcile request.
			// Owned objects are automatically garbage collected. For additional cleanup logic use finalizers.
			// Return and don't requeue
			return rr, nil
		}
		// Error reading the object - requeue the request.
		return reconcile.Result{}, err
	}

	observed := cr.Status.DeepCopy() // capture status before reconcile, so writeStatus can be skipped when it doesn't change
	defer func() {
		if wErr := r.writeStatus(ctx, cr, observed); wErr != nil && err == nil {
			err = wErr
		}
	}()

	err = r.tryRunBackupFinalizers(ctx, cr)
	if err != nil {
		return reconcile.Result{}, errors.Wrap(err, "run finalizers")
	}

	if cr.Status.State.IsTerminal() {
		if err := r.releaseBackupLease(ctx, cr); err != nil {
			return reconcile.Result{}, err
		}

		if err := r.runJobFinalizers(ctx, cr); err != nil {
			return reconcile.Result{}, errors.Wrap(err, "run finalizers")
		}

		if len(cr.GetFinalizers()) > 0 {
			return rr, nil
		}

		return reconcile.Result{}, nil
	}

	if cr.DeletionTimestamp != nil {
		return rr, nil
	}

	cluster, err := r.getCluster(ctx, cr)
	if err != nil {
		return reconcile.Result{}, errors.Wrap(err, "get cluster")
	}

	log = log.WithValues("cluster", cluster.Name)

	storage, ok := cluster.Spec.Backup.Storages[cr.Spec.StorageName]
	if !ok {
		err := errors.Errorf("storage %s doesn't exist", cr.Spec.StorageName)

		setFailedStatus(cr, err)

		return reconcile.Result{}, err
	}

	// TODO: implement support
	if storage.Type == api.BackupStorageFilesystem && features.Enabled(ctx, features.XtrabackupSidecar) {
		err := fmt.Errorf("pvc backups are not supported when '%s' feature flag is enabled", features.XtrabackupSidecar)

		setFailedStatus(cr, err)
		return reconcile.Result{}, err
	}

	err = cluster.CheckNSetDefaults(r.serverVersion, log)
	if err != nil {
		err := errors.Wrap(err, "wrong PXC options")

		setFailedStatus(cr, err)

		return reconcile.Result{}, err
	}

	if cluster.Spec.Backup == nil {
		err := errors.New("a backup image should be set in the PXC config")

		setFailedStatus(cr, err)

		return reconcile.Result{}, err
	}

	if cluster.CompareVersionWith("1.21.0") >= 0 && cr.Status.State == api.BackupNew {
		if err := validateBackupOptions(cr, storage); err != nil {
			err = errors.Wrap(err, "validate backup container options")

			setFailedStatus(cr, err)

			return reconcile.Result{}, err
		}
	}

	err = r.ensureFinalizers(ctx, cluster, cr)
	if err != nil {
		return reconcile.Result{}, errors.Wrap(err, "ensure finalizers")
	}

	if cr.Status.Type == "" {
		cr.Status.Type = api.BackupTypeFull
		if cr.Spec.Type != "" {
			cr.Status.Type = cr.Spec.Type
		}
	}

	if err := validateIncrementalBackup(ctx, cr, cluster, storage); err != nil {
		setFailedStatus(cr, err)

		return reconcile.Result{}, err
	}

	if err := r.checkDeadlines(ctx, cluster, cr); err != nil {
		// There was an error with checking the deadline itself, we must retry.
		if !errors.Is(err, errDeadlineExceeded) {
			return reconcile.Result{}, errors.Wrap(err, "check deadlines")
		}
		// If a deadline was exceeded, we must set the status to failed so the backup can stop.
		setFailedStatus(cr, err)

		if errors.Is(err, errSuspendedDeadlineExceeded) {
			log.Info("cleaning up suspended backup job")
			if err := r.cleanUpJob(ctx, cluster, cr); err != nil {
				return reconcile.Result{}, errors.Wrap(err, "clean up suspended job")
			}
		}

		if errors.Is(err, errRunningDeadlineExceeded) {
			log.Info("running deadline exceeded, deleting the job and its pods")
			if err := r.cleanUpJob(ctx, cluster, cr); err != nil {
				return reconcile.Result{}, errors.Wrap(err, "clean up running deadline exceeded job")
			}
		}
		return reconcile.Result{}, nil
	}

	jobDeleted, err := r.reconcileBackupJob(ctx, cr, cluster)
	if err != nil {
		return reconcile.Result{}, errors.Wrap(err, "reconcile backup job")
	}
	if jobDeleted {
		// The cache can still have the deleted job, don't take it for a live one.
		return rr, nil
	}

	if err := cluster.CanBackup(); err != nil {
		log.Info("Cluster is not ready for backup", "reason", err.Error())

		return rr, nil
	}

	log = log.WithValues("storage", cr.Spec.StorageName)

	log.V(1).Info("Check if this backup must hold the backup lock",
		"needsLease", backupNeedsLease(cr, cluster),
		"allowParallel", cluster.Spec.Backup.GetAllowParallel(),
		"type", cr.GetType())
	if cr.Status.State == api.BackupNew && backupNeedsLease(cr, cluster) {
		lease, err := k8s.AcquireLease(ctx, r.client,
			naming.BackupLeaseName(cluster.Name), cr.Namespace, naming.BackupHolderId(cr),
			r.backupLeaseHolderStale(cr.Namespace))
		if err != nil {
			return reconcile.Result{}, errors.Wrap(err, "acquire backup lock")
		}

		if lease.Spec.HolderIdentity != nil && *lease.Spec.HolderIdentity != naming.BackupHolderId(cr) {
			log.Info("Another backup is holding the lock", "holder", *lease.Spec.HolderIdentity)

			return rr, nil
		}
	}

	if err := r.prepareStatus(ctx, cr, cluster, storage, observed); err != nil {
		err = errors.Wrap(err, "prepare backup")

		setFailedStatus(cr, err)

		return reconcile.Result{}, err
	}

	job, err := r.getBackupJob(ctx, cr)
	if client.IgnoreNotFound(err) != nil {
		return reconcile.Result{}, errors.Wrap(err, "get backup job")
	}
	if k8sErrors.IsNotFound(err) {
		job, err = r.createBackupJob(ctx, cr, cluster, storage)
	}
	if err != nil {
		// A incremental backup blocks the whole chain, so retry where necessary.
		retry, err := retryBackupJob(cr, err, time.Now())
		if retry {
			log.Info("Could not prepare the backup job, retrying", "reason", err.Error())
			return rr, nil
		}

		err = errors.Wrap(err, "create backup job")
		setFailedStatus(cr, err)
		return reconcile.Result{}, err
	}
	clearSidecarWaits(cr, nil)

	if err := r.observeBackupJob(ctx, cr, job, cluster); err != nil {
		return reconcile.Result{}, err
	}

	return rr, nil
}

func (r *ReconcilePerconaXtraDBClusterBackup) prepareStatus(
	ctx context.Context,
	cr *api.PerconaXtraDBClusterBackup,
	cluster *api.PerconaXtraDBCluster,
	storage *api.BackupStorageSpec,
	observed *api.PXCBackupStatus,
) error {
	if err := r.setIncrementalBase(ctx, cr, cluster, storage); err != nil {
		return errors.Wrap(err, "set incremental base backup annotation")
	}

	if cr.Status.StorageType == "" {
		cr.Status.StorageName = cr.Spec.StorageName
		cr.Status.S3 = storage.S3
		cr.Status.Azure = storage.Azure
		cr.Status.StorageType = storage.Type
		cr.Status.VerifyTLS = storage.VerifyTLS
		cr.Status.Image = cluster.Spec.Backup.Image
		cr.Status.SSLSecretName = cluster.Spec.PXC.SSLSecretName
		cr.Status.SSLInternalSecretName = cluster.Spec.PXC.SSLInternalSecretName
		cr.Status.VaultSecretName = cluster.Spec.PXC.VaultSecretName
	}

	if features.Enabled(ctx, features.XtrabackupSidecar) && cr.Status.SourcePod == "" {
		node, err := backup.GetNodeForBackup(ctx, r.client, cluster, cr)
		if err != nil {
			return errors.Wrap(err, "resolve backup source node")
		}
		cr.Status.SourcePod = node.Pod
	}

	if cr.Status.Destination == "" {
		var pvc *corev1.PersistentVolumeClaim
		if storage.Type == api.BackupStorageFilesystem {
			pvc = backup.NewPVC(cr, cluster)
			pvc.Spec = *storage.Volume.PersistentVolumeClaim
			cr.Status.SetFsPvcFromPVC(pvc)
		}

		if err := setBackupDestination(cr, storage, pvc, time.Now()); err != nil {
			return errors.Wrap(err, "set backup destination")
		}
	}

	if err := r.writeStatus(ctx, cr, observed); err != nil {
		return errors.Wrap(err, "persist the prepared backup")
	}

	return nil
}

// createBackupJob builds and creates the backup Job from what prepareBackup
// already decided. It must not resolve or record anything itself.
func (r *ReconcilePerconaXtraDBClusterBackup) createBackupJob(
	ctx context.Context,
	cr *api.PerconaXtraDBClusterBackup,
	cluster *api.PerconaXtraDBCluster,
	storage *api.BackupStorageSpec,
) (*batchv1.Job, error) {
	log := logf.FromContext(ctx)

	bcp := backup.New(cluster)
	job := bcp.Job(cr, cluster)
	initImage, err := k8s.GetInitImage(ctx, cluster, r.client)
	if err != nil {
		return nil, errors.Wrap(err, "failed to get initImage")
	}

	var pvc *corev1.PersistentVolumeClaim
	if storage.Type == api.BackupStorageFilesystem {
		pvc = backup.NewPVC(cr, cluster)
		pvc.Spec = *storage.Volume.PersistentVolumeClaim
	}

	incrementalLSN, err := r.incrementalStartLSN(ctx, cr, cluster)
	if err != nil {
		return nil, errors.Wrap(err, "resolve where the incremental backup starts")
	}

	xtrabackupEnabled := features.Enabled(ctx, features.XtrabackupSidecar)
	getJobSpec := func() (batchv1.JobSpec, error) {
		if xtrabackupEnabled {
			// Returns the node recorded by prepareBackup; it selects nothing.
			node, err := backup.GetNodeForBackup(ctx, r.client, cluster, cr)
			if err != nil {
				return batchv1.JobSpec{}, errors.Wrap(err, "failed to get primary pod dns name")
			}
			if cluster.CompareVersionWith("1.21.0") >= 0 && cr.Status.State == api.BackupNew {
				if err := r.preflightDefaultsFile(ctx, cr, storage, node.FQDN); err != nil {
					return batchv1.JobSpec{}, err
				}
			}
			sidecarTLS, err := xtrabackup.SidecarServesTLS(ctx, r.client, cluster, node.Pod)
			if err != nil {
				return batchv1.JobSpec{}, errors.Wrapf(errTransient, "check the xtrabackup sidecar on %s: %v", node.Pod, err)
			}
			return xtrabackup.JobSpec(cr, cluster, job, initImage, node.FQDN, sidecarTLS, incrementalLSN)
		}
		return bcp.JobSpec(cr.Spec, cluster, job, initImage)
	}

	job.Spec, err = getJobSpec()
	if err != nil {
		return nil, fmt.Errorf("failed to get job spec: %w (xtrabackup enabled: %t)", err, xtrabackupEnabled)
	}

	switch storage.Type {
	case api.BackupStorageFilesystem:
		// Check if this PVC already exists
		err = r.client.Get(ctx, types.NamespacedName{Name: pvc.Name, Namespace: pvc.Namespace}, pvc)
		if err != nil && k8sErrors.IsNotFound(err) {
			log.Info("Creating a new volume for backup", "Namespace", pvc.Namespace, "Name", pvc.Name)
			err = r.client.Create(ctx, pvc)
			if err != nil {
				return nil, errors.Wrap(err, "create backup pvc")
			}
		} else if err != nil {
			return nil, errors.Wrap(err, "get backup pvc")
		}

		err := backup.SetStoragePVC(ctx, &job.Spec, cr, pvc.Name)
		if err != nil {
			return nil, errors.Wrap(err, "set storage FS")
		}

	case api.BackupStorageS3:
		if storage.S3 == nil {
			return nil, errors.New("s3 storage is not specified")
		}

		if err := backup.SetStorageS3(ctx, &job.Spec, cr); err != nil {
			return nil, errors.Wrap(err, "set storage FS")
		}
	case api.BackupStorageAzure:
		if storage.Azure == nil {
			return nil, errors.New("azure storage is not specified")
		}

		err := backup.SetStorageAzure(ctx, &job.Spec, cr)
		if err != nil {
			return nil, errors.Wrap(err, "set storage FS for Azure")
		}
	}

	if xtrabackupEnabled {
		job.Spec.Template.Spec.Containers[0].Env = append(job.Spec.Template.Spec.Containers[0].Env, corev1.EnvVar{
			Name:  "BACKUP_DEST",
			Value: cr.Status.Destination.PathWithoutBucket(),
		})
	}

	// Set PerconaXtraDBClusterBackup instance as the owner and controller
	if err := k8s.SetControllerReference(cr, job, r.scheme); err != nil {
		return nil, errors.Wrap(err, "job/setControllerReference")
	}

	if err := r.client.Create(ctx, job); err != nil {
		if k8sErrors.IsAlreadyExists(err) {
			if err := r.client.Get(ctx, client.ObjectKeyFromObject(job), job); err != nil {
				return nil, errors.Wrap(err, "get backup job")
			}
			return job, nil
		}
		return nil, errors.Wrap(err, "create backup job")
	}
	log.Info("Created a new backup job", "namespace", job.Namespace, "name", job.Name)

	return job, nil
}

func validateIncrementalBackup(
	ctx context.Context,
	cr *api.PerconaXtraDBClusterBackup,
	cluster *api.PerconaXtraDBCluster,
	storage *api.BackupStorageSpec,
) error {
	if cr.GetType() != api.BackupTypeIncremental {
		return nil
	}

	if cluster.CompareVersionWith("1.21.0") < 0 {
		return errors.Errorf("incremental backups require crVersion 1.21.0 or newer, this cluster is on %s", cluster.Spec.CRVersion)
	}

	if !features.Enabled(ctx, features.XtrabackupSidecar) {
		return errors.Errorf("incremental backups require the '%s' feature gate to be enabled", features.XtrabackupSidecar)
	}

	switch storage.Type {
	case api.BackupStorageS3, api.BackupStorageAzure:
	default:
		return errors.Errorf("incremental backups are not supported on storage %q of type %q, only s3 and azure storages can hold a backup chain",
			cr.Spec.StorageName, storage.Type)
	}

	return nil
}

func backupNeedsLease(cr *api.PerconaXtraDBClusterBackup, cluster *api.PerconaXtraDBCluster) bool {
	return cr.GetType() == api.BackupTypeIncremental || !cluster.Spec.Backup.GetAllowParallel()
}

func (r *ReconcilePerconaXtraDBClusterBackup) resolveBaseForChain(
	ctx context.Context,
	cr *api.PerconaXtraDBClusterBackup,
	cluster *api.PerconaXtraDBCluster,
	storage *api.BackupStorageSpec,
) (*api.PerconaXtraDBClusterBackup, error) {
	leaf := cr.GetAnnotations()[naming.AnnotationBaseBackupName]
	if leaf == "" {
		return backup.ResolveIncrementalBase(ctx, r.client, cr, cluster, storage)
	}

	base, err := backup.GetBackupByDestinationLeaf(ctx, r.client, cluster, storage, leaf)
	if err != nil {
		return nil, errors.Wrapf(err, "get the base %q already recorded for backup %s/%s",
			leaf, cr.GetNamespace(), cr.GetName())
	}

	return base, nil
}

func (r *ReconcilePerconaXtraDBClusterBackup) setIncrementalBase(
	ctx context.Context,
	cr *api.PerconaXtraDBClusterBackup,
	cluster *api.PerconaXtraDBCluster,
	storage *api.BackupStorageSpec,
) error {
	if cr.GetType() != api.BackupTypeIncremental {
		return nil
	}

	if _, ok := cr.GetAnnotations()[naming.AnnotationBaseBackupName]; ok && cr.Status.SourcePod != "" {
		return nil
	}

	base, err := r.resolveBaseForChain(ctx, cr, cluster, storage)
	if err != nil {
		return errors.Wrap(err, "resolve incremental base backup")
	}

	if cr.Spec.SourcePod == "" && base.Status.SourcePod == "" {
		return errors.Errorf("base backup %s/%s source cannot be known, specify spec.sourcePod",
			base.GetNamespace(), base.GetName())
	}

	// Incrementals need to be pinned to the same source
	if base.Status.SourcePod != "" {
		cr.Spec.SourcePod = base.Status.SourcePod
	}

	baseName := base.Status.Destination.BackupName()
	if baseName == "" {
		return errors.Errorf("base backup %s/%s has no destination recorded", base.GetNamespace(), base.GetName())
	}

	if err := k8sretry.RetryOnConflict(k8sretry.DefaultRetry, func() error {
		updated := new(api.PerconaXtraDBClusterBackup)
		if err := r.client.Get(ctx, client.ObjectKeyFromObject(cr), updated); err != nil {
			return errors.Wrap(err, "get backup")
		}

		annotations := updated.GetAnnotations()
		if annotations == nil {
			annotations = make(map[string]string)
		}

		if _, ok := annotations[naming.AnnotationBaseBackupName]; !ok {
			annotations[naming.AnnotationBaseBackupName] = baseName
			updated.SetAnnotations(annotations)

			if err := r.client.Update(ctx, updated); err != nil {
				return err
			}
		}

		cr.ObjectMeta = *updated.ObjectMeta.DeepCopy()
		return nil
	}); err != nil {
		return errors.Wrap(err, "update backup annotations")
	}

	logf.FromContext(ctx).Info("Resolved the base of the incremental backup",
		"namespace", cr.Namespace, "name", cr.Name, "baseBackup", base.GetName(), "baseDestination", baseName)

	return nil
}

var errTransient = errors.New("could not be reached")

// errPasswordMismatch means the sidecar has another xtrabackup password than
// the operator. It clears up on its own after a password change, since the
// sidecar picks the new one up a bit later, so it's retried for a while.
var errPasswordMismatch = errors.New("the xtrabackup sidecar has another password")

// errCertificate can clear up on its own too: after a certificate is renewed,
// the operator sees the new CA a bit before the sidecar gets its certificate.
var errCertificate = errors.New("the certificate of the xtrabackup sidecar can't be verified")

const sidecarWaitTimeout = 5 * time.Minute

// sidecarWait is an error that is retried until sidecarWaitTimeout.
type sidecarWait struct {
	err       error
	condition string
	reason    string
	message   string
	// failure is what the backup fails with after the timeout.
	failure string
}

var sidecarWaits = []sidecarWait{
	{
		err:       errPasswordMismatch,
		condition: api.BackupConditionPasswordMismatch,
		reason:    "SidecarHasAnotherPassword",
		message:   "waiting for the xtrabackup sidecar to pick up the xtrabackup password",
		failure: "the sidecar still has another xtrabackup password after %s; " +
			"once the cluster has settled on one password, delete this backup and create a new one",
	},
	{
		err:       errCertificate,
		condition: api.BackupConditionCertificateInvalid,
		reason:    "SidecarCertificateInvalid",
		message:   "waiting for the xtrabackup sidecar to get a certificate that can be verified",
		failure: "the sidecar's certificate still can't be verified after %s; " +
			"fix the cluster's TLS certificates, then delete this backup and create a new one",
	},
}

// retryBackupJob also returns the error to fail the backup with. It's only
// called while the backup has no job, so a running backup never fails here.
func retryBackupJob(cr *api.PerconaXtraDBClusterBackup, err error, now time.Time) (bool, error) {
	clearSidecarWaits(cr, err)

	for _, wait := range sidecarWaits {
		if !errors.Is(err, wait.err) {
			continue
		}
		if waitForSidecar(cr, wait, now) {
			return true, err
		}
		return false, errors.Wrapf(err, wait.failure, sidecarWaitTimeout)
	}
	return errors.Is(err, errTransient), err
}

// clearSidecarWaits ends the waits that err isn't about, so that the same
// problem gets the full wait if it comes back.
func clearSidecarWaits(cr *api.PerconaXtraDBClusterBackup, err error) {
	for _, wait := range sidecarWaits {
		if !errors.Is(err, wait.err) {
			meta.RemoveStatusCondition(&cr.Status.Conditions, wait.condition)
		}
	}
}

// waitForSidecar keeps the start of the wait in the backup status, so it
// survives operator restarts.
func waitForSidecar(cr *api.PerconaXtraDBClusterBackup, wait sidecarWait, now time.Time) bool {
	cond := meta.FindStatusCondition(cr.Status.Conditions, wait.condition)
	if cond == nil {
		meta.SetStatusCondition(&cr.Status.Conditions, metav1.Condition{
			Type:               wait.condition,
			Status:             metav1.ConditionTrue,
			Reason:             wait.reason,
			Message:            wait.message,
			LastTransitionTime: metav1.NewTime(now),
		})
		return true
	}
	return now.Sub(cond.LastTransitionTime.Time) < sidecarWaitTimeout
}

// resolves the starting LSN for an incremental backup based on its predecessor in the backup chain.
func (r *ReconcilePerconaXtraDBClusterBackup) incrementalStartLSN(
	ctx context.Context,
	cr *api.PerconaXtraDBClusterBackup,
	cluster *api.PerconaXtraDBCluster,
) (string, error) {
	if cr.GetType() != api.BackupTypeIncremental {
		return "", nil
	}

	if cr.Status.Destination == "" {
		return "", errors.Errorf("incremental backup %s/%s has no destination recorded", cr.GetNamespace(), cr.GetName())
	}

	baseDest := cr.Status.Destination.IncrementalBaseDestination()
	predecessor := baseDest.PathWithoutBucket()

	// Do not allow extending a chain that has a failed member.
	// The restore cannot check the backup CR when resolving each increment, as it needs to work with backupSource as well.
	// If an incremental is marked failed after all backup files were uploaded, it could result in 2 incrmentals with
	// overlapping deltas. The restore cannot check this and will fail.
	failed, err := backup.HasFailedChainMember(ctx, r.client, cr)
	if err != nil {
		return "", errors.Wrap(err, "check for failed backups in chain")
	}
	if failed {
		return "", errors.Errorf(
			"a backup in the chain of %s/%s is not succeeded, so this chain cannot be extended: delete the failed backup, or take a full backup to start a new chain",
			cr.GetNamespace(), cr.GetName())
	}

	last, err := backup.GetLatestIncrementalBackupInChain(ctx, r.client, cr)
	switch {
	case errors.Is(err, backup.ErrNoIncrementalBackupFound):
		// The chain is still empty, so the delta starts from the base.
	case err != nil:
		return "", errors.Wrap(err, "get latest incremental backup in chain")
	default:
		if !last.DeletionTimestamp.IsZero() {
			return "", errors.Errorf(
				"the newest backup in this chain, %s/%s, is being deleted; wait for it to go or take a full backup to start a new chain",
				last.GetNamespace(), last.GetName())
		}

		if last.Status.Destination == "" {
			return "", errors.Errorf("backup %s/%s succeeded but has no destination recorded",
				last.GetNamespace(), last.GetName())
		}

		predecessor = last.Status.Destination.PathWithoutBucket()
	}

	info, err := r.getBackupInfo(ctx, cr, cluster, predecessor)
	if err != nil {
		return "", errors.Wrap(err, "get backup info for predecessor")
	}

	if info.GetToLsn() == "" {
		return "", errors.Errorf("backup %s reported an empty to_lsn", predecessor)
	}

	// An SST or restore can change the LSN history, so make sure that the
	// server_uuid is the same as when the backup was taken.
	if info.GetBackupServerUuid() != info.GetNodeServerUuid() {
		return "", errors.Errorf(
			"backup %s was taken from server_uuid %s but %s now reports %s, so that node's data has been replaced since: take a full backup to start a new chain",
			predecessor, info.GetBackupServerUuid(), cr.Status.SourcePod, info.GetNodeServerUuid())
	}

	logf.FromContext(ctx).Info("Incremental backup starts from the end of its predecessor",
		"namespace", cr.GetNamespace(),
		"name", cr.GetName(),
		"predecessor", predecessor,
		"fromLSN", info.GetToLsn(),
		"sourcePod", cr.Status.SourcePod)

	return info.GetToLsn(), nil
}

func (r *ReconcilePerconaXtraDBClusterBackup) getBackupInfo(
	ctx context.Context,
	cr *api.PerconaXtraDBClusterBackup,
	cluster *api.PerconaXtraDBCluster,
	dest string,
) (*xbscapi.BackupInfo, error) {
	node, err := backup.GetNodeForBackup(ctx, r.client, cluster, cr)
	if err != nil {
		return nil, errors.Wrap(err, "resolve the backup source node")
	}

	cfg, err := xtrabackup.BackupConfigForDestination(ctx, r.client, cluster, cr, dest)
	if err != nil {
		return nil, errors.Wrap(err, "build the sidecar config for the predecessor")
	}

	password, err := r.xtrabackupPassword(ctx, cluster)
	if err != nil {
		return nil, errors.Wrap(err, "get the xtrabackup user password")
	}

	creds, err := r.xtrabackupCredentials(ctx, cluster, node)
	if err != nil {
		return nil, errors.Wrap(err, "set up the connection to the xtrabackup sidecar")
	}

	client, closeConn, err := r.newXtrabackupClientFunc(ctx, node.FQDN, password, creds)
	if err != nil {
		return nil, errors.Wrapf(errTransient, "connect to the xtrabackup sidecar on %s: %v", node.FQDN, err)
	}
	defer closeConn() //nolint:errcheck

	info, err := client.GetBackupInfo(ctx, &xbscapi.GetBackupInfoRequest{BackupConfig: cfg})
	if err != nil {
		if xbscapi.IsCertificateError(err) {
			return nil, errors.Wrapf(errCertificate, "ask the xtrabackup sidecar on %s about %s: %v", node.FQDN, dest, err)
		}
		if transientRPC(err) {
			return nil, errors.Wrapf(errTransient, "ask the xtrabackup sidecar on %s about %s: %v", node.FQDN, dest, err)
		}
		if status.Code(err) == codes.Unauthenticated {
			return nil, errors.Wrapf(errPasswordMismatch, "ask the xtrabackup sidecar on %s about %s: %v", node.FQDN, dest, err)
		}
		return nil, errors.Wrapf(err, "ask the xtrabackup sidecar on %s about %s", node.FQDN, dest)
	}
	return info, nil
}

func (r *ReconcilePerconaXtraDBClusterBackup) xtrabackupPassword(ctx context.Context, cluster *api.PerconaXtraDBCluster) (string, error) {
	name := naming.InternalSecretName(cluster)

	secret := new(corev1.Secret)
	if err := r.client.Get(ctx, types.NamespacedName{Namespace: cluster.Namespace, Name: name}, secret); err != nil {
		if k8sErrors.IsNotFound(err) {
			return "", errors.Wrapf(err, "get secret %s", name)
		}
		return "", errors.Wrapf(errTransient, "get secret %s: %v", name, err)
	}

	password := string(secret.Data[users.Xtrabackup])
	if password == "" {
		return "", errors.Errorf("secret %s has no password for user %s", name, users.Xtrabackup)
	}
	return password, nil
}

func (r *ReconcilePerconaXtraDBClusterBackup) xtrabackupCredentials(
	ctx context.Context,
	cluster *api.PerconaXtraDBCluster,
	node pxc.SourceNode,
) (credentials.TransportCredentials, error) {
	serves, err := xtrabackup.SidecarServesTLS(ctx, r.client, cluster, node.Pod)
	if err != nil {
		return nil, errors.Wrapf(errTransient, "check the xtrabackup sidecar on %s: %v", node.Pod, err)
	}
	if !serves {
		return insecure.NewCredentials(), nil
	}

	ca, err := r.xtrabackupCA(ctx, cluster)
	if err != nil {
		return nil, errors.Wrap(err, "get the CA for the xtrabackup sidecar")
	}
	creds, err := xbscapi.ClientTLS(ca, node.FQDN)
	if err != nil {
		return nil, errors.Wrap(err, "set up TLS")
	}
	return creds, nil
}

// xtrabackupCA returns nil when the secrets have no ca.crt, which some issuers
// leave out. The order is the same as in naming.XtrabackupTLSDirs.
func (r *ReconcilePerconaXtraDBClusterBackup) xtrabackupCA(ctx context.Context, cluster *api.PerconaXtraDBCluster) ([]byte, error) {
	names := []string{cluster.Spec.PXC.SSLInternalSecretName, cluster.Spec.PXC.SSLSecretName}

	found := false
	for _, name := range names {
		secret := new(corev1.Secret)
		err := r.client.Get(ctx, types.NamespacedName{Namespace: cluster.Namespace, Name: name}, secret)
		if k8sErrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, errors.Wrapf(errTransient, "get secret %s: %v", name, err)
		}
		found = true
		if ca := secret.Data["ca.crt"]; len(ca) > 0 {
			return ca, nil
		}
	}
	if !found {
		// The operator creates them again, for example after a user deleted them
		// to get new certificates.
		return nil, errors.Wrapf(errTransient, "secrets %s don't exist", strings.Join(names, " and "))
	}
	return nil, nil
}

// transientRPC reports whether a call failed on the way out rather than on its
// merits. The sidecar's own refusals arrive as Unknown, so only the transport
// codes count.
func transientRPC(err error) bool {
	switch status.Code(err) {
	case codes.Unavailable, codes.DeadlineExceeded, codes.Canceled, codes.ResourceExhausted:
		return true
	default:
		return false
	}
}

func setBackupDestination(cr *api.PerconaXtraDBClusterBackup, storage *api.BackupStorageSpec, pvc *corev1.PersistentVolumeClaim, startedAt time.Time) error {
	switch storage.Type {
	case api.BackupStorageFilesystem:
		if pvc == nil {
			return errors.New("no pvc given for a filesystem backup")
		}
		cr.Status.Destination.SetPVCDestination(pvc.Name)
	case api.BackupStorageS3:
		if storage.S3 == nil {
			return errors.New("s3 storage is not specified")
		}
		bucket, prefix, err := storage.S3.BucketAndPrefix()
		if err != nil {
			return errors.Wrap(err, "failed to get bucket and prefix")
		}
		leaf, err := backupLeafName(cr, startedAt)
		if err != nil {
			return err
		}
		cr.Status.Destination.SetS3Destination(path.Join(bucket, prefix), leaf)
	case api.BackupStorageAzure:
		if storage.Azure == nil {
			return errors.New("azure storage is not specified")
		}
		container, prefix := storage.Azure.ContainerAndPrefix()
		leaf, err := backupLeafName(cr, startedAt)
		if err != nil {
			return err
		}
		cr.Status.Destination.SetAzureDestination(path.Join(container, prefix), leaf)
	}

	return nil
}

// backupLeafName returns the object-storage path of a backup relative to the
// bucket and prefix of its storage.
func backupLeafName(cr *api.PerconaXtraDBClusterBackup, startedAt time.Time) (string, error) {
	timestamp := startedAt.Format("2006-01-02-15:04:05")

	if cr.GetType() != api.BackupTypeIncremental {
		return cr.Spec.PXCCluster + "-" + timestamp + "-full", nil
	}

	base := cr.GetAnnotations()[naming.AnnotationBaseBackupName]
	if base == "" {
		// This should never happen because the controller code ensures the annotation is persisted before computing destination
		return "", errors.Errorf("incremental backup %s/%s has no %s annotation, its base must be resolved before its destination is computed",
			cr.GetNamespace(), cr.GetName(), naming.AnnotationBaseBackupName)
	}

	return path.Join(base+".incr", cr.Spec.PXCCluster+"-"+timestamp+"-incr"), nil
}

// canDeleteIncrementalBackup reports whether cr may have its objects removed
// from storage now. Full backups always may; an incremental may only when it is
// the tail of its chain.
func (r *ReconcilePerconaXtraDBClusterBackup) canDeleteIncrementalBackup(
	ctx context.Context,
	cr *api.PerconaXtraDBClusterBackup,
) (bool, error) {
	if cr.GetType() != api.BackupTypeIncremental {
		return true, nil
	}

	// An unfinished incremental backup is not a part of the chain, delete it right away.
	if cr.Status.State != api.BackupSucceeded {
		return true, nil
	}

	tail, err := backup.GetLatestIncrementalBackupInChain(ctx, r.client, cr)
	if err != nil {
		if errors.Is(err, backup.ErrNoIncrementalBackupFound) {
			// Nothing is chained here at all, so nothing can depend on it.
			return true, nil
		}
		return false, errors.Wrap(err, "get latest incremental backup in chain")
	}

	if tail.GetName() != cr.GetName() {
		return false, nil
	}

	// This backup ends the chain, but if there is an on-going backup, wait for it
	unfinished, err := backup.HasUnfinishedChainMember(ctx, r.client, cr)
	if err != nil {
		return false, errors.Wrap(err, "check for unfinished backups in chain")
	}

	return !unfinished, nil
}

// deleteDependentIncrementalBackups cascades the deletion of a full backup to
// the incremental backups chained to it.
func (r *ReconcilePerconaXtraDBClusterBackup) deleteDependentIncrementalBackups(
	ctx context.Context,
	cr *api.PerconaXtraDBClusterBackup,
) (bool, error) {
	if cr.GetType() != api.BackupTypeFull {
		return true, nil
	}

	next, err := backup.NextDeletableDependent(ctx, r.client, cr)
	if err != nil {
		return false, errors.Wrap(err, "find the next deletable dependent incremental backup")
	}
	if next == nil {
		return true, nil
	}

	if next.GetDeletionTimestamp() != nil {
		// Already on its way out; wait for it instead of issuing a second delete.
		return false, nil
	}

	logf.FromContext(ctx).Info("Deleting an incremental backup that depends on this backup",
		"namespace", next.GetNamespace(), "name", next.GetName(), "base", cr.GetName())

	if err := r.client.Delete(ctx, next); client.IgnoreNotFound(err) != nil {
		return false, errors.Wrapf(err, "delete dependent incremental backup %s/%s", next.GetNamespace(), next.GetName())
	}

	return false, nil
}

func (r *ReconcilePerconaXtraDBClusterBackup) ensureFinalizers(
	ctx context.Context,
	cluster *api.PerconaXtraDBCluster,
	cr *api.PerconaXtraDBClusterBackup,
) error {
	finalizers := []string{}

	if backupNeedsLease(cr, cluster) {
		finalizers = append(finalizers, naming.FinalizerReleaseLock)
	}

	// Deleting an incremental backup needs to always delete from the storage as well.
	// This can otherwise lead to the next incremental skipping one incremental, which will
	// result in an inconsistent chain on the storage.
	if cr.GetType() == api.BackupTypeIncremental {
		finalizers = append(finalizers, naming.FinalizerDeleteBackup)
	}

	orig := cr.DeepCopy()
	updated := false
	for _, f := range finalizers {
		if controllerutil.AddFinalizer(cr, f) {
			updated = true
		}
	}

	if !updated {
		return nil
	}

	if err := r.client.Patch(ctx, cr, client.MergeFrom(orig)); err != nil {
		return errors.Wrap(err, "patch finalizers")
	}

	return nil
}

func (r *ReconcilePerconaXtraDBClusterBackup) tryRunBackupFinalizers(ctx context.Context, cr *api.PerconaXtraDBClusterBackup) error {
	if cr.ObjectMeta.DeletionTimestamp == nil {
		return nil
	}

	select {
	case r.chLimit <- struct{}{}:
		_, ok := r.bcpDeleteInProgress.LoadOrStore(cr.Name, struct{}{})
		if ok {
			<-r.chLimit
			return nil
		}

		go r.runBackupFinalizers(ctx, cr.DeepCopy())
	default:
		if _, ok := r.bcpDeleteInProgress.Load(cr.Name); !ok {
			inprog := []string{}
			r.bcpDeleteInProgress.Range(func(key, value any) bool {
				inprog = append(inprog, key.(string))
				return true
			})

			logf.FromContext(ctx).Info("all workers are busy - skip backup deletion for now",
				"backup", cr.Name, "in progress", strings.Join(inprog, ", "))
		}
	}

	return nil
}

func (r *ReconcilePerconaXtraDBClusterBackup) runBackupFinalizers(ctx context.Context, cr *api.PerconaXtraDBClusterBackup) {
	log := logf.FromContext(ctx)

	defer func() {
		r.bcpDeleteInProgress.Delete(cr.Name)
		<-r.chLimit
	}()

	var finalizers []string
	for _, f := range cr.GetFinalizers() {
		var err error
		switch f {
		case naming.FinalizerDeleteBackup:
			if (cr.Status.S3 == nil && cr.Status.Azure == nil && cr.Status.PVC == nil) || cr.Status.Destination == "" {
				continue
			}

			if can, err := r.canDeleteIncrementalBackup(ctx, cr); err != nil {
				log.Error(err, "failed to check the position of the backup in its chain", "namespace", cr.Namespace, "name", cr.Name)
				finalizers = append(finalizers, f)
				continue
			} else if !can {
				log.Info("Cannot delete incremental backup which is in middle of the chain",
					"namespace", cr.Namespace, "name", cr.Name)
				finalizers = append(finalizers, f)
				continue
			}

			if done, err := r.deleteDependentIncrementalBackups(ctx, cr); err != nil {
				log.Error(err, "failed to delete dependent incremental backups", "namespace", cr.Namespace, "name", cr.Name)
				finalizers = append(finalizers, f)
				continue
			} else if !done {
				log.Info("Awaiting deletion of dependent incremental backups",
					"namespace", cr.Namespace, "name", cr.Name)
				finalizers = append(finalizers, f)
				continue
			}

			switch cr.Status.GetStorageType(nil) {
			case api.BackupStorageS3:
				if cr.Status.Destination.StorageTypePrefix() != api.AwsBlobStoragePrefix {
					continue
				}
				err = r.runS3BackupFinalizer(ctx, cr)
			case api.BackupStorageAzure:
				err = r.runAzureBackupFinalizer(ctx, cr)
			case api.BackupStorageFilesystem:
				err = r.runFilesystemBackupFinalizer(ctx, cr)
			default:
				continue
			}

			if err != nil {
				log.Info("failed to delete backup", "backup path", cr.Status.Destination, "error", err.Error())
				finalizers = append(finalizers, f)
				continue
			}

			log.Info("backup was removed", "name", cr.Name)
		case naming.FinalizerReleaseLock:
			err = r.releaseBackupLease(ctx, cr)
			if err != nil {
				log.Error(err, "failed to release backup lock")
				finalizers = append(finalizers, f)
			}
		default:
			finalizers = append(finalizers, f)
		}

	}
	cr.SetFinalizers(finalizers)

	err := r.client.Update(ctx, cr)
	if err != nil {
		log.Error(err, "failed to update finalizers for backup", "backup", cr.Name)
	}
}

func (r *ReconcilePerconaXtraDBClusterBackup) runS3BackupFinalizer(ctx context.Context, cr *api.PerconaXtraDBClusterBackup) error {
	log := logf.FromContext(ctx)

	if cr.Status.S3 == nil {
		return errors.New("s3 storage is not specified")
	}

	sec := corev1.Secret{}
	err := r.client.Get(ctx,
		types.NamespacedName{Name: cr.Status.S3.CredentialsSecret, Namespace: cr.Namespace}, &sec)
	if err != nil {
		return errors.Wrap(err, "failed to get secret")
	}

	opts, err := storage.GetOptionsFromBackup(ctx, r.client, nil, cr)
	if err != nil {
		return errors.Wrap(err, "get storage options")
	}
	storage, err := storage.NewClient(ctx, opts)
	if err != nil {
		return errors.Wrap(err, "new s3 storage")
	}

	backupName := backupObjectPrefix(&cr.Status.Destination, storage.GetPrefix())
	log.Info("deleting backup from s3", "name", cr.Name, "bucket", cr.Status.S3.Bucket, "backupName", backupName)
	err = retry.OnError(retry.DefaultBackoff, func(e error) bool { return true }, removeBackupObjects(ctx, storage, backupName))
	if err != nil {
		return errors.Wrapf(err, "failed to delete backup %s", cr.Name)
	}
	return nil
}

func (r *ReconcilePerconaXtraDBClusterBackup) runAzureBackupFinalizer(ctx context.Context, cr *api.PerconaXtraDBClusterBackup) error {
	log := logf.FromContext(ctx)

	if cr.Status.Azure == nil {
		return errors.New("azure storage is not specified")
	}

	opts, err := storage.GetOptionsFromBackup(ctx, r.client, nil, cr)
	if err != nil {
		return errors.Wrap(err, "get storage options")
	}
	azureStorage, err := storage.NewClient(ctx, opts)
	if err != nil {
		return errors.Wrap(err, "new azure storage")
	}

	backupName := backupObjectPrefix(&cr.Status.Destination, azureStorage.GetPrefix())
	log.Info("Deleting backup from azure", "name", cr.Name, "backupName", backupName)
	err = retry.OnError(retry.DefaultBackoff,
		func(e error) bool {
			return true
		},
		removeBackupObjects(ctx, azureStorage, backupName))
	if err != nil {
		return errors.Wrapf(err, "failed to delete backup %s", cr.Name)
	}
	return nil
}

func (r *ReconcilePerconaXtraDBClusterBackup) runFilesystemBackupFinalizer(ctx context.Context, cr *api.PerconaXtraDBClusterBackup) error {
	log := logf.FromContext(ctx)

	backupName := cr.Status.Destination.BackupName()
	log.Info("Deleting backup from fs-pvc", "name", cr.Name, "backupName", backupName)
	err := r.deleteBackupPVC(ctx, cr.Namespace, backupName)
	if err != nil {
		return errors.Wrapf(err, "failed to delete backup %s", cr.Name)
	}
	return nil
}

func (r *ReconcilePerconaXtraDBClusterBackup) releaseBackupLease(ctx context.Context, cr *api.PerconaXtraDBClusterBackup) error {
	err := k8s.ReleaseLease(ctx, r.client, naming.BackupLeaseName(cr.Spec.PXCCluster), cr.Namespace, naming.BackupHolderId(cr))
	if k8sErrors.IsNotFound(err) || errors.Is(err, k8s.ErrNotTheHolder) {
		return nil
	}
	return errors.Wrap(err, "release backup lock")
}

func (r *ReconcilePerconaXtraDBClusterBackup) backupLeaseHolderStale(namespace string) k8s.IsHolderStaleFunc {
	return func(ctx context.Context, holder string) (bool, error) {
		if holder == "" {
			return true, nil
		}

		backups := new(api.PerconaXtraDBClusterBackupList)
		if err := r.client.List(ctx, backups, client.InNamespace(namespace)); err != nil {
			return false, errors.Wrap(err, "list backups")
		}

		for i := range backups.Items {
			bcp := &backups.Items[i]
			if naming.BackupHolderId(bcp) != holder {
				continue
			}
			return bcp.Status.State.IsTerminal() || !bcp.DeletionTimestamp.IsZero(), nil
		}
		return true, nil
	}
}

func removeBackupObjects(ctx context.Context, s storage.Storage, destination string) func() error {
	return func() error {
		destination = strings.TrimSuffix(destination, "/")

		if err := deleteObjectsWithPrefix(ctx, s, destination+"/"); err != nil {
			return errors.Wrap(err, "delete backup blobs")
		}

		siblings := []string{
			destination + ".md5",
			destination + ".meta.json",
			destination + "." + naming.PITRNotReady,
		}
		for _, object := range siblings {
			if err := s.DeleteObject(ctx, object); err != nil && err != storage.ErrObjectNotFound {
				return errors.Wrapf(err, "delete object %s", object)
			}
		}

		sstInfo := destination + ".sst_info"
		if err := deleteObjectsWithPrefix(ctx, s, sstInfo+"/"); err != nil {
			return errors.Wrap(err, "delete backup objects")
		}
		if err := s.DeleteObject(ctx, sstInfo+".md5"); err != nil && err != storage.ErrObjectNotFound {
			return errors.Wrapf(err, "delete object %s", sstInfo+".md5")
		}

		return nil
	}
}

// deleteObjectsWithPrefix removes every object the storage lists under prefix.
func deleteObjectsWithPrefix(ctx context.Context, s storage.Storage, prefix string) error {
	blobs, err := s.ListObjects(ctx, prefix)
	if err != nil {
		return errors.Wrapf(err, "list objects with prefix %s", prefix)
	}

	for _, blob := range blobs {
		if err := s.DeleteObject(ctx, blob); err != nil {
			return errors.Wrapf(err, "delete object %s", blob)
		}
	}

	return nil
}

// backupObjectPrefix returns where a backup's objects live relative to the
// storage client's own prefix, which is what ListObjects and DeleteObject take.
func backupObjectPrefix(dest *api.PXCBackupDestination, clientPrefix string) string {
	if !dest.IsIncremental() {
		return dest.BackupName()
	}

	return strings.TrimPrefix(strings.TrimPrefix(dest.PathWithoutBucket(), clientPrefix), "/")
}

func (r *ReconcilePerconaXtraDBClusterBackup) getCluster(ctx context.Context, cr *api.PerconaXtraDBClusterBackup) (*api.PerconaXtraDBCluster, error) {
	cluster := api.PerconaXtraDBCluster{}
	err := r.client.Get(ctx, types.NamespacedName{Namespace: cr.Namespace, Name: cr.Spec.PXCCluster}, &cluster)
	if err != nil {
		return nil, errors.Wrap(err, "get PXC cluster")
	}

	return &cluster, nil
}

func getPXCBackupStateFromJob(job *batchv1.Job) api.PXCBackupState {
	for _, cond := range job.Status.Conditions {
		if cond.Status != corev1.ConditionTrue {
			continue
		}
		switch cond.Type {
		case batchv1.JobFailed:
			return api.BackupFailed
		case batchv1.JobComplete:
			return api.BackupSucceeded
		}
	}
	readyCount := ptr.Deref(job.Status.Ready, 0)
	failedCount := job.Status.Failed
	if readyCount > 0 || failedCount > 0 {
		return api.BackupRunning
	}
	return api.BackupStarting
}

func (r *ReconcilePerconaXtraDBClusterBackup) checkJobPodsRunning(
	ctx context.Context,
	job *batchv1.Job,
) (bool, error) {
	pods := corev1.PodList{}
	err := r.client.List(ctx, &pods, client.InNamespace(job.GetNamespace()), client.MatchingLabels(job.GetLabels()))
	if err != nil {
		return false, errors.Wrap(err, "list job pods")
	}
	for _, pod := range pods.Items {
		if pod.Status.Phase == corev1.PodRunning {
			return true, nil
		}
	}
	return false, nil
}

func (r *ReconcilePerconaXtraDBClusterBackup) observeBackupJob(
	ctx context.Context,
	bcp *api.PerconaXtraDBClusterBackup,
	job *batchv1.Job,
	cluster *api.PerconaXtraDBCluster,
) error {
	log := logf.FromContext(ctx).WithValues("job", job.Name)

	err := r.client.Get(ctx, types.NamespacedName{Name: job.Name, Namespace: job.Namespace}, job)
	if err != nil {
		if k8sErrors.IsNotFound(err) {
			return nil
		}

		return errors.Wrap(err, "get backup status")
	}

	state := getPXCBackupStateFromJob(job)

	// There is a bug in k8s 1.33.2 (possibly some earlier versions as well), where a suspended job after being un-suspended
	// contains stale status. I.e, the job status still reflects the suspended state even though the job pods are running.
	// As a consequence, the backup state may transition from Starting -> Succeeded without going through the Running state.
	//
	// As a workaround, when the computed state is `Starting`, we shall double check if there are any running pods.
	// See: https://perconadev.atlassian.net/browse/K8SPXC-1772
	//
	// This was fixed in k8s 1.33.6. See: https://github.com/kubernetes/kubernetes/pull/135129
	if state == api.BackupStarting {
		running, err := r.checkJobPodsRunning(ctx, job)
		if err != nil {
			return errors.Wrap(err, "check job pods running")
		}
		if running {
			state = api.BackupRunning
		}
	}

	if state != bcp.Status.State {
		switch state {
		case api.BackupSucceeded:
			log.Info("Backup succeeded")
			if err := r.onBackupSucceeded(ctx, bcp, cluster); err != nil {
				return err
			}
		case api.BackupFailed:
			log.Info("Backup failed")
		}
	}

	bcp.Status.State = state

	if state == api.BackupSucceeded {
		bcp.Status.CompletedAt = job.Status.CompletionTime
	}

	return nil
}

func (r *ReconcilePerconaXtraDBClusterBackup) onBackupSucceeded(
	ctx context.Context,
	bcp *api.PerconaXtraDBClusterBackup,
	cluster *api.PerconaXtraDBCluster,
) error {
	if err := r.clearBinlogGapMarkers(ctx, bcp, cluster); err != nil {
		return err
	}

	return r.deleteMySQLInitSecret(ctx, cluster)
}

func validateBackupOptions(cr *api.PerconaXtraDBClusterBackup, storage *api.BackupStorageSpec) error {
	options := cr.Spec.ContainerOptions
	if options == nil {
		options = storage.ContainerOptions
	}
	return options.ValidateDefaultsFile()
}

func (r *ReconcilePerconaXtraDBClusterBackup) preflightDefaultsFile(
	ctx context.Context,
	cr *api.PerconaXtraDBClusterBackup,
	storage *api.BackupStorageSpec,
	host string,
) error {
	options := cr.Spec.ContainerOptions
	if options == nil {
		options = storage.ContainerOptions
	}
	if options == nil {
		return nil
	}
	path := xbscapi.DefaultsFile(options.Args.Xtrabackup)
	if path == "" {
		return nil
	}

	podName, _, _ := strings.Cut(host, ".")
	log := logf.FromContext(ctx).WithValues("pod", podName, "defaultsFile", path)

	pod := new(corev1.Pod)
	if err := r.client.Get(ctx, types.NamespacedName{Namespace: cr.Namespace, Name: podName}, pod); err != nil {
		log.Error(err, "Skipping defaults file preflight: failed to get the backup source pod")
		return nil
	}

	cmd := []string{
		"/bin/bash", "-c",
		`xtrabackup "--defaults-file=$1" --print-defaults >/dev/null || echo "[ERROR] xtrabackup exited with code $?" >&2`,
		"preflight", path,
	}
	var stderr bytes.Buffer
	if err := r.clientcmd.Exec(pod, "xtrabackup", cmd, nil, nil, &stderr, false); err != nil {
		log.Error(err, "Skipping defaults file preflight: failed to exec into the backup source pod")
		return nil
	}

	output := strings.TrimSpace(stderr.String())
	if strings.Contains(output, "[ERROR]") {
		return errors.Errorf("preflight defaults file %q: %s", path, output)
	}
	return nil
}

func (r *ReconcilePerconaXtraDBClusterBackup) clearBinlogGapMarkers(
	ctx context.Context,
	bcp *api.PerconaXtraDBClusterBackup,
	cluster *api.PerconaXtraDBCluster,
) error {
	if !cluster.PITREnabled() {
		return nil
	}

	if bcp.GetType() != api.BackupTypeFull {
		logf.FromContext(ctx).V(1).Info("Incremental backup, leaving binlog gap markers alone",
			"backup", bcp.Name)
		return nil
	}

	log := logf.FromContext(ctx)

	collectorPod, err := binlogcollector.GetPod(ctx, r.client, cluster)
	if err != nil {
		return errors.Wrap(err, "get binlog collector pod")
	}

	log.V(1).Info("Removing binlog gap file from binlog collector", "pod", collectorPod.Name)
	if err := binlogcollector.RemoveGapFile(r.clientcmd, collectorPod); err != nil {
		// Nothing recorded a gap, which is the normal case.
		if !errors.Is(err, binlogcollector.GapFileNotFound) {
			return errors.Wrap(err, "remove gap file")
		}
	}

	log.V(1).Info("Removing binlog timeline file from binlog collector", "pod", collectorPod.Name)
	if err := binlogcollector.RemoveTimelineFile(r.clientcmd, collectorPod); err != nil {
		return errors.Wrap(err, "remove timeline file")
	}

	return nil
}

func (r *ReconcilePerconaXtraDBClusterBackup) deleteMySQLInitSecret(
	ctx context.Context,
	cluster *api.PerconaXtraDBCluster,
) error {
	initSecret := corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      cluster.Name + "-mysql-init",
			Namespace: cluster.Namespace,
		},
	}

	logf.FromContext(ctx).V(1).Info("Removing mysql-init secret", "secret", initSecret.Name)
	if err := r.client.Delete(ctx, &initSecret); client.IgnoreNotFound(err) != nil {
		return errors.Wrap(err, "delete mysql-init secret")
	}

	return nil
}

func (r *ReconcilePerconaXtraDBClusterBackup) writeStatus(
	ctx context.Context,
	cr *api.PerconaXtraDBClusterBackup,
	observed *api.PXCBackupStatus,
) error {
	if reflect.DeepEqual(*observed, cr.Status) {
		return nil
	}

	// do not retry here, if we have a conflict, it should
	// return back to Reconcile and re-run again
	log := logf.FromContext(ctx)
	if err := r.client.Status().Update(ctx, cr); err != nil {
		log.Error(err, "failed to update backup status")
		return errors.Wrap(err, "update backup status")
	}

	*observed = *cr.Status.DeepCopy()
	return nil
}

func setFailedStatus(cr *api.PerconaXtraDBClusterBackup, err error) {
	cr.SetFailedStatusWithError(err)
}

func (r *ReconcilePerconaXtraDBClusterBackup) suspendJobIfNeeded(
	ctx context.Context,
	cr *api.PerconaXtraDBClusterBackup,
	cluster *api.PerconaXtraDBCluster,
) error {
	if cluster.Spec.Unsafe.BackupIfUnhealthy {
		return nil
	}

	if cluster.Status.Status == api.AppStateReady {
		return nil
	}

	if cluster.Status.PXC.Ready == cluster.Status.PXC.Size {
		return nil
	}

	log := logf.FromContext(ctx)

	job, err := r.getBackupJob(ctx, cr)
	if err != nil {
		if k8sErrors.IsNotFound(err) {
			return nil
		}
		return err
	}

	for _, cond := range job.Status.Conditions {
		if cond.Status != corev1.ConditionTrue {
			continue
		}

		switch cond.Type {
		case batchv1.JobSuspended, batchv1.JobComplete:
			return nil
		}
	}

	if suspendedSpec := job.Spec.Suspend; suspendedSpec != nil && *suspendedSpec {
		return nil // already suspended
	}

	log.Info("Suspending backup job",
		"job", job.Name,
		"clusterStatus", cluster.Status.Status,
		"readyPXC", cluster.Status.PXC.Ready)

	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		// Get the latest job to avoid conflicting updates
		job, err := r.getBackupJob(ctx, cr)
		if err != nil {
			return err
		}

		job.Spec.Suspend = new(true)
		err = r.client.Update(ctx, job)
		if err != nil {
			return err
		}

		cr.Status.State = api.BackupSuspended
		return nil
	})

	return err
}

func (r *ReconcilePerconaXtraDBClusterBackup) resumeJobIfNeeded(
	ctx context.Context,
	cr *api.PerconaXtraDBClusterBackup,
	cluster *api.PerconaXtraDBCluster,
) (jobDeleted bool, err error) {
	if cluster.Status.Status != api.AppStateReady {
		return false, nil
	}

	if cluster.Status.PXC.Ready != cluster.Status.PXC.Size {
		return false, nil
	}

	log := logf.FromContext(ctx)

	job, err := r.getBackupJob(ctx, cr)
	if err != nil {
		if k8sErrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}

	suspended := false
	for _, cond := range job.Status.Conditions {
		if cond.Type == batchv1.JobSuspended && cond.Status == corev1.ConditionTrue {
			suspended = true
		}
	}

	if suspendedSpec := job.Spec.Suspend; suspendedSpec != nil && !*suspendedSpec {
		return false, nil // already resumed
	}

	if !suspended {
		return false, nil
	}

	outdated, err := r.jobTLSOutdated(ctx, cr, cluster, job)
	if err != nil {
		return false, errors.Wrap(err, "check if the job can be resumed")
	}
	if outdated {
		// A job's pod template can't be changed, so the next reconcile creates
		// a new job. The backup is suspended until then: checkRunningDeadline
		// needs a job for a starting one.
		log.Info("Recreating backup job, the source pod's TLS setting has changed",
			"job", job.Name,
			"sourcePod", cr.Status.SourcePod)
		if err := r.cleanUpJob(ctx, cluster, cr); err != nil {
			return false, errors.Wrap(err, "delete outdated job")
		}
		cr.Status.State = api.BackupSuspended
		return true, nil
	}

	log.Info("Resuming backup job",
		"job", job.Name,
		"clusterStatus", cluster.Status.Status,
		"readyPXC", cluster.Status.PXC.Ready)

	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		// Get the latest job to avoid conflicting updates
		job, err := r.getBackupJob(ctx, cr)
		if err != nil {
			return err
		}

		job.Spec.Suspend = new(false)
		err = r.client.Update(ctx, job)
		if err != nil {
			return err
		}

		cr.Status.State = api.BackupStarting
		return nil
	})

	return false, err
}

// jobTLSOutdated reports whether the source pod's sidecar was switched to or
// from TLS after the job was created, so the job can't connect to it anymore.
func (r *ReconcilePerconaXtraDBClusterBackup) jobTLSOutdated(
	ctx context.Context,
	cr *api.PerconaXtraDBClusterBackup,
	cluster *api.PerconaXtraDBCluster,
	job *batchv1.Job,
) (bool, error) {
	if !features.Enabled(ctx, features.XtrabackupSidecar) || cr.Status.SourcePod == "" {
		return false, nil
	}
	serves, err := xtrabackup.SidecarServesTLS(ctx, r.client, cluster, cr.Status.SourcePod)
	if err != nil {
		return false, errors.Wrapf(err, "check the xtrabackup sidecar on %s", cr.Status.SourcePod)
	}
	return serves != xtrabackup.JobUsesTLS(job), nil
}

func (r *ReconcilePerconaXtraDBClusterBackup) reconcileBackupJob(
	ctx context.Context,
	cr *api.PerconaXtraDBClusterBackup,
	cluster *api.PerconaXtraDBCluster,
) (jobDeleted bool, err error) {
	if err := r.suspendJobIfNeeded(ctx, cr, cluster); err != nil {
		return false, errors.Wrap(err, "suspend job if needed")
	}

	jobDeleted, err = r.resumeJobIfNeeded(ctx, cr, cluster)
	return jobDeleted, errors.Wrap(err, "resume job if needed")
}

func (r *ReconcilePerconaXtraDBClusterBackup) getBackupJob(
	ctx context.Context,
	cr *api.PerconaXtraDBClusterBackup,
) (*batchv1.Job, error) {
	jobName := naming.BackupJobName(cr.Name)

	job := new(batchv1.Job)

	if err := r.client.Get(ctx, types.NamespacedName{Namespace: cr.Namespace, Name: jobName}, job); err != nil {
		return nil, err
	}

	return job, nil
}

func (r *ReconcilePerconaXtraDBClusterBackup) cleanUpJob(
	ctx context.Context,
	cluster *api.PerconaXtraDBCluster,
	cr *api.PerconaXtraDBClusterBackup,
) error {
	job, err := r.getBackupJob(ctx, cr)
	if err != nil {
		return errors.Wrap(err, "get job")
	}

	if err := r.runJobFinalizers(ctx, cr); err != nil {
		return errors.Wrap(err, "run job finalizers")
	}

	// Set propagationPolicy=background because default deletion preserves pods.
	if err := r.client.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationBackground)); err != nil {
		return errors.Wrap(err, "delete job")
	}

	return nil
}

func (r *ReconcilePerconaXtraDBClusterBackup) runJobFinalizers(ctx context.Context, cr *api.PerconaXtraDBClusterBackup) error {
	if err := k8sretry.RetryOnConflict(k8sretry.DefaultRetry, func() error {
		job, err := r.getBackupJob(ctx, cr)
		if k8sErrors.IsNotFound(err) {
			return nil
		} else if err != nil {
			return errors.Wrap(err, "failed to get job")
		}

		if removed := controllerutil.RemoveFinalizer(job, naming.FinalizerKeepJob); removed {
			return r.client.Update(ctx, job)
		}
		return nil
	}); err != nil {
		return errors.Wrap(err, "failed to remove keep-job finalizer")
	}
	return nil
}

func (r *ReconcilePerconaXtraDBClusterBackup) deleteBackupPVC(ctx context.Context, backupNamespace, backupPVCName string) error {
	log := logf.FromContext(ctx)
	log.Info("Deleting backup PVC", "namespace", backupNamespace, "pvc", backupPVCName)

	pvc := &corev1.PersistentVolumeClaim{}
	err := r.client.Get(ctx, types.NamespacedName{Name: backupPVCName, Namespace: backupNamespace}, pvc)
	if err != nil {
		return errors.Wrap(err, "get backup PVC by name")
	}

	err = r.client.Delete(ctx, pvc, &client.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &pvc.UID}})
	if err != nil {
		return errors.Wrapf(err, "delete backup PVC %s", pvc.Name)
	}

	log.Info("Deleted backup PVC", "namespace", backupNamespace, "pvc", backupPVCName)
	return nil
}
