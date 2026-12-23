package pxc

import (
	"context"
	"io"
	"strconv"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"
	v "github.com/hashicorp/go-version"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	restclient "k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/naming"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/app/statefulset"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/users"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/version"
)

func TestReplicationPassOutdatedOnReplica(t *testing.T) {
	cr := newReplicaCR(api.AppStateReady)
	cr.Spec.PMM = &api.PMMSpec{Enabled: true}
	cr.Status.PXC.Ready = 3
	cr.Status.PXC.Version = "8.0.42"
	secrets := &corev1.Secret{
		Data: map[string][]byte{
			users.Replication:    []byte("new"),
			users.PMMServerToken: []byte("token"),
		},
	}
	internalSecrets := newReplicaInternalSecret(users.Replication, "old")
	r := buildFakeClient([]runtime.Object{internalSecrets})
	r.newUserManagerFunc = mockUserManagers(t, nil, nil)

	require.NoError(t, r.handleReplicationUser(t.Context(), cr, secrets, internalSecrets, &userUpdateActions{}))
	require.NoError(t, r.handlePMMUser(t.Context(), cr, secrets, internalSecrets, &userUpdateActions{}))

	got := &corev1.Secret{}
	require.NoError(t, r.client.Get(t.Context(), client.ObjectKeyFromObject(internalSecrets), got))
	assert.Equal(t, "new", string(got.Data[users.Replication]))
	assert.Equal(t, "token", string(got.Data[users.PMMServerToken]))
	assert.Contains(t, got.Annotations, naming.AnnotationReplicationPassOutdated)
	assert.Contains(t, got.Annotations, naming.AnnotationReplicationChannelPassOutdated)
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

func TestMySQLInitSecretDeletedOnReplica(t *testing.T) {
	tests := map[string]struct {
		isSource    bool
		wantDeleted bool
	}{
		"replica": {isSource: false, wantDeleted: true},
		"source":  {isSource: true, wantDeleted: false},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cr := newReplicaCR(api.AppStateReady)
			cr.Spec.PXC.ReplicationChannels[0].IsSource = tt.isSource
			initSecret := &corev1.Secret{
				Name: "cluster-mysql-init", Namespace: "ns",
			}
			r := buildFakeClient([]runtime.Object{initSecret})

			_, err := r.updateUsers(t.Context(), cr, &corev1.Secret{}, &corev1.Secret{})
			require.NoError(t, err)

			_, err = r.updateUsers(t.Context(), cr, &corev1.Secret{}, &corev1.Secret{})
			require.NoError(t, err)

			err = r.client.Get(t.Context(), client.ObjectKeyFromObject(initSecret), &corev1.Secret{})
			if tt.wantDeleted {
				assert.True(t, k8serrors.IsNotFound(err))
				return
			}
			assert.NoError(t, err)
		})
	}
}

type execCall struct {
	pod       string
	container string
	command   []string
}

type fakeExecClient struct {
	calls []execCall
}

func (f *fakeExecClient) Exec(pod *corev1.Pod, containerName string, command []string, _ io.Reader, _, _ io.Writer, _ bool) error {
	f.calls = append(f.calls, execCall{pod: pod.Name, container: containerName, command: command})
	return nil
}

func (f *fakeExecClient) PodLogs(context.Context, string, string, *corev1.PodLogOptions) ([]string, error) {
	return nil, nil
}

func (f *fakeExecClient) IsPodRunning(context.Context, string, string) (bool, error) {
	return true, nil
}

func (f *fakeExecClient) REST() restclient.Interface {
	return nil
}

func TestSyncPXCUsersWithProxySQL(t *testing.T) {
	tests := []struct {
		name             string
		crVersion        string
		schedulerEnabled bool
		expected         []string
	}{
		{
			name:      "proxysql-admin before 1.21.0 adds query rules",
			crVersion: "1.20.0",
			expected:  []string{"proxysql-admin", "--syncusers", "--add-query-rule"},
		},
		{
			name:      "proxysql-admin since 1.21.0 does not add query rules",
			crVersion: "1.21.0",
			expected:  []string{"proxysql-admin", "--syncusers"},
		},
		{
			name:             "percona-scheduler-admin before 1.21.0 adds query rules",
			crVersion:        "1.20.0",
			schedulerEnabled: true,
			expected: []string{
				"percona-scheduler-admin",
				"--config-file=" + statefulset.SchedulerConfigPath,
				"--syncusers",
				"--add-query-rule",
			},
		},
		{
			name:             "percona-scheduler-admin since 1.21.0 does not add query rules",
			crVersion:        "1.21.0",
			schedulerEnabled: true,
			expected: []string{
				"percona-scheduler-admin",
				"--config-file=" + statefulset.SchedulerConfigPath,
				"--syncusers",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cr := newCR("some-name", "some-ns")
			cr.Spec.CRVersion = tt.crVersion
			cr.Spec.ProxySQL.Enabled = true
			cr.Spec.ProxySQL.Size = 2
			cr.Spec.ProxySQL.Scheduler.Enabled = tt.schedulerEnabled
			cr.Status.Status = api.AppStateReady
			cr.Status.PXC.Ready = 3
			cr.Status.ProxySQL.Status = api.AppStateReady

			objs := []runtime.Object{cr}
			for _, name := range []string{"some-name-proxysql-0", "some-name-proxysql-1"} {
				objs = append(objs, &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: cr.Namespace},
				})
			}

			execCli := &fakeExecClient{}
			r := buildFakeClient(objs)
			r.clientcmd = execCli

			err := r.syncPXCUsersWithProxySQL(context.Background(), cr)
			require.NoError(t, err)

			require.Len(t, execCli.calls, 2)
			for i, call := range execCli.calls {
				assert.Equal(t, cr.Name+"-proxysql-"+strconv.Itoa(i), call.pod)
				assert.Equal(t, "proxysql", call.container)
				assert.Equal(t, tt.expected, call.command)
			}
		})
	}
}

func TestMonitorAuditAdminAnnotation(t *testing.T) {
	tests := []struct {
		name      string
		crVersion string
		mysql     string
		want      string
	}{
		{"8.4 keeps the 1.20.0 annotation", "1.20.0", "8.4.11-11.1", "grant-for-1.20.0-audit-admin"},
		{"8.4 at 1.21.0 keeps the 1.20.0 annotation", "1.21.0", "8.4.11-11.1", "grant-for-1.20.0-audit-admin"},
		{"8.0 at 1.21.0", "1.21.0", "8.0.46-37.1", "grant-for-1.21.0-audit-admin"},
		{"8.0 below 1.21.0", "1.20.0", "8.0.46-37.1", ""},
		{"5.7 at 1.21.0", "1.21.0", "5.7.44-31.65", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cr := newCR("c", "ns")
			cr.Spec.CRVersion = tt.crVersion
			assert.Equal(t, tt.want, monitorAuditAdminAnnotation(cr, v.Must(v.NewVersion(tt.mysql))))
		})
	}
}

func TestXtrabackupGrants(t *testing.T) {
	tests := map[string]struct {
		crVersion string
		want      []string
	}{
		"1.15.0 keeps legacy grants": {
			crVersion: "1.15.0",
			want:      users.XtrabackupLegacyGrants(),
		},
		"1.20.0 keeps legacy grants": {
			crVersion: "1.20.0",
			want:      users.XtrabackupLegacyGrants(),
		},
		"1.21.0 uses reduced grants": {
			crVersion: "1.21.0",
			want:      users.XtrabackupGrants(),
		},
		"1.22.0 uses reduced grants": {
			crVersion: "1.22.0",
			want:      users.XtrabackupGrants(),
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cr := &api.PerconaXtraDBCluster{Spec: api.PerconaXtraDBClusterSpec{CRVersion: tt.crVersion}}
			assert.Equal(t, tt.want, xtrabackupGrants(cr))
		})
	}
}

var (
	errMySQLUnreachable  = errors.New("dial tcp: connection refused")
	errMySQLAccessDenied = &mysql.MySQLError{Number: 1045, Message: "Access denied"}
)

func mockUserManagers(t *testing.T, pxc, proxysql func(sqlmock.Sqlmock)) func(addr, user, pass string, timeout int32) (users.Manager, error) {
	return func(addr, _, _ string, _ int32) (users.Manager, error) {
		db, mock, err := sqlmock.New(sqlmock.MonitorPingsOption(true), sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
		require.NoError(t, err)

		if strings.HasSuffix(addr, ":6032") {
			require.NotNil(t, proxysql, "unexpected connection to ProxySQL")
			proxysql(mock)
		} else {
			require.NotNil(t, pxc, "unexpected connection to PXC")
			pxc(mock)
		}
		mock.ExpectClose()
		t.Cleanup(func() { assert.NoError(t, mock.ExpectationsWereMet()) })

		return users.NewManagerFromDB(db), nil
	}
}

func newReplicaCR(state api.AppState) *api.PerconaXtraDBCluster {
	return &api.PerconaXtraDBCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "ns"},
		Spec: api.PerconaXtraDBClusterSpec{
			CRVersion: version.Version(),
			PXC: &api.PXCSpec{
				PodSpec:             &api.PodSpec{},
				ReplicationChannels: []api.ReplicationChannel{{Name: "ch", IsSource: false}},
			},
		},
		Status: api.PerconaXtraDBClusterStatus{Status: state},
	}
}

func newReplicaInternalSecret(user, pass string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "internal-cluster", Namespace: "ns"},
		Data: map[string][]byte{
			users.ProxyAdmin: []byte("admin"),
			user:             []byte(pass),
		},
	}
}

func TestHandleMonitorUserOnReplica(t *testing.T) {
	tests := map[string]struct {
		state    api.AppState
		pingErr  error
		wantPass string
		wantErr  error
	}{
		"ready, password replicated": {
			state:    api.AppStateReady,
			wantPass: "new",
		},
		"ready, password not replicated": {
			state:    api.AppStateReady,
			pingErr:  errMySQLAccessDenied,
			wantPass: "old",
		},
		"ready, pxc unreachable": {
			state:    api.AppStateReady,
			pingErr:  errMySQLUnreachable,
			wantPass: "old",
			wantErr:  errMySQLUnreachable,
		},
		"not ready because probes fail with the old password": {
			state:    api.AppStateInit,
			wantPass: "new",
		},
		"error, password replicated": {
			state:    api.AppStateError,
			wantPass: "new",
		},
		"not ready, password not replicated": {
			state:    api.AppStateInit,
			pingErr:  errMySQLAccessDenied,
			wantPass: "old",
		},
		"not ready, pxc unreachable": {
			state:    api.AppStateInit,
			pingErr:  errMySQLUnreachable,
			wantPass: "old",
		},
		"paused": {
			state:    api.AppStatePaused,
			pingErr:  errMySQLUnreachable,
			wantPass: "old",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cr := newReplicaCR(tt.state)
			cr.Status.PXC.Ready = 3
			cr.Status.PXC.Version = "8.0.42"
			secrets := &corev1.Secret{Data: map[string][]byte{users.Monitor: []byte("new")}}
			internalSecrets := newReplicaInternalSecret(users.Monitor, "old")
			r := buildFakeClient([]runtime.Object{internalSecrets})
			r.newUserManagerFunc = mockUserManagers(t, func(mock sqlmock.Sqlmock) { mock.ExpectPing().WillReturnError(tt.pingErr) }, nil)

			err := r.handleMonitorUser(t.Context(), cr, secrets, internalSecrets, &userUpdateActions{})
			require.ErrorIs(t, err, tt.wantErr)

			got := &corev1.Secret{}
			require.NoError(t, r.client.Get(t.Context(), client.ObjectKeyFromObject(internalSecrets), got))
			assert.Equal(t, tt.wantPass, string(got.Data[users.Monitor]))
			assert.NotContains(t, got.Annotations, naming.AnnotationProxySQLMonitorPassOutdated)
		})
	}
}

func TestHandleMonitorUserOnReplicaRetriesProxySQL(t *testing.T) {
	const updateMonitorPass = "UPDATE global_variables SET variable_value=? WHERE variable_name='mysql-monitor_password'"

	expectProxySQLFailure := func(mock sqlmock.Sqlmock) {
		mock.ExpectExec(updateMonitorPass).WillReturnError(errMySQLUnreachable)
	}
	expectProxySQLUpdate := func(mock sqlmock.Sqlmock) {
		ok := sqlmock.NewResult(0, 1)
		mock.ExpectExec(updateMonitorPass).WithArgs("new").WillReturnResult(ok)
		mock.ExpectExec("LOAD MYSQL VARIABLES TO RUNTIME").WillReturnResult(ok)
		mock.ExpectExec("SAVE MYSQL VARIABLES TO DISK").WillReturnResult(ok)
		mock.ExpectExec("UPDATE global_variables SET variable_value=? WHERE variable_name='admin-stats_credentials'").
			WithArgs(users.ProxyStats + ":new").WillReturnResult(ok)
		mock.ExpectExec("LOAD ADMIN VARIABLES TO RUNTIME").WillReturnResult(ok)
		mock.ExpectExec("SAVE ADMIN VARIABLES TO DISK").WillReturnResult(ok)
	}

	cr := newReplicaCR(api.AppStateInit)
	cr.Spec.ProxySQL = &api.ProxySQLSpec{PodSpec: api.PodSpec{Enabled: true, Size: 1}}
	internalSecrets := newReplicaInternalSecret(users.Monitor, "old")
	r := buildFakeClient([]runtime.Object{internalSecrets})

	r.newUserManagerFunc = mockUserManagers(t, func(mock sqlmock.Sqlmock) { mock.ExpectPing() }, expectProxySQLFailure)
	secrets := &corev1.Secret{Data: map[string][]byte{users.Monitor: []byte("new")}}
	actions := &userUpdateActions{}
	require.NoError(t, r.handleMonitorUser(t.Context(), cr, secrets, internalSecrets, actions))

	got := &corev1.Secret{}
	require.NoError(t, r.client.Get(t.Context(), client.ObjectKeyFromObject(internalSecrets), got))
	assert.True(t, actions.restartProxySQL)
	assert.Equal(t, "new", string(got.Data[users.Monitor]))
	assert.Contains(t, got.Annotations, naming.AnnotationProxySQLMonitorPassOutdated)

	r.newUserManagerFunc = mockUserManagers(t, func(mock sqlmock.Sqlmock) { mock.ExpectPing().WillReturnError(errMySQLAccessDenied) }, expectProxySQLUpdate)
	secrets.Data[users.Monitor] = []byte("not-replicated")
	require.NoError(t, r.handleMonitorUser(t.Context(), cr, secrets, got, &userUpdateActions{}))

	got = &corev1.Secret{}
	require.NoError(t, r.client.Get(t.Context(), client.ObjectKeyFromObject(internalSecrets), got))
	assert.Equal(t, "new", string(got.Data[users.Monitor]))
	assert.NotContains(t, got.Annotations, naming.AnnotationProxySQLMonitorPassOutdated)
}

func TestHandleSystemUsersOnReplica(t *testing.T) {
	type handler func(*ReconcilePerconaXtraDBCluster, context.Context, *api.PerconaXtraDBCluster, *corev1.Secret, *corev1.Secret, *userUpdateActions) error

	var (
		handleRoot       handler = (*ReconcilePerconaXtraDBCluster).handleRootUser
		handleOperator   handler = (*ReconcilePerconaXtraDBCluster).handleOperatorUser
		handleXtrabackup handler = (*ReconcilePerconaXtraDBCluster).handleXtrabackupUser
	)

	tests := map[string]struct {
		user              string
		handle            handler
		pingErr           error
		wantPass          string
		wantActions       userUpdateActions
		wantProxySQLSyncs int
	}{
		"root, password replicated": {
			user:              users.Root,
			handle:            handleRoot,
			wantPass:          "new",
			wantProxySQLSyncs: 1,
		},
		"root, password not replicated": {
			user:     users.Root,
			handle:   handleRoot,
			pingErr:  errMySQLAccessDenied,
			wantPass: "old",
		},
		"operator, password replicated": {
			user:        users.Operator,
			handle:      handleOperator,
			wantPass:    "new",
			wantActions: userUpdateActions{restartProxySQL: true},
		},
		"operator, password not replicated": {
			user:     users.Operator,
			handle:   handleOperator,
			pingErr:  errMySQLAccessDenied,
			wantPass: "old",
		},
		"xtrabackup, password replicated": {
			user:        users.Xtrabackup,
			handle:      handleXtrabackup,
			wantPass:    "new",
			wantActions: userUpdateActions{restartPXC: true},
		},
		"xtrabackup, password not replicated": {
			user:     users.Xtrabackup,
			handle:   handleXtrabackup,
			pingErr:  errMySQLAccessDenied,
			wantPass: "old",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cr := newReplicaCR(api.AppStateReady)
			cr.Spec.ProxySQL = &api.ProxySQLSpec{PodSpec: api.PodSpec{Enabled: true, Size: 1}}
			cr.Status.ProxySQL.Status = api.AppStateReady
			cr.Status.PXC.Ready = 3
			cr.Status.PXC.Version = "8.0.42"
			proxySQLPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "cluster-proxysql-0", Namespace: "ns"}}
			secrets := &corev1.Secret{Data: map[string][]byte{tt.user: []byte("new")}}

			execCli := &fakeExecClient{}
			internalSecrets := newReplicaInternalSecret(tt.user, "old")
			r := buildFakeClient([]runtime.Object{internalSecrets, proxySQLPod})
			r.clientcmd = execCli
			r.newUserManagerFunc = mockUserManagers(t, func(mock sqlmock.Sqlmock) { mock.ExpectPing().WillReturnError(tt.pingErr) }, nil)

			actions := userUpdateActions{}
			require.NoError(t, tt.handle(r, t.Context(), cr, secrets, internalSecrets, &actions))

			got := &corev1.Secret{}
			require.NoError(t, r.client.Get(t.Context(), client.ObjectKeyFromObject(internalSecrets), got))
			assert.Equal(t, tt.wantPass, string(got.Data[tt.user]))
			assert.Equal(t, tt.wantActions, actions)
			assert.Len(t, execCli.calls, tt.wantProxySQLSyncs)
		})
	}
}

func TestHandleReplicationUserAfterPromotion(t *testing.T) {
	expectNoOldPassword := func(mock sqlmock.Sqlmock) {
		mock.ExpectQuery("SELECT User_attributes FROM mysql.user WHERE user=?").WithArgs(users.Replication).
			WillReturnRows(sqlmock.NewRows([]string{"User_attributes"}).AddRow(nil))
	}
	expectPasswordUpdate := func(mock sqlmock.Sqlmock) {
		mock.ExpectBegin()
		mock.ExpectExec("ALTER USER ?@? IDENTIFIED BY ? RETAIN CURRENT PASSWORD PASSWORD HISTORY 0 PASSWORD REUSE INTERVAL 0 DAY").
			WithArgs(users.Replication, "%", "pass").WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectCommit()
	}
	expectOldPasswordDiscard := func(mock sqlmock.Sqlmock) {
		mock.ExpectBegin()
		mock.ExpectExec("ALTER USER ?@? DISCARD OLD PASSWORD").
			WithArgs(users.Replication, "%").WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectCommit()
	}

	cr := newReplicaCR(api.AppStateReady)
	cr.Spec.PXC.ReplicationChannels[0].IsSource = true

	secrets := &corev1.Secret{Data: map[string][]byte{users.Replication: []byte("pass")}}
	internalSecrets := newReplicaInternalSecret(users.Replication, "pass")
	internalSecrets.Annotations = map[string]string{
		naming.AnnotationReplicationPassOutdated:        "true",
		naming.AnnotationReplicationChannelPassOutdated: "true",
	}
	r := buildFakeClient([]runtime.Object{internalSecrets})

	connections := []func(sqlmock.Sqlmock){expectNoOldPassword, expectPasswordUpdate, expectOldPasswordDiscard}
	r.newUserManagerFunc = mockUserManagers(t, func(mock sqlmock.Sqlmock) {
		require.NotEmpty(t, connections, "unexpected connection to PXC")
		connections[0](mock)
		connections = connections[1:]
	}, nil)
	require.NoError(t, r.handleReplicationUser(t.Context(), cr, secrets, internalSecrets, &userUpdateActions{}))
	assert.Empty(t, connections)

	got := &corev1.Secret{}
	require.NoError(t, r.client.Get(t.Context(), client.ObjectKeyFromObject(internalSecrets), got))
	assert.Equal(t, "pass", string(got.Data[users.Replication]))
	assert.NotContains(t, got.Annotations, naming.AnnotationReplicationPassOutdated)
	assert.NotContains(t, got.Annotations, naming.AnnotationReplicationChannelPassOutdated)

	r.newUserManagerFunc = mockUserManagers(t, expectNoOldPassword, nil)
	require.NoError(t, r.handleReplicationUser(t.Context(), cr, secrets, got, &userUpdateActions{}))
}
