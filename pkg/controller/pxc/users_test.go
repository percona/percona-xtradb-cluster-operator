package pxc

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/naming"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/users"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/version"
)

func TestReplicationPassStaleOnReplica(t *testing.T) {
	cr := &api.PerconaXtraDBCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "ns"},
		Spec: api.PerconaXtraDBClusterSpec{
			CRVersion: version.Version(),
			PXC: &api.PXCSpec{
				PodSpec:             &api.PodSpec{},
				ReplicationChannels: []api.ReplicationChannel{{Name: "ch", IsSource: false}},
			},
			PMM: &api.PMMSpec{Enabled: true},
		},
	}
	secrets := &corev1.Secret{
		Data: map[string][]byte{
			users.Replication:    []byte("pass"),
			users.PMMServerToken: []byte("token"),
		},
	}
	internalSecrets := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "internal-cluster", Namespace: "ns"},
		Data:       map[string][]byte{users.Replication: []byte("pass")},
	}
	key := client.ObjectKeyFromObject(internalSecrets)

	r := buildFakeClient([]runtime.Object{internalSecrets.DeepCopy()})
	require.NoError(t, r.client.Get(t.Context(), key, internalSecrets))

	require.NoError(t, r.handleReplicationUser(t.Context(), cr, secrets, internalSecrets, &userUpdateActions{}))
	require.NoError(t, r.handlePMMUser(t.Context(), cr, secrets, internalSecrets, &userUpdateActions{}))

	got := &corev1.Secret{}
	require.NoError(t, r.client.Get(t.Context(), key, got))
	assert.Equal(t, "true", got.Annotations[naming.AnnotationReplicationPassStale])
	assert.Equal(t, "token", string(got.Data[users.PMMServerToken]))
}

func TestUpdateMySQLInitFileAppendsNewPassword(t *testing.T) {
	cr := &api.PerconaXtraDBCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "ns"},
	}
	user := &users.SysUser{Name: users.Root, Pass: "new", Hosts: []string{"localhost", "%"}}
	oldStatements := "ALTER USER 'root'@'localhost' IDENTIFIED BY 'old';\n" +
		"ALTER USER 'root'@'%' IDENTIFIED BY 'old';\n"
	initSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster-mysql-init", Namespace: "ns"},
		Data:       map[string][]byte{"init.sql": []byte(oldStatements)},
	}

	r := buildFakeClient([]runtime.Object{initSecret})
	require.NoError(t, r.updateMySQLInitFile(t.Context(), cr, &corev1.Secret{}, user))

	got := &corev1.Secret{}
	require.NoError(t, r.client.Get(t.Context(), client.ObjectKeyFromObject(initSecret), got))
	assert.Equal(t, oldStatements+
		"ALTER USER 'root'@'localhost' IDENTIFIED BY 'new';\n"+
		"ALTER USER 'root'@'%' IDENTIFIED BY 'new';\n",
		string(got.Data["init.sql"]))
}
