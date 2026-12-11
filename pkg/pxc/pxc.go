package pxc

import (
	"context"
	stderrors "errors"
	"fmt"
	"strings"
	"time"

	"github.com/pkg/errors"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/k8s"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/app/statefulset"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/queries"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/users"
)

var NoProxyDetectedError = errors.New("can't detect enabled proxy, please enable HAProxy or ProxySQL")

// WaitAndGetFirstReadyPodFQDN waits for all pods to be ready and returns the FQDN of the first ready pod
func WaitAndGetFirstReadyPodFQDN(ctx context.Context, cl client.Client, cr *api.PerconaXtraDBCluster) (string, error) {
	pod, err := WaitAndGetFirstReadyPod(ctx, cl, cr)
	if err != nil {
		return "", errors.Wrap(err, "failed to get first ready pod")
	}
	node := statefulset.NewNode(cr)
	sts := node.StatefulSet()
	return PodFQDN(pod, sts), nil
}

func WaitAndGetFirstReadyPod(ctx context.Context, cl client.Client, cr *api.PerconaXtraDBCluster) (string, error) {
	node := statefulset.NewNode(cr)
	podList := new(corev1.PodList)
	if err := cl.List(ctx, podList, &client.ListOptions{
		Namespace:     cr.Namespace,
		LabelSelector: labels.SelectorFromSet(node.Labels()),
	}); err != nil {
		return "", errors.Wrap(err, "get pod list")
	}

	readyPods := make([]corev1.Pod, 0)
	for _, pod := range podList.Items {
		if k8s.IsPodReady(pod) {
			readyPods = append(readyPods, pod)
		}
	}
	if len(readyPods) == 0 {
		return "", errors.New("no ready pxc pods")
	}
	if len(readyPods) != int(cr.Spec.PXC.Size) {
		return "", errors.New("waiting for all pxc pods to be ready")
	}
	return readyPods[0].GetName(), nil
}

// GetPrimaryPod returns the primary pod
func GetPrimaryPod(
	ctx context.Context,
	cl client.Client,
	cr *api.PerconaXtraDBCluster,
) (string, error) {
	conn, err := GetProxyConnection(ctx, cr, cl)
	if errors.Is(err, NoProxyDetectedError) && cr.Spec.PXC.Size == 1 {
		host, err := WaitAndGetFirstReadyPodFQDN(ctx, cl, cr)
		if err != nil {
			return "", errors.Wrap(err, "failed to get first ready pod")
		}
		return host, nil
	} else if err != nil {
		return "", errors.Wrap(err, "failed to get proxy connection")
	}
	defer conn.Close()

	if cr.HAProxyEnabled() {
		host, err := conn.Hostname()
		if err != nil {
			return "", err
		}

		return host, nil
	}
	host, err := conn.PrimaryHost()
	if err != nil && errors.Is(err, queries.ErrNotFound) && cr.IsReadOnly() {
		// Replica clusters have all nodes in the reader hostgroup (10).
		// There is no writer, so fall back to any online reader host.
		return conn.ReaderHost()
	}
	return host, err
}

func PodFQDN(pod string, sts *appsv1.StatefulSet) string {
	return fmt.Sprintf("%s.%s.%s", pod, sts.Name, sts.Namespace)
}

func ProxySQLPodsWithoutOnlineWriter(ctx context.Context, cl client.Client, cr *api.PerconaXtraDBCluster) ([]string, error) {
	var pods []string
	var errs []error
	for i := range cr.Spec.ProxySQL.Size {
		pod := fmt.Sprintf("%s-proxysql-%d", cr.Name, i)
		host := fmt.Sprintf("%s.%s-proxysql-unready.%s", pod, cr.Name, cr.Namespace)

		conn, err := queries.New(ctx, cl, cr.Namespace, "internal-"+cr.Name, users.ProxyAdmin, host, 6032, cr.Spec.ProxySQL.ReadinessProbes.TimeoutSeconds)
		if err != nil {
			errs = append(errs, errors.Wrapf(err, "connect to %s", pod))
			continue
		}

		count, err := conn.OnlineServersCount(queries.WriterHostgroupID)
		_ = conn.Close()
		if err != nil {
			errs = append(errs, errors.Wrapf(err, "count online servers in writer hostgroup on %s", pod))
			continue
		}

		if count == 0 {
			pods = append(pods, pod)
		}
	}
	return pods, stderrors.Join(errs...)
}

// GetProxyConnection returns a new connection through the proxy (ProxySQL or HAProxy)
func GetProxyConnection(ctx context.Context, cr *api.PerconaXtraDBCluster, cl client.Client) (queries.Database, error) {
	var database queries.Database
	var user, host string
	var port, proxySize int32

	if cr.ProxySQLEnabled() {
		user = users.ProxyAdmin
		host = fmt.Sprintf("%s-proxysql-unready.%s", cr.ObjectMeta.Name, cr.Namespace)
		proxySize = cr.Spec.ProxySQL.Size
		port = 6032
	} else if cr.HAProxyEnabled() {
		user = users.Monitor
		host = fmt.Sprintf("%s-haproxy.%s", cr.Name, cr.Namespace)
		proxySize = cr.Spec.HAProxy.Size

		hasKey, err := cr.ConfigHasKey("mysqld", "proxy_protocol_networks")
		if err != nil {
			return database, errors.Wrap(err, "check if config has proxy_protocol_networks key")
		}

		port = 3306
		if hasKey && cr.CompareVersionWith("1.6.0") >= 0 {
			port = 33062
		}
	} else {
		return database, NoProxyDetectedError
	}

	secrets := cr.Spec.SecretsName
	if cr.CompareVersionWith("1.6.0") >= 0 {
		secrets = "internal-" + cr.Name
	}

	for i := 0; ; i++ {
		db, err := queries.New(ctx, cl, cr.Namespace, secrets, user, host, port, cr.Spec.PXC.ReadinessProbes.TimeoutSeconds)
		if err != nil && i < int(proxySize) {
			time.Sleep(time.Second)
		} else if err != nil && i == int(proxySize) {
			return database, err
		} else {
			database = db
			break
		}
	}

	return database, nil
}

// SourceNode names a PXC pod to read from, both as the pod's name and as the
// DNS name used to reach it. Callers need both: the pod name is what a backup
// records so later work can be sent to the same node, while the FQDN is what
// the Job actually connects to.
type SourceNode struct {
	Pod  string
	FQDN string
}

// NewSourceNode describes a known pod of this cluster.
func NewSourceNode(cr *api.PerconaXtraDBCluster, pod string) SourceNode {
	return SourceNode{
		Pod:  pod,
		FQDN: PodFQDN(pod, statefulset.NewNode(cr).StatefulSet()),
	}
}

// GetNonPrimarySourceNode returns a node other than the cluster's primary,
// falling back to the primary when no other node can serve.
func GetNonPrimarySourceNode(
	ctx context.Context,
	cl client.Client,
	cr *api.PerconaXtraDBCluster,
) (SourceNode, error) {
	switch {
	case cr.HAProxyEnabled():
		return nonPrimaryHAProxyNode(ctx, cl, cr)
	case cr.ProxySQLEnabled():
		return nonPrimaryProxySQLNode(ctx, cl, cr)
	}

	pod, err := WaitAndGetFirstReadyPod(ctx, cl, cr)
	if err != nil {
		return SourceNode{}, errors.Wrap(err, "failed to get first ready pod")
	}

	return NewSourceNode(cr, pod), nil
}

func nonPrimaryHAProxyNode(ctx context.Context, cl client.Client, cr *api.PerconaXtraDBCluster) (SourceNode, error) {
	conn, err := GetProxyConnection(ctx, cr, cl)
	if err != nil {
		return SourceNode{}, errors.Wrap(err, "failed to get proxy connection")
	}
	defer conn.Close()

	primaryPod, err := conn.Hostname() // a pod name, not an FQDN
	if err != nil {
		return SourceNode{}, errors.Wrap(err, "failed to get primary host")
	}

	node := statefulset.NewNode(cr)
	podList := new(corev1.PodList)
	if err := cl.List(ctx, podList, &client.ListOptions{
		Namespace:     cr.Namespace,
		LabelSelector: labels.SelectorFromSet(node.Labels()),
	}); err != nil {
		return SourceNode{}, errors.Wrap(err, "get pod list")
	}

	for _, pod := range podList.Items {
		if pod.GetName() == primaryPod || !k8s.IsPodReady(pod) {
			continue
		}
		return NewSourceNode(cr, pod.GetName()), nil
	}

	// No other pod is ready, so the primary is the only node left.
	return NewSourceNode(cr, primaryPod), nil
}

func nonPrimaryProxySQLNode(ctx context.Context, cl client.Client, cr *api.PerconaXtraDBCluster) (SourceNode, error) {
	conn, err := GetProxyConnection(ctx, cr, cl)
	if err != nil {
		return SourceNode{}, errors.Wrap(err, "failed to get proxy connection")
	}
	defer conn.Close()

	hosts, err := conn.NonPrimaryHostsProxySQL()
	if err != nil {
		return SourceNode{}, errors.Wrap(err, "failed to get non-primary hosts")
	}

	if len(hosts) > 0 {
		return NewSourceNode(cr, podNameFromHost(hosts[0])), nil
	}

	// Every replica is shunned or offline; the primary is all that is left.
	primary, err := conn.PrimaryHost()
	if err != nil {
		return SourceNode{}, errors.Wrap(err, "failed to get primary host")
	}

	return NewSourceNode(cr, podNameFromHost(primary)), nil
}

func podNameFromHost(host string) string {
	pod, _, _ := strings.Cut(host, ".")
	return pod
}
