package pxcrestore

import (
	"context"

	"github.com/pkg/errors"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	api "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/features"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/k8s"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/app/statefulset"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/users"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/xtrabackup"
	xbscapi "github.com/percona/percona-xtradb-cluster-operator/pkg/xtrabackup/api"
)

// xtrabackupSidecarContainer is the name of the sidecar container in PXC pods.
const xtrabackupSidecarContainer = "xtrabackup"

// validateIncrementalChainLSNs checks, before the cluster is stopped, that each
// incremental in chain starts where the backup before it ended. A gap means a
// member is missing or incomplete, and the restore job would otherwise only
// find out after the datadir is wiped.
//
// The backups are read through an xtrabackup sidecar. When none can be reached
// (the sidecar is disabled, the cluster is down or paused, or its sidecar is too
// old), the check is skipped with a warning so that a broken cluster can still
// be restored.
func (opts *restorerOptions) validateIncrementalChainLSNs(ctx context.Context, chain *api.RestoreIncrementalChain) error {
	log := logf.FromContext(ctx).WithValues("namespace", opts.cr.Namespace, "restore", opts.cr.Name)
	skip := func(reason string) error {
		log.Info("WARNING: skipping the incremental chain LSN check, a missing backup in the chain will only be found by the restore job",
			"reason", reason)
		return nil
	}

	if !features.Enabled(ctx, features.XtrabackupSidecar) {
		return skip("the " + string(features.XtrabackupSidecar) + " feature gate is disabled")
	}

	host, err := opts.sidecarHost(ctx)
	if err != nil {
		return errors.Wrap(err, "find an xtrabackup sidecar")
	}
	if host == "" {
		return skip("no PXC pod has a running xtrabackup sidecar")
	}

	password, err := k8s.GetSystemUserPassword(ctx, opts.k8sClient, opts.cluster, users.Xtrabackup)
	if err != nil {
		return errors.Wrap(err, "get xtrabackup password")
	}

	xbClient, closeConn, err := opts.newXtrabackupClient(ctx, host, password)
	if err != nil {
		return skip("connect to the xtrabackup sidecar on " + host + ": " + err.Error())
	}
	defer closeConn() //nolint:errcheck

	members := append([]string{chain.Base.PathWithoutBucket()}, chain.Incrementals...)
	var prev *xbscapi.BackupInfo
	for i, dest := range members {
		info, err := opts.chainMemberInfo(ctx, xbClient, dest)
		if err != nil {
			if sidecarUnreachable(err) {
				return skip("ask the xtrabackup sidecar on " + host + " about " + dest + ": " + err.Error())
			}
			return errors.Wrapf(err, "read backup info of %s", dest)
		}

		if prev != nil && info.GetFromLsn() != prev.GetToLsn() {
			return errors.Errorf(
				"incremental backup %s starts at LSN %s, but %s before it in the chain ends at LSN %s: a backup between them is missing or incomplete",
				dest, info.GetFromLsn(), members[i-1], prev.GetToLsn())
		}
		prev = info
	}

	log.Info("Incremental chain is continuous", "base", chain.Base, "incrementals", len(chain.Incrementals))
	return nil
}

// chainMemberInfo asks the sidecar for the LSNs of the backup at dest. It reads
// the backup with the options the restore job will use: the restore's own,
// else its storage's.
func (opts *restorerOptions) chainMemberInfo(
	ctx context.Context,
	xbClient xtrabackup.Client,
	dest string,
) (*xbscapi.BackupInfo, error) {
	bcp := opts.bcp.DeepCopy()
	bcp.Spec.ContainerOptions = opts.cr.Spec.ContainerOptions

	cfg, err := xtrabackup.BackupConfigForDestination(ctx, opts.k8sClient, opts.cluster, bcp, dest)
	if err != nil {
		return nil, errors.Wrap(err, "build the sidecar config")
	}

	return xbClient.GetBackupInfo(ctx, &xbscapi.GetBackupInfoRequest{
		BackupConfig: cfg,
		// mysqld may well be down on a cluster that is being restored.
		SkipNodeServerUuid: true,
	})
}

// sidecarHost returns the FQDN of a PXC pod whose xtrabackup sidecar is
// running, or "" when there is none.
func (opts *restorerOptions) sidecarHost(ctx context.Context) (string, error) {
	pods := new(corev1.PodList)
	if err := opts.k8sClient.List(ctx, pods,
		client.InNamespace(opts.cluster.Namespace),
		client.MatchingLabelsSelector{Selector: labels.SelectorFromSet(statefulset.NewNode(opts.cluster).Labels())},
	); err != nil {
		return "", errors.Wrap(err, "list PXC pods")
	}

	for _, pod := range pods.Items {
		for _, cs := range pod.Status.ContainerStatuses {
			if cs.Name == xtrabackupSidecarContainer && cs.State.Running != nil {
				return pxc.NewSourceNode(opts.cluster, pod.Name).FQDN, nil
			}
		}
	}

	return "", nil
}

// sidecarUnreachable reports whether a call failed because no sidecar could
// answer it, rather than because of what it found in storage. Unimplemented
// comes from a sidecar too old to have GetBackupInfo.
func sidecarUnreachable(err error) bool {
	switch status.Code(err) {
	case codes.Unavailable, codes.DeadlineExceeded, codes.Canceled, codes.ResourceExhausted, codes.Unimplemented:
		return true
	default:
		return false
	}
}
