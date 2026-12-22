package naming

import api "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"

// InternalSecretName returns the name of the Secret the operator keeps
// the cluster's system user passwords in.
func InternalSecretName(cr *api.PerconaXtraDBCluster) string {
	return "internal-" + cr.Name
}
