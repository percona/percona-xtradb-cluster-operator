package xtrabackup

import (
	"context"

	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/percona/percona-xtradb-cluster-operator/pkg/naming"
)

// SidecarServesTLS reports whether the xtrabackup sidecar in a pod serves TLS.
//
// It looks at the pod, not the cluster: a pod only picks up a change of the
// setting when it restarts, so during a rollout the two can differ.
func SidecarServesTLS(ctx context.Context, cl client.Client, namespace, podName string) (bool, error) {
	pod := new(corev1.Pod)
	if err := cl.Get(ctx, types.NamespacedName{Namespace: namespace, Name: podName}, pod); err != nil {
		return false, errors.Wrapf(err, "get pod %s", podName)
	}
	return sidecarServesTLS(pod), nil
}

func sidecarServesTLS(pod *corev1.Pod) bool {
	for _, c := range pod.Spec.Containers {
		if c.Name != naming.ContainerNameXtrabackup {
			continue
		}
		for _, env := range c.Env {
			if env.Name == naming.EnvXtrabackupTLSDir {
				return env.Value != ""
			}
		}
	}
	return false
}
