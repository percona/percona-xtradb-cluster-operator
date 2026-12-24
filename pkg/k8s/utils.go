package k8s

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	k8sErrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/naming"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/version"
)

const WatchNamespaceEnvVar = "WATCH_NAMESPACE"

// GetWatchNamespace returns the namespace the operator should be watching for changes
func GetWatchNamespace() (string, error) {
	ns, found := os.LookupEnv(WatchNamespaceEnvVar)
	if !found {
		return "", fmt.Errorf("%s must be set", WatchNamespaceEnvVar)
	}
	return ns, nil
}

// GetOperatorNamespace returns the namespace of the operator pod
func GetOperatorNamespace() (string, error) {
	nsBytes, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/namespace")
	if err != nil {
		return "", err
	}

	return strings.TrimSpace(string(nsBytes)), nil
}

func GetInitImage(ctx context.Context, cr *api.PerconaXtraDBCluster, cli client.Client) (string, error) {
	if len(cr.Spec.InitContainer.Image) > 0 {
		return cr.Spec.InitContainer.Image, nil
	}
	if len(cr.Spec.InitImage) > 0 {
		return cr.Spec.InitImage, nil
	}
	operatorPod, err := OperatorPod(ctx, cli)
	if err != nil {
		return "", errors.Wrap(err, "get operator deployment")
	}
	imageName, err := operatorImageName(&operatorPod)
	if err != nil {
		return "", err
	}
	if cr.CompareVersionWith(version.Version()) != 0 {
		imageName = imageWithTag(imageName, cr.Spec.CRVersion)
	}
	return imageName, nil
}

func LimitOrRequest(res corev1.ResourceRequirements, name corev1.ResourceName) *resource.Quantity {
	if q, ok := res.Limits[name]; ok {
		return &q
	}
	if q, ok := res.Requests[name]; ok {
		return &q
	}
	return nil
}

// imageWithTag replaces the tag and digest of image with tag. A ':' before
// the last '/' belongs to the registry host (registry:5000/...), not the tag.
func imageWithTag(image, tag string) string {
	if i := strings.Index(image, "@"); i >= 0 {
		image = image[:i]
	}
	if i := strings.LastIndex(image, ":"); i > strings.LastIndex(image, "/") {
		image = image[:i]
	}
	return image + ":" + tag
}

func IsPodReady(pod corev1.Pod) bool {
	for _, condition := range pod.Status.Conditions {
		if condition.Status != corev1.ConditionTrue {
			continue
		}
		if condition.Type == corev1.PodReady {
			return true
		}
	}
	return false
}

func operatorImageName(operatorPod *corev1.Pod) (string, error) {
	for _, c := range operatorPod.Spec.Containers {
		if c.Name == "percona-xtradb-cluster-operator" {
			return c.Image, nil
		}
	}
	return "", errors.New("operator image not found")
}

func GetSystemUserPassword(
	ctx context.Context,
	cl client.Reader,
	cluster *api.PerconaXtraDBCluster,
	user string,
) (string, error) {
	name := naming.InternalSecretName(cluster)

	secret := new(corev1.Secret)
	if err := cl.Get(ctx, types.NamespacedName{Namespace: cluster.Namespace, Name: name}, secret); err != nil {
		if k8sErrors.IsNotFound(err) {
			return "", errors.Wrapf(err, "get secret %s", name)
		}
		return "", errors.Wrapf(err, "get secret %s", name)
	}

	password := string(secret.Data[user])
	if password == "" {
		return "", errors.Errorf("secret %s has no password for user %s", name, user)
	}
	return password, nil
}
