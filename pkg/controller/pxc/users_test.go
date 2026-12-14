package pxc

import (
	"context"
	"io"
	"strconv"
	"testing"

	"github.com/hashicorp/go-version"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	restclient "k8s.io/client-go/rest"

	api "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/app/statefulset"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/users"
)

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
			assert.Equal(t, tt.want, monitorAuditAdminAnnotation(cr, version.Must(version.NewVersion(tt.mysql))))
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
