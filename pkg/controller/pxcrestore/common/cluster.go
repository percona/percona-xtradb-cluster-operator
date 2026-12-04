package common

import (
	"context"

	"github.com/pkg/errors"
	"k8s.io/apimachinery/pkg/types"
	k8sretry "k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	api "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/k8s"
)

// RecordClusterSizes saves the cluster's PXC, HAProxy and ProxySQL sizes and
// its unsafe flags in the restore's status, so that StartCluster can put them
// back after the restore.
func RecordClusterSizes(cr *api.PerconaXtraDBClusterRestore, cluster *api.PerconaXtraDBCluster) {
	cr.Status.PXCSize = cluster.Spec.PXC.Size
	if cluster.Spec.ProxySQL != nil {
		cr.Status.ProxySQLSize = cluster.Spec.ProxySQL.Size
	}
	if cluster.Spec.HAProxy != nil {
		cr.Status.HAProxySize = cluster.Spec.HAProxy.Size
	}
	cr.Status.Unsafe = cluster.Spec.Unsafe
}

// StopCluster pauses the cluster, waits for its PXC pods to go, then deletes
// the data volume claims of every PXC pod but the first one and waits for
// them to go. It blocks until then.
func StopCluster(ctx context.Context, cl client.Client, cluster *api.PerconaXtraDBCluster) error {
	if err := k8s.PauseClusterWithWait(ctx, cl, cluster, true); err != nil {
		return errors.Wrapf(err, "stop cluster %s", cluster.Name)
	}
	return nil
}

// StartCluster unpauses the cluster with the sizes and unsafe flags that
// RecordClusterSizes saved in the restore's status. It reports whether the
// cluster has started: the operator has seen its current spec and PXC is
// ready. Until then it is to be called again.
func StartCluster(
	ctx context.Context,
	cl client.Client,
	cr *api.PerconaXtraDBClusterRestore,
	cluster *api.PerconaXtraDBCluster,
) (bool, error) {
	log := logf.FromContext(ctx)

	if cluster.Spec.Pause ||
		(cr.Status.PXCSize != 0 && cluster.Spec.PXC.Size != cr.Status.PXCSize) ||
		(cluster.Spec.HAProxy != nil && cr.Status.HAProxySize != 0 && cr.Status.HAProxySize != cluster.Spec.HAProxy.Size) ||
		(cluster.Spec.ProxySQL != nil && cr.Status.ProxySQLSize != 0 && cr.Status.ProxySQLSize != cluster.Spec.ProxySQL.Size) {
		if err := k8sretry.RetryOnConflict(k8sretry.DefaultRetry, func() error {
			current := new(api.PerconaXtraDBCluster)
			err := cl.Get(ctx, types.NamespacedName{Name: cluster.Name, Namespace: cluster.Namespace}, current)
			if err != nil {
				return errors.Wrap(err, "get cluster")
			}
			current.Spec.Pause = false
			current.Spec.PXC.Size = cr.Status.PXCSize
			current.Spec.Unsafe = cr.Status.Unsafe

			if current.Spec.ProxySQL != nil {
				current.Spec.ProxySQL.Size = cr.Status.ProxySQLSize
			}

			if current.Spec.HAProxy != nil {
				current.Spec.HAProxy.Size = cr.Status.HAProxySize
			}

			return cl.Update(ctx, current)
		}); err != nil {
			return false, errors.Wrap(err, "update cluster")
		}
		return false, nil
	}

	if cluster.Status.ObservedGeneration == cluster.Generation && cluster.Status.PXC.Status == api.AppStateReady {
		return true, nil
	}

	log.Info("Waiting for cluster to start", "cluster", cluster.Name)
	return false, nil
}
