package pxcrestore

import (
	"context"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/pkg/errors"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	api "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/k8s"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/backup"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/backup/storage"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/xtrabackup"
)

var (
	errWaitValidate = errors.New("wait for validation")
	errWaitInit     = errors.New("wait for init")
)

type Restorer interface {
	Init(ctx context.Context) error
	Job(context.Context) (*batchv1.Job, error)
	PITRJob(context.Context) (*batchv1.Job, error)
	Finalize(ctx context.Context) error
	Validate(ctx context.Context) error
	ValidateJob(ctx context.Context, job *batchv1.Job) error
	IncrementalChain(ctx context.Context) (*api.RestoreIncrementalChain, error)
}

type s3 struct{ *restorerOptions }

func (s *s3) Init(context.Context) error { return nil }

func (s *s3) Finalize(context.Context) error { return nil }

func (s *s3) Job(ctx context.Context) (*batchv1.Job, error) {
	return s.cloudRestoreJob(ctx)
}

func (s *s3) PITRJob(ctx context.Context) (*batchv1.Job, error) {
	return backup.RestoreJob(ctx, s.cr, s.bcp, s.cluster, s.initImage, s.scheme, s.bcp.Status.Destination,
		nil,  // no incrementals
		true, // pitr
	)
}

func (s *s3) ValidateJob(ctx context.Context, job *batchv1.Job) error {
	if s.bcp.Status.S3.CredentialsSecret == "" {
		// Skip validation if the credentials secret isn't set.
		// This allows authentication via IAM roles.
		// More info: https://github.com/percona/k8spxc-docs/blob/87f98e6ddae8114474836c0610155d05d3531e03/docs/backups-storage.md?plain=1#L116-L126
		return nil
	}

	return s.restorerOptions.ValidateJob(ctx, job)
}

func (s *s3) Validate(ctx context.Context) error {
	if err := s.validateIncrementalRestore(); err != nil {
		return err
	}

	opts, err := storage.GetOptionsFromBackup(ctx, s.k8sClient, s.cluster, s.bcp)
	if err != nil {
		return errors.Wrap(err, "failed to get storage options")
	}
	s3cli, err := s.newStorageClient(ctx, opts)
	if err != nil {
		return errors.Wrap(err, "failed to create s3 client")
	}
	s.setIncrementalValidationPrefix(s3cli)

	backupPath := backupListPath(s3cli.GetPrefix(), s.bcp.Status.Destination)
	objs, err := s3cli.ListObjects(ctx, backupPath)
	if err != nil {
		return errors.Wrap(err, "failed to list objects")
	}
	if len(objs) == 0 {
		return errors.New("backup not found")
	}

	if err := s.validateCloudPITRTarget(ctx); err != nil {
		return errors.Wrap(err, "invalid pitr target")
	}
	return nil
}

type pvc struct{ *restorerOptions }

func (s *pvc) Validate(ctx context.Context) error {
	destination := s.bcp.Status.Destination

	pod, err := backup.PVCRestorePod(s.cr, s.bcp.Status.StorageName, destination.BackupName(), s.cluster, s.initImage)
	if err != nil {
		return errors.Wrap(err, "restore pod")
	}
	if err := controllerutil.SetControllerReference(s.cr, pod, s.scheme); err != nil {
		return err
	}
	pod.Name += "-verify"
	pod.Spec.Containers[0].Command = []string{"bash", "-c", `[[ $(stat -c%s /backup/xtrabackup.stream) -gt 5000000 ]]`}
	pod.Spec.RestartPolicy = corev1.RestartPolicyNever

	err = s.k8sClient.Get(ctx, types.NamespacedName{Name: pod.Name, Namespace: pod.Namespace}, pod)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			if err := s.k8sClient.Create(ctx, pod); err != nil {
				return errors.Wrap(err, "failed to create pod")
			}
			return errWaitValidate
		}
		return errors.Wrap(err, "get pod status")
	}

	switch pod.Status.Phase {
	case corev1.PodFailed:
		return errors.Errorf("backup files not found on %s", destination)
	case corev1.PodSucceeded:
	default:
		return errWaitValidate
	}

	if err := validatePITRTarget(s.bcp, s.cr); err != nil {
		return errors.Wrap(err, "invalid pitr target")
	}

	return nil
}

func (s *pvc) Job(ctx context.Context) (*batchv1.Job, error) {
	return backup.RestoreJob(ctx, s.cr, s.bcp, s.cluster, s.initImage, s.scheme, "", nil, false)
}

func (s *pvc) PITRJob(ctx context.Context) (*batchv1.Job, error) {
	return nil, errors.New("pitr restore is not supported for pvc")
}

func (s *pvc) Init(ctx context.Context) error {
	destination := s.bcp.Status.Destination

	svc := backup.PVCRestoreService(s.cr, s.cluster)
	if err := controllerutil.SetControllerReference(s.cr, svc, s.scheme); err != nil {
		return err
	}
	pod, err := backup.PVCRestorePod(s.cr, s.bcp.Status.StorageName, destination.BackupName(), s.cluster, s.initImage)
	if err != nil {
		return errors.Wrap(err, "restore pod")
	}
	if err := controllerutil.SetControllerReference(s.cr, pod, s.scheme); err != nil {
		return err
	}

	initInProcess := true

	if err := s.k8sClient.Get(ctx, types.NamespacedName{Name: svc.Name, Namespace: svc.Namespace}, svc); k8serrors.IsNotFound(err) {
		initInProcess = false
	}

	if err := s.k8sClient.Get(ctx, types.NamespacedName{Name: pod.Name, Namespace: svc.Namespace}, pod); k8serrors.IsNotFound(err) {
		initInProcess = false
	}

	if !initInProcess {
		if err := s.k8sClient.Delete(ctx, svc); client.IgnoreNotFound(err) != nil {
			return err
		}
		if err := s.k8sClient.Delete(ctx, pod); client.IgnoreNotFound(err) != nil {
			return err
		}

		err = s.k8sClient.Create(ctx, svc)
		if client.IgnoreAlreadyExists(err) != nil {
			return errors.Wrap(err, "create service")
		}
		err = s.k8sClient.Create(ctx, pod)
		if client.IgnoreAlreadyExists(err) != nil {
			return errors.Wrap(err, "create pod")
		}
	}

	if pod.Status.Phase != corev1.PodRunning {
		return errWaitInit
	}
	return nil
}

func (s *pvc) Finalize(ctx context.Context) error {
	svc := backup.PVCRestoreService(s.cr, s.cluster)
	if err := s.k8sClient.Delete(ctx, svc); client.IgnoreNotFound(err) != nil {
		return errors.Wrap(err, "failed to delete pvc service")
	}
	pod, err := backup.PVCRestorePod(s.cr, s.bcp.Status.StorageName, s.bcp.Status.Destination.BackupName(), s.cluster, s.initImage)
	if err != nil {
		return err
	}
	if err := s.k8sClient.Delete(ctx, pod); client.IgnoreNotFound(err) != nil {
		return errors.Wrap(err, "failed to delete pvc pod")
	}
	pod.Name += "-verify"
	if err := s.k8sClient.Delete(ctx, pod); client.IgnoreNotFound(err) != nil {
		return errors.Wrap(err, "failed to delete pvc pod")
	}
	return nil
}

type azure struct{ *restorerOptions }

func (s *azure) Init(context.Context) error { return nil }

func (s *azure) Finalize(context.Context) error { return nil }

func (s *azure) Job(ctx context.Context) (*batchv1.Job, error) {
	return s.cloudRestoreJob(ctx)
}

func (s *azure) PITRJob(ctx context.Context) (*batchv1.Job, error) {
	return backup.RestoreJob(ctx, s.cr, s.bcp, s.cluster, s.initImage, s.scheme, s.bcp.Status.Destination, nil, true)
}

func (s *azure) Validate(ctx context.Context) error {
	if err := s.validateIncrementalRestore(); err != nil {
		return err
	}

	opts, err := storage.GetOptionsFromBackup(ctx, s.k8sClient, s.cluster, s.bcp)
	if err != nil {
		return errors.Wrap(err, "failed to get storage options")
	}
	azurecli, err := s.newStorageClient(ctx, opts)
	if err != nil {
		return errors.Wrap(err, "failed to create s3 client")
	}
	s.setIncrementalValidationPrefix(azurecli)

	backupPath := backupListPath(azurecli.GetPrefix(), s.bcp.Status.Destination)
	blobs, err := azurecli.ListObjects(ctx, backupPath)
	if err != nil {
		return errors.Wrap(err, "list blobs")
	}

	if len(blobs) == 0 {
		return errors.New("no backups found")
	}

	if err := s.validateCloudPITRTarget(ctx); err != nil {
		return errors.Wrap(err, "invalid pitr target")
	}
	return nil
}

func backupListPath(storagePrefix string, destination api.PXCBackupDestination) string {
	backupPath := destination.PathWithoutBucket()
	storagePrefix = strings.TrimSuffix(storagePrefix, "/")
	if storagePrefix != "" {
		backupPath = strings.TrimPrefix(backupPath, storagePrefix+"/")
	}
	return strings.TrimSuffix(backupPath, "/") + "/"
}

func (r *ReconcilePerconaXtraDBClusterRestore) getRestorer(
	ctx context.Context,
	cr *api.PerconaXtraDBClusterRestore,
	bcp *api.PerconaXtraDBClusterBackup,
	cluster *api.PerconaXtraDBCluster,
) (Restorer, error) {
	s := restorerOptions{
		cr:                  cr,
		bcp:                 bcp,
		cluster:             cluster,
		k8sClient:           r.client,
		scheme:              r.scheme,
		newStorageClient:    r.newStorageClientFunc,
		newXtrabackupClient: r.newXtrabackupClientFunc,
	}
	initImage, err := k8s.GetInitImage(ctx, cluster, r.client)
	if err != nil {
		return nil, errors.New("failed to get init image")
	}
	s.initImage = initImage

	switch s.bcp.Status.Destination.StorageTypePrefix() {
	case api.PVCStoragePrefix:
		sr := pvc{&s}
		return &sr, nil
	case api.AwsBlobStoragePrefix:
		sr := s3{&s}
		return &sr, nil
	case api.AzureBlobStoragePrefix:
		sr := azure{&s}
		return &sr, nil
	}
	return nil, errors.Errorf("unknown backup storage type")
}

type restorerOptions struct {
	cr                  *api.PerconaXtraDBClusterRestore
	bcp                 *api.PerconaXtraDBClusterBackup
	cluster             *api.PerconaXtraDBCluster
	k8sClient           client.Client
	scheme              *runtime.Scheme
	newStorageClient    storage.NewClientFunc
	newXtrabackupClient xtrabackup.NewClientFunc
	initImage           string
}

const incrementalUploadMarkerPrefix = "xtrabackup_info."

// cloudRestoreJob builds the restore job for an object-storage backup. An
// incremental restore applies the chain recorded in the restore's status.
func (opts *restorerOptions) cloudRestoreJob(ctx context.Context) (*batchv1.Job, error) {
	destination := opts.bcp.Status.Destination

	var incrementals []string
	if opts.bcp.GetType() == api.BackupTypeIncremental {
		chain := opts.cr.Status.IncrementalChain
		if chain == nil {
			return nil, errors.Errorf("incremental restore %s/%s has no backup chain recorded in its status",
				opts.cr.Namespace, opts.cr.Name)
		}
		destination, incrementals = chain.Base, chain.Incrementals
	}

	return backup.RestoreJob(ctx, opts.cr, opts.bcp, opts.cluster, opts.initImage, opts.scheme, destination, incrementals, false)
}

func (opts *restorerOptions) validateIncrementalRestore() error {
	dest := opts.bcp.Status.Destination

	if opts.bcp.GetType() != api.BackupTypeIncremental {
		if dest.IsIncremental() {
			return errors.Errorf(
				"backup %s has the incremental destination %q but is typed %q, refusing restore",
				opts.bcp.Name, dest, opts.bcp.GetType())
		}
		return nil
	}

	switch dest.StorageTypePrefix() {
	case api.AwsBlobStoragePrefix, api.AzureBlobStoragePrefix:
	default:
		return errors.Errorf(
			"incremental backups are only supported on s3 and azure storages, backup %s has destination %q",
			opts.bcp.Name, dest)
	}

	if !dest.IsIncremental() {
		return errors.Errorf(
			"backup %s is an incremental backup but its destination %q is not an incremental path",
			opts.bcp.Name, dest)
	}

	return nil
}

// setIncrementalValidationPrefix scopes a storage client to the incremental
// backup's own directory before the existence check lists it.
func (opts *restorerOptions) setIncrementalValidationPrefix(storageClient storage.Storage) {
	if opts.bcp.GetType() != api.BackupTypeIncremental {
		return
	}

	_, prefix := opts.bcp.Status.Destination.BucketAndPrefix()
	storageClient.SetPrefix(prefix)
}

// IncrementalChain resolves the chain an incremental restore applies and checks
// that it can be restored: its base is in storage, and its incrementals follow
// each other without a gap. It returns nil for a full restore.
//
// It lists storage and asks the xtrabackup sidecar, so it runs once, before the
// cluster is stopped. Every later step reads the chain from the restore's status.
func (opts *restorerOptions) IncrementalChain(ctx context.Context) (*api.RestoreIncrementalChain, error) {
	if err := opts.validateIncrementalRestore(); err != nil {
		return nil, err
	}
	if opts.bcp.GetType() != api.BackupTypeIncremental {
		return nil, nil
	}

	base, incrementals, err := opts.resolveIncrementalChain(ctx)
	if err != nil {
		return nil, err
	}
	chain := &api.RestoreIncrementalChain{Base: base, Incrementals: incrementals}

	if err := opts.validateIncrementalBase(ctx, chain.Base); err != nil {
		return nil, err
	}
	if err := opts.validateIncrementalChainLSNs(ctx, chain); err != nil {
		return nil, err
	}

	return chain, nil
}

func (opts *restorerOptions) validateIncrementalBase(ctx context.Context, baseDest api.PXCBackupDestination) error {
	storageOpts, err := storage.GetOptionsFromBackup(ctx, opts.k8sClient, opts.cluster, opts.bcp)
	if err != nil {
		return errors.Wrap(err, "failed to get storage options")
	}
	storageClient, err := opts.newStorageClient(ctx, storageOpts)
	if err != nil {
		return errors.Wrap(err, "failed to create storage client")
	}

	_, basePrefix := baseDest.BucketAndPrefix()
	storageClient.SetPrefix(basePrefix)

	objs, err := storageClient.ListObjects(ctx, backupListPath(storageClient.GetPrefix(), baseDest))
	if err != nil {
		return errors.Wrap(err, "failed to list base backup objects")
	}
	if len(objs) == 0 {
		return errors.Errorf("base backup %s of incremental backup %s not found", baseDest, opts.bcp.Status.Destination)
	}

	return nil
}

// resolveIncrementalChain discovers every incremental backup in the chain up to and
// including the target backup, and returns the base destination plus the ordered
// incremental paths (bucket-relative).
func (opts *restorerOptions) resolveIncrementalChain(ctx context.Context) (api.PXCBackupDestination, []string, error) {
	dest := opts.bcp.Status.Destination
	baseDest := dest.IncrementalBaseDestination()

	incrementalsDir := dest.IncrementalsDir()
	if incrementalsDir == "" {
		return "", nil, errors.New("could not parse incremental destination path")
	}

	storageOpts, err := storage.GetOptionsFromBackup(ctx, opts.k8sClient, opts.cluster, opts.bcp)
	if err != nil {
		return "", nil, errors.Wrap(err, "failed to get storage options")
	}
	storageClient, err := opts.newStorageClient(ctx, storageOpts)
	if err != nil {
		return "", nil, errors.Wrap(err, "failed to create storage client")
	}

	// The storage client is built from the *incremental* destination, so its
	// prefix is scoped inside the ".incr/" directory (e.g. "pfx/base-full.incr/").
	// Listing the chain with that prefix still in place finds nothing, and
	// listing with an empty prefix scans the whole bucket. Reset it to the base
	// backup's prefix so the chain directory lists as "<base>.incr/".
	_, basePrefix := baseDest.BucketAndPrefix()
	storageClient.SetPrefix(basePrefix)

	listPrefix := baseDest.BackupName() + api.IncrementalDirSuffix + "/"
	objects, err := storageClient.ListObjects(ctx, listPrefix)
	if err != nil {
		return "", nil, errors.Wrap(err, "failed to list incremental backups")
	}

	var names []string
	for _, obj := range objects {
		rel, ok := strings.CutPrefix(obj, listPrefix)
		if !ok {
			// Belongs to a different base backup.
			continue
		}

		name, file, _ := strings.Cut(rel, "/")
		if name == "" || !strings.HasSuffix(name, api.IncrementalLeafSuffix) {
			continue
		}
		// xtrabackup_info is uploaded last, so its presence is the only
		// "upload completed" marker available.
		if !strings.HasPrefix(file, incrementalUploadMarkerPrefix) {
			continue
		}

		names = append(names, name)
	}
	slices.Sort(names)
	names = slices.Compact(names)

	var incrementals []string
	// Leaf names embed a fixed-width timestamp, so lexicographic order is
	// chronological order within a chain.
	for _, name := range names {
		if name > dest.BackupName() {
			break
		}
		incrementals = append(incrementals, incrementalsDir+name)
	}

	if len(incrementals) == 0 {
		return "", nil, errors.Errorf("no incremental backups found in chain for %s", dest)
	}

	// Ensure that the chain we resolved ends at the targeted incremental backup
	wantLast := incrementalsDir + dest.BackupName()
	if last := incrementals[len(incrementals)-1]; last != wantLast {
		return "", nil, errors.Errorf(
			"backup %s is not a complete member of its chain: the chain resolves only up to %s, so %s was never fully uploaded",
			dest, last, dest.BackupName())
	}

	return baseDest, incrementals, nil
}

func (opts *restorerOptions) ValidateJob(ctx context.Context, job *batchv1.Job) error {
	cl := opts.k8sClient

	secrets := []string{}
	for _, container := range job.Spec.Template.Spec.Containers {
		for _, env := range container.Env {
			if env.ValueFrom != nil && env.ValueFrom.SecretKeyRef != nil && env.ValueFrom.SecretKeyRef.Name != "" {
				secrets = append(secrets, env.ValueFrom.SecretKeyRef.Name)
			}
		}
	}

	notExistingSecrets := make(map[string]struct{})
	for _, secret := range secrets {
		err := cl.Get(ctx, types.NamespacedName{
			Name:      secret,
			Namespace: job.Namespace,
		}, new(corev1.Secret))
		if err != nil {
			if k8serrors.IsNotFound(err) {
				notExistingSecrets[secret] = struct{}{}
				continue
			}
			return err
		}
	}
	if len(notExistingSecrets) > 0 {
		secrets := make([]string, 0, len(notExistingSecrets))
		for k := range notExistingSecrets {
			secrets = append(secrets, k)
		}
		sort.StringSlice(secrets).Sort()
		return errors.Errorf("secrets %s not found", strings.Join(secrets, ", "))
	}

	return nil
}

// validateCloudPITRTarget validates the PITR target of an object-storage backup.
func (opts *restorerOptions) validateCloudPITRTarget(ctx context.Context) error {
	bcp := opts.bcp

	isDate := opts.cr.Spec.PITR != nil && opts.cr.Spec.PITR.Type == api.PITRTypeDate
	// With backupSource, the latest restorable time is already set from the target date.
	if isDate && opts.cr.Spec.BackupSource == nil && bcp.GetType() == api.BackupTypeIncremental {
		latest, err := opts.baseLatestRestorableTime(ctx)
		if err != nil {
			return errors.Wrap(err, "get latest restorable time of the base backup")
		}
		bcp = bcp.DeepCopy()
		bcp.Status.LatestRestorableTime = latest
	}

	return validatePITRTarget(bcp, opts.cr)
}

// baseLatestRestorableTime returns the latest restorable time of the full backup
// that the incremental backup is chained to, because it's tracked only on full
// backups. It returns nil if the base backup object doesn't exist.
func (opts *restorerOptions) baseLatestRestorableTime(ctx context.Context) (*metav1.Time, error) {
	// The backup may belong to a different cluster than the one being restored.
	sourceCluster := &api.PerconaXtraDBCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      opts.bcp.Spec.PXCCluster,
			Namespace: opts.bcp.Namespace,
		},
	}
	baseDest := opts.bcp.Status.Destination.IncrementalBaseDestination()

	base, err := backup.GetBackupByDestinationLeaf(ctx, opts.k8sClient, sourceCluster,
		opts.bcp.Status.IntoBackupStorageSpec(), baseDest.BackupName())
	if err != nil {
		if errors.Is(err, backup.ErrBaseBackupNotFound) {
			return nil, nil
		}
		return nil, errors.Wrap(err, "get base backup")
	}

	return base.Status.LatestRestorableTime, nil
}

func validatePITRTarget(
	backup *api.PerconaXtraDBClusterBackup,
	restore *api.PerconaXtraDBClusterRestore,
) error {
	if restore.Spec.PITR == nil {
		return nil
	}

	switch restore.Spec.PITR.Type {
	case api.PITRTypeDate:
		return validatePITRDatetime(backup, restore.Spec.PITR.Date)
	}
	return nil
}

func validatePITRDatetime(
	backup *api.PerconaXtraDBClusterBackup,
	target string,
) error {
	targetTime, err := time.Parse(time.DateTime, target)
	if err != nil {
		return errors.Wrap(err, "parse datetime")
	}

	if backup.Status.LatestRestorableTime.IsZero() {
		return errors.New("latest restorable time is not known")
	}

	if backup.Status.LatestRestorableTime.Time.Before(targetTime) {
		return errors.New("target datetime is after the latest restorable time")
	}

	// Binlogs can only be replayed forward from the backup.
	if backup.GetType() == api.BackupTypeIncremental &&
		backup.Status.CompletedAt != nil && targetTime.Before(backup.Status.CompletedAt.Time) {
		return errors.New("target datetime is before the completion time of the incremental backup, use an earlier backup")
	}
	return nil
}
