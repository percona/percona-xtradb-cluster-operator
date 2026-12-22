package xtrabackup

import (
	"context"

	"github.com/pkg/errors"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	pxcv1 "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/naming"
)

// SidecarServesTLS reports whether the xtrabackup sidecar in a pod serves TLS.
//
// It looks at the pod, not the cluster: a pod only picks up a change of the
// setting when it restarts, so during a rollout the two can differ. A pod that
// doesn't exist gets the cluster's setting if it comes back.
func SidecarServesTLS(ctx context.Context, cl client.Client, cluster *pxcv1.PerconaXtraDBCluster, podName string) (bool, error) {
	pod := new(corev1.Pod)
	err := cl.Get(ctx, types.NamespacedName{Namespace: cluster.Namespace, Name: podName}, pod)
	if k8serrors.IsNotFound(err) {
		return cluster.XtrabackupSidecarTLSEnabled(), nil
	}
	if err != nil {
		return false, errors.Wrapf(err, "get pod %s", podName)
	}
	return hasTLSDirs(pod.Spec), nil
}

// JobUsesTLS reports whether a backup job connects to the sidecar with TLS.
func JobUsesTLS(job *batchv1.Job) bool {
	return hasTLSDirs(job.Spec.Template.Spec)
}

// hasTLSDirs works for PXC and backup job pods: the container has the same name
// in both.
func hasTLSDirs(podSpec corev1.PodSpec) bool {
	for _, c := range podSpec.Containers {
		if c.Name != naming.ContainerNameXtrabackup {
			continue
		}
		for _, env := range c.Env {
			if env.Name == naming.EnvXtrabackupTLSDirs {
				return env.Value != ""
			}
		}
	}
	return false
}
