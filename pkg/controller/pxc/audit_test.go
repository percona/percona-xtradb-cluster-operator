package pxc

import (
	"context"
	"encoding/json"
	"io"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	restclient "k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/naming"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/app/config"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/audit"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/queries"
)

type fakeAuditCluster struct {
	connects     int
	version      string
	installed    bool
	installedErr error
	legacy       bool
	account      string
	filters      map[string]uint64
	nextID       uint64
	rules        map[string]string
	mem          map[string]map[string]string
	refuse       map[string]bool
	refuseUser   map[string]bool
	setFilterErr error
	filtersErr   error
	rotateErr    map[string]error
	unreachable  map[string]bool
	notActive    map[string]bool
	noRows       map[string]bool
	noTables     bool
	log          []string
}

func newFakeAuditCluster() *fakeAuditCluster {
	return &fakeAuditCluster{
		version:     "8.0.46-37.1",
		installed:   true,
		account:     "operator@%",
		filters:     make(map[string]uint64),
		rules:       make(map[string]string),
		mem:         make(map[string]map[string]string),
		refuse:      make(map[string]bool),
		refuseUser:  make(map[string]bool),
		unreachable: make(map[string]bool),
		notActive:   make(map[string]bool),
		noRows:      make(map[string]bool),
		rotateErr:   make(map[string]error),
	}
}

func (f *fakeAuditCluster) Connect(_ context.Context, pod string) (audit.Node, error) {
	if f.unreachable[pod] {
		return nil, errors.Errorf("%s unreachable", pod)
	}
	f.connects++
	if f.mem[pod] == nil {
		f.mem[pod] = make(map[string]string)
	}
	return &fakeAuditNode{f: f, pod: pod}, nil
}

func (f *fakeAuditCluster) assign(pods []string, account, filter string) {
	if _, ok := f.filters[filter]; !ok {
		f.nextID++
		f.filters[filter] = f.nextID
	}
	f.rules[account] = filter
	for _, p := range pods {
		if f.mem[p] == nil {
			f.mem[p] = make(map[string]string)
		}
		f.mem[p][account] = filter
	}
}

func (f *fakeAuditCluster) count(suffix string) int {
	n := 0
	for _, w := range f.log {
		if strings.HasSuffix(w, suffix) {
			n++
		}
	}
	return n
}

type fakeAuditNode struct {
	f   *fakeAuditCluster
	pod string
}

func (n *fakeAuditNode) write(call string) { n.f.log = append(n.f.log, n.pod+":"+call) }

func (n *fakeAuditNode) Version() (string, error) { return n.f.version, nil }

func (n *fakeAuditNode) AuditInstalled(context.Context) (bool, error) {
	if n.f.installedErr != nil {
		return false, n.f.installedErr
	}
	return n.f.installed && !n.f.notActive[n.pod], nil
}

func (n *fakeAuditNode) AuditTablesExist(context.Context) (bool, error) {
	return !n.f.noTables, nil
}

func (n *fakeAuditNode) LegacyAuditPluginActive(context.Context) (bool, error) {
	return n.f.legacy, nil
}

func (n *fakeAuditNode) AuditFilters(context.Context) (map[string]uint64, error) {
	if n.f.noTables {
		return nil, errors.New("Table 'mysql.audit_log_filter' doesn't exist")
	}
	if n.f.filtersErr != nil {
		return nil, n.f.filtersErr
	}
	out := make(map[string]uint64)
	if n.f.noRows[n.pod] {
		return out, nil
	}
	for k, v := range n.f.filters {
		out[k] = v
	}
	return out, nil
}

func (n *fakeAuditNode) AuditRules(context.Context) ([]queries.AuditRule, error) {
	if n.f.noTables {
		return nil, errors.New("Table 'mysql.audit_log_user' doesn't exist")
	}
	if n.f.noRows[n.pod] {
		return nil, nil
	}
	accounts := make([]string, 0, len(n.f.rules))
	for a := range n.f.rules {
		accounts = append(accounts, a)
	}
	sort.Strings(accounts)
	var out []queries.AuditRule
	for _, a := range accounts {
		user, host := "%", "%"
		if a != "%" {
			user, host, _ = strings.Cut(a, "@")
		}
		out = append(out, queries.AuditRule{User: user, Host: host, Filter: n.f.rules[a]})
	}
	return out, nil
}

func (n *fakeAuditNode) AuditTablesSynced(ctx context.Context) (map[string]uint64, []queries.AuditRule, error) {
	filters, err := n.AuditFilters(ctx)
	if err != nil {
		return nil, nil, err
	}
	rules, err := n.AuditRules(ctx)
	if err != nil {
		return nil, nil, err
	}
	return filters, rules, nil
}

func (n *fakeAuditNode) AuditSetFilter(_ context.Context, name, _ string) error {
	n.write("set_filter(" + name + ")")
	if n.f.setFilterErr != nil {
		return n.f.setFilterErr
	}
	if n.f.refuse[name] {
		return &queries.AuditRefusedError{Call: "audit_log_filter_set_filter(" + name + ")", Answer: "ERROR: Incorrect rule definition"}
	}
	n.f.nextID++
	n.f.filters[name] = n.f.nextID
	return nil
}

func (n *fakeAuditNode) AuditRemoveFilter(_ context.Context, name string) error {
	n.write("remove_filter(" + name + ")")
	delete(n.f.filters, name)
	return nil
}

func (n *fakeAuditNode) AuditSetUser(_ context.Context, account, filter string) error {
	n.write("set_user(" + account + "," + filter + ")")
	if n.f.refuseUser[account] {
		return &queries.AuditRefusedError{Call: "audit_log_filter_set_user(" + account + ", " + filter + ")", Answer: "Can't initialize function 'audit_log_filter_set_user'; Wrong argument: user name part of user_name is too long, max length is 32"}
	}
	n.f.rules[account] = filter
	n.f.mem[n.pod][account] = filter
	return nil
}

func (n *fakeAuditNode) AuditRemoveUser(_ context.Context, account string) error {
	n.write("remove_user(" + account + ")")
	delete(n.f.rules, account)
	delete(n.f.mem[n.pod], account)
	return nil
}

func (n *fakeAuditNode) AuditFlush(context.Context) error {
	n.write("flush")
	m := make(map[string]string)
	for k, v := range n.f.rules {
		m[k] = v
	}
	n.f.mem[n.pod] = m
	return nil
}

func (n *fakeAuditNode) AuditRotate(context.Context) error {
	if err := n.f.rotateErr[n.pod]; err != nil {
		return err
	}
	n.write("rotate")
	return nil
}

func (n *fakeAuditNode) AuditSessionFilterID(context.Context) (uint64, error) {
	mem := n.f.mem[n.pod]
	filter, ok := mem[n.f.account]
	if !ok {
		filter = mem["%"]
	}
	return n.f.filters[filter], nil
}

func (n *fakeAuditNode) Close() error { return nil }

type fakeExec struct {
	commands []string
	stderr   string
	err      error
	onExec   func()
	logs     []string
}

func (e *fakeExec) Exec(pod *corev1.Pod, container string, command []string, _ io.Reader, _, stderr io.Writer, _ bool) error {
	e.commands = append(e.commands, pod.Name+"/"+container+":"+strings.Join(command, " "))
	_, _ = stderr.Write([]byte(e.stderr))
	if e.err != nil {
		return e.err
	}
	if e.onExec != nil {
		e.onExec()
	}
	return nil
}

func (e *fakeExec) PodLogs(context.Context, string, string, *corev1.PodLogOptions) ([]string, error) {
	return e.logs, nil
}

func (e *fakeExec) IsPodRunning(context.Context, string, string) (bool, error) { return true, nil }

func (e *fakeExec) REST() restclient.Interface { return nil }

var auditPodStart = time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC)

func auditCR() *api.PerconaXtraDBCluster {
	cr := newCR("audit", "ns")
	cr.Generation = 1
	cr.Spec.CRVersion = "1.21.0"
	cr.Spec.LogCollector = &api.LogCollectorSpec{Enabled: true}
	cr.Spec.PXC.AuditLog = &api.AuditLogSpec{Enabled: true}
	cr.Status.PXC.Version = "8.0.46"
	cr.Status.PXC.Ready = 3
	return cr
}

func auditPod(cr *api.PerconaXtraDBCluster, i int, ready bool) *corev1.Pod {
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      cr.Name + "-pxc-" + string(rune('0'+i)),
			Namespace: cr.Namespace,
			Labels:    naming.LabelsPXC(cr),
		},
		Status: corev1.PodStatus{
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: status}},
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:  naming.ContainerNamePXC,
				State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(auditPodStart.Add(time.Duration(i) * time.Minute))}},
			}},
		},
	}
}

func auditPods(cr *api.PerconaXtraDBCluster, ready int) []runtime.Object {
	var objs []runtime.Object
	for i := 0; i < 3; i++ {
		objs = append(objs, auditPod(cr, i, i < ready))
	}
	return objs
}

func auditFlagCM(cr *api.PerconaXtraDBCluster, value string) *corev1.ConfigMap {
	return config.NewConfigMap(cr, config.AuditFlagConfigMapName(cr.Name), "managed", value)
}

func auditReconciler(t *testing.T, fa *fakeAuditCluster, exec *fakeExec, objs ...runtime.Object) *ReconcilePerconaXtraDBCluster {
	t.Helper()
	s := scheme.Scheme
	s.AddKnownTypes(api.SchemeGroupVersion,
		&api.PerconaXtraDBCluster{},
		&api.PerconaXtraDBClusterBackup{},
		&api.PerconaXtraDBClusterBackupList{},
		&api.PerconaXtraDBClusterRestore{},
		&api.PerconaXtraDBClusterRestoreList{},
	)
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithRuntimeObjects(objs...).
		WithStatusSubresource(&api.PerconaXtraDBCluster{}).
		Build()
	if exec == nil {
		exec = &fakeExec{}
	}
	return &ReconcilePerconaXtraDBCluster{
		client:              cl,
		apiReader:           cl,
		scheme:              s,
		clientcmd:           exec,
		recorder:            record.NewFakeRecorder(20),
		newAuditClusterFunc: func(client.Client, *api.PerconaXtraDBCluster) audit.Cluster { return fa },
	}
}

func flagValue(t *testing.T, cl client.Client, cr *api.PerconaXtraDBCluster) (string, bool) {
	t.Helper()
	cm := &corev1.ConfigMap{}
	err := cl.Get(t.Context(), types.NamespacedName{Name: config.AuditFlagConfigMapName(cr.Name), Namespace: cr.Namespace}, cm)
	if k8serrors.IsNotFound(err) {
		return "", false
	}
	require.NoError(t, err)
	return cm.Data["managed"], true
}

func enabledStatus() *api.AuditLogStatus {
	return &api.AuditLogStatus{State: api.AuditLogStateEnabled, Ready: 3, Size: 3}
}

func enabledState(cr *api.PerconaXtraDBCluster, wanted []audit.Rule, lastChecked time.Time) *audit.State {
	pods := make(map[string]audit.PodState)
	for i, name := range auditPodNames(cr) {
		started := metav1.NewTime(auditPodStart.Add(time.Duration(i) * time.Minute))
		pods[name] = audit.PodState{RulesHash: audit.RulesHash(wanted), StartedAt: &started}
	}
	checked := metav1.NewTime(lastChecked)
	return &audit.State{
		RulesHash:   audit.RulesHash(wanted),
		LastChecked: &checked,
		Pods:        pods,
	}
}

func auditStateCM(t *testing.T, cr *api.PerconaXtraDBCluster, st *audit.State) *corev1.ConfigMap {
	t.Helper()
	data, err := json.Marshal(st)
	require.NoError(t, err)
	return config.NewConfigMap(cr, config.AuditStateConfigMapName(cr.Name), "state", string(data))
}

func putAuditState(t *testing.T, cl client.Client, cr *api.PerconaXtraDBCluster, st *audit.State) {
	t.Helper()
	cm := auditStateCM(t, cr, st)
	err := cl.Create(t.Context(), cm)
	if k8serrors.IsAlreadyExists(err) {
		err = cl.Update(t.Context(), cm)
	}
	require.NoError(t, err)
}

func editAuditState(t *testing.T, cl client.Client, cr *api.PerconaXtraDBCluster, edit func(st *audit.State)) {
	t.Helper()
	st := storedAuditState(t, cl, cr)
	require.NotNil(t, st)
	edit(st)
	putAuditState(t, cl, cr, st)
}

func storedAuditState(t *testing.T, cl client.Client, cr *api.PerconaXtraDBCluster) *audit.State {
	t.Helper()
	cm := &corev1.ConfigMap{}
	err := cl.Get(t.Context(), types.NamespacedName{Name: config.AuditStateConfigMapName(cr.Name), Namespace: cr.Namespace}, cm)
	if k8serrors.IsNotFound(err) {
		return nil
	}
	require.NoError(t, err)
	st := &audit.State{}
	require.NoError(t, json.Unmarshal([]byte(cm.Data["state"]), st))
	return st
}

func enabledFakeAudit(t *testing.T, cr *api.PerconaXtraDBCluster) (*fakeAuditCluster, []audit.Rule) {
	t.Helper()
	wanted, err := audit.WantedRules(cr.Spec.PXC.AuditLog)
	require.NoError(t, err)
	fa := newFakeAuditCluster()
	for _, r := range wanted {
		fa.assign(auditPodNames(cr), r.User, r.Filter)
	}
	return fa, wanted
}

func TestReconcileAuditLog_Guards(t *testing.T) {
	tests := []struct {
		name        string
		mutate      func(cr *api.PerconaXtraDBCluster)
		objs        func(cr *api.PerconaXtraDBCluster) []runtime.Object
		legacy      bool
		nodeVersion string
		state       api.AuditLogState
		message     string
		connects    int
	}{
		{
			name: "replica cluster",
			mutate: func(cr *api.PerconaXtraDBCluster) {
				cr.Spec.PXC.ReplicationChannels = []api.ReplicationChannel{{Name: "ch1", IsSource: false}}
			},
			state:   api.AuditLogStateError,
			message: "audit log is not supported on a replica cluster",
		},
		{
			name:    "PXC 5.7",
			mutate:  func(cr *api.PerconaXtraDBCluster) { cr.Status.PXC.Version = "5.7.44" },
			state:   api.AuditLogStateError,
			message: "audit log is not supported below PXC 8.0",
		},
		{
			name:    "PXC version not known yet",
			mutate:  func(cr *api.PerconaXtraDBCluster) { cr.Status.PXC.Version = "" },
			objs:    func(cr *api.PerconaXtraDBCluster) []runtime.Object { return auditPods(cr, 3) },
			state:   api.AuditLogStateEnabling,
			message: "waiting for the PXC version",
		},
		{
			name:        "pod on PXC 8.0 that does not replicate audit rules",
			objs:        func(cr *api.PerconaXtraDBCluster) []runtime.Object { return auditPods(cr, 3) },
			nodeVersion: "8.0.44-35.1",
			state:       api.AuditLogStateError,
			message:     "audit log requires PXC 8.0.45+ or 8.4.8+, found 8.0.44-35.1 on audit-pxc-0",
			connects:    1,
		},
		{
			name:        "pod on PXC 8.4 that does not replicate audit rules",
			objs:        func(cr *api.PerconaXtraDBCluster) []runtime.Object { return auditPods(cr, 3) },
			nodeVersion: "8.4.7-7.1",
			state:       api.AuditLogStateError,
			message:     "audit log requires PXC 8.0.45+ or 8.4.8+, found 8.4.7-7.1 on audit-pxc-0",
			connects:    1,
		},
		{
			name:    "definition not JSON",
			mutate:  func(cr *api.PerconaXtraDBCluster) { cr.Spec.PXC.AuditLog.Filter = `{"filter":` },
			state:   api.AuditLogStateError,
			message: "auditLog.filter",
		},
		{
			name: "update in progress",
			objs: func(cr *api.PerconaXtraDBCluster) []runtime.Object {
				return []runtime.Object{&appsv1.StatefulSet{
					ObjectMeta: metav1.ObjectMeta{Name: cr.Name + "-pxc", Namespace: cr.Namespace},
					Status:     appsv1.StatefulSetStatus{Replicas: 3, UpdatedReplicas: 2},
				}}
			},
			state:   api.AuditLogStateEnabling,
			message: "waiting for the update to finish",
		},
		{
			name: "backup running",
			objs: func(cr *api.PerconaXtraDBCluster) []runtime.Object {
				return []runtime.Object{&api.PerconaXtraDBClusterBackup{
					ObjectMeta: metav1.ObjectMeta{Name: "b1", Namespace: cr.Namespace},
					Spec:       api.PXCBackupSpec{PXCCluster: cr.Name},
					Status:     api.PXCBackupStatus{State: api.BackupRunning},
				}}
			},
			state:   api.AuditLogStateEnabling,
			message: "waiting for the running backup",
		},
		{
			name:    "no ready pod",
			objs:    func(cr *api.PerconaXtraDBCluster) []runtime.Object { return auditPods(cr, 0) },
			state:   api.AuditLogStateEnabling,
			message: "waiting for a ready pod",
		},
		{
			name:    "not all pods ready on enabling",
			objs:    func(cr *api.PerconaXtraDBCluster) []runtime.Object { return auditPods(cr, 2) },
			state:   api.AuditLogStateEnabling,
			message: "waiting for all pods to be ready",
		},
		{
			name:     "legacy plugin",
			objs:     func(cr *api.PerconaXtraDBCluster) []runtime.Object { return auditPods(cr, 3) },
			legacy:   true,
			state:    api.AuditLogStateError,
			message:  "the legacy audit_log plugin is active",
			connects: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cr := auditCR()
			if tt.mutate != nil {
				tt.mutate(cr)
			}
			objs := []runtime.Object{cr}
			if tt.objs != nil {
				objs = append(objs, tt.objs(cr)...)
			}
			fa := newFakeAuditCluster()
			fa.legacy = tt.legacy
			if tt.nodeVersion != "" {
				fa.version = tt.nodeVersion
			}
			r := auditReconciler(t, fa, nil, objs...)

			require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
			require.NotNil(t, cr.Status.AuditLog)
			assert.Equal(t, tt.state, cr.Status.AuditLog.State)
			assert.Contains(t, cr.Status.AuditLog.Message, tt.message)
			assert.Equal(t, tt.connects, fa.connects)
			assert.Empty(t, fa.log)
			_, exists := flagValue(t, r.client, cr)
			assert.False(t, exists)
		})
	}
}

func TestReconcileAuditLog_NeverEnabledDoesNothing(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(cr *api.PerconaXtraDBCluster)
	}{
		{
			name:   "no auditLog",
			mutate: func(cr *api.PerconaXtraDBCluster) { cr.Spec.PXC.AuditLog = nil },
		},
		{
			name:   "auditLog.enabled false",
			mutate: func(cr *api.PerconaXtraDBCluster) { cr.Spec.PXC.AuditLog.Enabled = false },
		},
		{
			name: "PXC 5.7",
			mutate: func(cr *api.PerconaXtraDBCluster) {
				cr.Spec.PXC.AuditLog = nil
				cr.Status.PXC.Version = "5.7.44"
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cr := auditCR()
			tt.mutate(cr)
			fa := newFakeAuditCluster()
			r := auditReconciler(t, fa, nil, append([]runtime.Object{cr}, auditPods(cr, 3)...)...)

			require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
			setAuditPodReady(t, r.client, cr, cr.Name+"-pxc-1", auditPodStart.Add(time.Hour))
			require.NoError(t, r.reconcileAuditLog(t.Context(), cr))

			assert.Equal(t, 0, fa.connects)
			assert.Nil(t, cr.Status.AuditLog)
			assert.Nil(t, storedAuditState(t, r.client, cr))
			_, exists := flagValue(t, r.client, cr)
			assert.False(t, exists)
		})
	}
}

func TestReconcileAuditLog_StatusLostWhileTheFlagIsOnRemovesTheRules(t *testing.T) {
	cr := auditCR()
	fa, _ := enabledFakeAudit(t, cr)
	cr.Spec.PXC.AuditLog.Enabled = false
	r := auditReconciler(t, fa, nil, append([]runtime.Object{cr, auditFlagCM(cr, "true")}, auditPods(cr, 3)...)...)

	require.NoError(t, r.reconcileAuditLog(t.Context(), cr))

	assert.Empty(t, fa.rules)
	value, _ := flagValue(t, r.client, cr)
	assert.Equal(t, "false", value)
	require.NotNil(t, cr.Status.AuditLog)
	assert.Equal(t, api.AuditLogStateDisabled, cr.Status.AuditLog.State)
}

func TestReconcileAuditLog_StatusLostWhileTheFlagIsOnWaitsForAllPods(t *testing.T) {
	cr := auditCR()
	fa, _ := enabledFakeAudit(t, cr)
	cr.Spec.PXC.AuditLog.Enabled = false
	r := auditReconciler(t, fa, nil, append([]runtime.Object{cr, auditFlagCM(cr, "true")}, auditPods(cr, 2)...)...)

	require.NoError(t, r.reconcileAuditLog(t.Context(), cr))

	require.NotNil(t, cr.Status.AuditLog)
	assert.Equal(t, api.AuditLogStateDisabling, cr.Status.AuditLog.State)
	assert.Contains(t, cr.Status.AuditLog.Message, "waiting for all pods to be ready")
	assert.EqualValues(t, 3, cr.Status.AuditLog.Size)
	assert.Contains(t, fa.rules, "%")
	value, _ := flagValue(t, r.client, cr)
	assert.Equal(t, "true", value)
}

func TestReconcileAuditLog_EnableWritesFlagAndStatus(t *testing.T) {
	cr := auditCR()
	fa := newFakeAuditCluster()
	r := auditReconciler(t, fa, nil, append([]runtime.Object{cr}, auditPods(cr, 3)...)...)

	require.NoError(t, r.reconcileAuditLog(t.Context(), cr))

	value, exists := flagValue(t, r.client, cr)
	require.True(t, exists)
	assert.Equal(t, "true", value)
	cm := &corev1.ConfigMap{}
	require.NoError(t, r.client.Get(t.Context(), types.NamespacedName{Name: "audit-audit-flag", Namespace: cr.Namespace}, cm))
	require.Len(t, cm.OwnerReferences, 1)
	assert.Equal(t, cr.Name, cm.OwnerReferences[0].Name)

	status := cr.Status.AuditLog
	require.NotNil(t, status)
	assert.Equal(t, api.AuditLogStateEnabled, status.State)
	assert.EqualValues(t, 3, status.Ready)
	assert.EqualValues(t, 3, status.Size)
	assert.Equal(t, audit.DefaultFilterName, fa.rules["%"])
	assert.Equal(t, 3, fa.count(":rotate"))

	stateCM := &corev1.ConfigMap{}
	require.NoError(t, r.client.Get(t.Context(), types.NamespacedName{Name: "audit-audit-state", Namespace: cr.Namespace}, stateCM))
	require.Len(t, stateCM.OwnerReferences, 1)
	assert.Equal(t, cr.Name, stateCM.OwnerReferences[0].Name)
	st := storedAuditState(t, r.client, cr)
	require.NotNil(t, st)
	assert.NotEmpty(t, st.RulesHash)
	assert.NotNil(t, st.LastChecked)
	assert.Len(t, st.Pods, 3)
}

func TestReconcileAuditLog_DisableRemovesAndClearsFlag(t *testing.T) {
	cr := auditCR()
	fa, wanted := enabledFakeAudit(t, cr)
	fa.assign(auditPodNames(cr), "app@%", "mine")
	cr.Status.AuditLog = enabledStatus()
	cr.Spec.PXC.AuditLog.Enabled = false
	r := auditReconciler(t, fa, nil, append([]runtime.Object{cr, auditFlagCM(cr, "true")}, auditPods(cr, 3)...)...)
	putAuditState(t, r.client, cr, enabledState(cr, wanted, time.Now()))

	require.NoError(t, r.reconcileAuditLog(t.Context(), cr))

	assert.Equal(t, map[string]string{"app@%": "mine"}, fa.rules)
	assert.NotContains(t, fa.filters, audit.DefaultFilterName)
	value, exists := flagValue(t, r.client, cr)
	require.True(t, exists)
	assert.Equal(t, "false", value)
	require.NotNil(t, cr.Status.AuditLog)
	assert.Equal(t, api.AuditLogStateDisabled, cr.Status.AuditLog.State)
	assert.Contains(t, cr.Status.AuditLog.Message, "app@% -> mine")
	assert.Equal(t, &audit.State{}, storedAuditState(t, r.client, cr))
}

func TestReconcileAuditLog_EnablesWithAndWithoutTheLogCollector(t *testing.T) {
	const notCollected = "log collector is disabled: audit records are not collected and are only in the audit files on each pod"
	tests := []struct {
		name    string
		mutate  func(cr *api.PerconaXtraDBCluster)
		message string
	}{
		{
			name:   "log collector on",
			mutate: func(*api.PerconaXtraDBCluster) {},
		},
		{
			name:    "log collector off",
			mutate:  func(cr *api.PerconaXtraDBCluster) { cr.Spec.LogCollector.Enabled = false },
			message: notCollected,
		},
		{
			name:    "log collector nil",
			mutate:  func(cr *api.PerconaXtraDBCluster) { cr.Spec.LogCollector = nil },
			message: notCollected,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cr := auditCR()
			tt.mutate(cr)
			fa := newFakeAuditCluster()
			r := auditReconciler(t, fa, nil, append([]runtime.Object{cr}, auditPods(cr, 3)...)...)

			require.NoError(t, r.reconcileAuditLog(t.Context(), cr))

			st := cr.Status.AuditLog
			require.NotNil(t, st)
			assert.Equal(t, api.AuditLogStateEnabled, st.State)
			assert.EqualValues(t, 3, st.Ready)
			assert.Equal(t, tt.message, st.Message)
			assert.Equal(t, map[string]string{"%": audit.DefaultFilterName}, fa.rules)
			assert.Equal(t, 3, fa.count(":rotate"))
			value, _ := flagValue(t, r.client, cr)
			assert.Equal(t, "true", value)
		})
	}
}

func TestReconcileAuditLog_LogCollectorSwitchedOffKeepsTheRules(t *testing.T) {
	cr := auditCR()
	fa, wanted := enabledFakeAudit(t, cr)
	cr.Status.AuditLog = enabledStatus()
	cr.Spec.LogCollector.Enabled = false
	pods := auditPods(cr, 3)
	for _, p := range pods {
		p.(*corev1.Pod).Status.ContainerStatuses[0].State.Running.StartedAt = metav1.NewTime(auditPodStart.Add(time.Hour))
	}
	r := auditReconciler(t, fa, nil, append([]runtime.Object{cr, auditFlagCM(cr, "true")}, pods...)...)
	putAuditState(t, r.client, cr, enabledState(cr, wanted, time.Now().Add(-time.Minute)))

	require.NoError(t, r.reconcileAuditLog(t.Context(), cr))

	assert.Equal(t, map[string]string{"%": audit.DefaultFilterName}, fa.rules)
	assert.Contains(t, fa.filters, audit.DefaultFilterName)
	assert.Empty(t, fa.log)
	value, _ := flagValue(t, r.client, cr)
	assert.Equal(t, "true", value)
	assert.Equal(t, api.AuditLogStateEnabled, cr.Status.AuditLog.State)
	assert.EqualValues(t, 3, cr.Status.AuditLog.Ready)
	assert.Equal(t, "log collector is disabled: audit records are not collected and are only in the audit files on each pod", cr.Status.AuditLog.Message)
}

func TestReconcileAuditLog_WaitsWhileARestoreRuns(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, cr *api.PerconaXtraDBCluster) (*fakeAuditCluster, *audit.State)
		state api.AuditLogState
	}{
		{
			name: "field on, no rules in the restored data",
			setup: func(*testing.T, *api.PerconaXtraDBCluster) (*fakeAuditCluster, *audit.State) {
				return newFakeAuditCluster(), nil
			},
			state: api.AuditLogStateEnabled,
		},
		{
			name: "field off, operator rules in the restored data",
			setup: func(t *testing.T, cr *api.PerconaXtraDBCluster) (*fakeAuditCluster, *audit.State) {
				fa, wanted := enabledFakeAudit(t, cr)
				cr.Status.AuditLog = enabledStatus()
				cr.Spec.PXC.AuditLog.Enabled = false
				return fa, enabledState(cr, wanted, time.Now().Add(-time.Minute))
			},
			state: api.AuditLogStateDisabled,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cr := auditCR()
			fa, st := tt.setup(t, cr)
			restore := &api.PerconaXtraDBClusterRestore{
				ObjectMeta: metav1.ObjectMeta{Name: "restore1", Namespace: cr.Namespace},
				Spec:       api.PerconaXtraDBClusterRestoreSpec{PXCCluster: cr.Name},
				Status:     api.PerconaXtraDBClusterRestoreStatus{State: api.RestoreStartCluster},
			}
			r := auditReconciler(t, fa, nil, append([]runtime.Object{cr, restore, auditFlagCM(cr, "true")}, auditPods(cr, 3)...)...)
			if st != nil {
				putAuditState(t, r.client, cr, st)
			}

			require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
			assert.Equal(t, 0, fa.connects)
			assert.Empty(t, fa.log)

			restore.Status.State = api.RestoreSucceeded
			require.NoError(t, r.client.Update(t.Context(), restore))
			require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
			assert.Equal(t, tt.state, cr.Status.AuditLog.State)
			assert.NotEmpty(t, fa.log)
		})
	}
}

func TestReconcileAuditLog_RestoreStuckBeforeStoppingTheClusterDoesNotBlock(t *testing.T) {
	cr := auditCR()
	fa := newFakeAuditCluster()
	restore := &api.PerconaXtraDBClusterRestore{
		ObjectMeta: metav1.ObjectMeta{Name: "restore1", Namespace: cr.Namespace},
		Spec:       api.PerconaXtraDBClusterRestoreSpec{PXCCluster: cr.Name},
		Status:     api.PerconaXtraDBClusterRestoreStatus{State: api.RestoreStarting},
	}
	r := auditReconciler(t, fa, nil, append([]runtime.Object{cr, restore, auditFlagCM(cr, "true")}, auditPods(cr, 3)...)...)

	require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
	assert.Equal(t, api.AuditLogStateEnabled, cr.Status.AuditLog.State)
	assert.NotEmpty(t, fa.log)
}

func TestReconcileAuditLog_SkipsWhenFresh(t *testing.T) {
	cr := auditCR()
	fa, wanted := enabledFakeAudit(t, cr)
	cr.Status.AuditLog = enabledStatus()
	r := auditReconciler(t, fa, nil, append([]runtime.Object{cr, auditFlagCM(cr, "true")}, auditPods(cr, 3)...)...)
	putAuditState(t, r.client, cr, enabledState(cr, wanted, time.Now().Add(-time.Minute)))

	require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
	assert.Equal(t, 0, fa.connects)
}

func TestReconcileAuditLog_StateIsReadPastAStaleCache(t *testing.T) {
	tests := map[string]func(cr *api.PerconaXtraDBCluster, key client.ObjectKey, obj client.Object) error{
		"no copy in the cache": func(_ *api.PerconaXtraDBCluster, key client.ObjectKey, _ client.Object) error {
			return k8serrors.NewNotFound(corev1.Resource("configmaps"), key.Name)
		},
		"an older copy in the cache": func(cr *api.PerconaXtraDBCluster, key client.ObjectKey, obj client.Object) error {
			old := config.NewConfigMap(cr, key.Name, "state", "{}")
			old.ResourceVersion = "1"
			old.DeepCopyInto(obj.(*corev1.ConfigMap))
			return nil
		},
	}
	for name, cached := range tests {
		t.Run(name, func(t *testing.T) {
			cr := auditCR()
			fa := newFakeAuditCluster()
			r := auditReconciler(t, fa, nil, append([]runtime.Object{cr}, auditPods(cr, 3)...)...)

			require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
			require.Equal(t, api.AuditLogStateEnabled, cr.Status.AuditLog.State)

			r.client = interceptor.NewClient(r.client.(client.WithWatch), interceptor.Funcs{
				Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if key.Name == config.AuditStateConfigMapName(cr.Name) {
						return cached(cr, key, obj)
					}
					return cl.Get(ctx, key, obj, opts...)
				},
			})
			connects := fa.connects
			flushes := fa.count(":flush")

			require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
			assert.Equal(t, connects, fa.connects)
			assert.Equal(t, flushes, fa.count(":flush"))
			assert.Equal(t, api.AuditLogStateEnabled, cr.Status.AuditLog.State)
		})
	}
}

func TestReconcileAuditLog_StateConfigMapThatCannotBeWritten(t *testing.T) {
	quota := func(name string) error {
		return k8serrors.NewForbidden(corev1.Resource("configmaps"), name, errors.New("exceeded quota: configmaps"))
	}
	stateCM := func(obj client.Object) bool {
		return obj.GetName() == config.AuditStateConfigMapName(auditCR().Name)
	}

	t.Run("not created, no SQL", func(t *testing.T) {
		cr := auditCR()
		fa := newFakeAuditCluster()
		r := auditReconciler(t, fa, nil, append([]runtime.Object{cr}, auditPods(cr, 3)...)...)
		r.client = interceptor.NewClient(r.client.(client.WithWatch), interceptor.Funcs{
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if stateCM(obj) {
					return quota(obj.GetName())
				}
				return cl.Create(ctx, obj, opts...)
			},
		})

		var err error
		for range 2 {
			err = r.reconcileAuditLog(t.Context(), cr)
			require.ErrorContains(t, err, "exceeded quota")
		}
		assert.Equal(t, 0, fa.connects)
		assert.Empty(t, fa.log)
		assert.Equal(t, api.AuditLogStateEnabling, cr.Status.AuditLog.State)
		assert.Equal(t, err.Error(), cr.Status.AuditLog.Message)
		_, exists := flagValue(t, r.client, cr)
		assert.False(t, exists)
	})

	t.Run("not updated, kept until written", func(t *testing.T) {
		cr := auditCR()
		fa := newFakeAuditCluster()
		r := auditReconciler(t, fa, nil, append([]runtime.Object{cr}, auditPods(cr, 3)...)...)
		deny := true
		r.client = interceptor.NewClient(r.client.(client.WithWatch), interceptor.Funcs{
			Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if deny && stateCM(obj) {
					return quota(obj.GetName())
				}
				return cl.Update(ctx, obj, opts...)
			},
		})

		require.ErrorContains(t, r.reconcileAuditLog(t.Context(), cr), "exceeded quota")
		assert.Equal(t, api.AuditLogStateEnabled, cr.Status.AuditLog.State)
		assert.Contains(t, cr.Status.AuditLog.Message, "write configmap/audit-audit-state")
		connects := fa.connects
		log := len(fa.log)

		require.ErrorContains(t, r.reconcileAuditLog(t.Context(), cr), "exceeded quota")
		assert.Equal(t, connects, fa.connects)
		assert.Len(t, fa.log, log)
		assert.Contains(t, cr.Status.AuditLog.Message, "write configmap/audit-audit-state")

		deny = false
		require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
		assert.Equal(t, connects, fa.connects)
		assert.Equal(t, api.AuditLogStateEnabled, cr.Status.AuditLog.State)
		assert.Empty(t, cr.Status.AuditLog.Message)
		st := storedAuditState(t, r.client, cr)
		require.NotNil(t, st)
		assert.NotEmpty(t, st.RulesHash)
		assert.Len(t, st.Pods, 3)
	})
}

func TestReconcileAuditLog_DisableWhileTheStateCannotBeWritten(t *testing.T) {
	refuse := func(obj client.Object) error {
		return k8serrors.NewForbidden(corev1.Resource("configmaps"), obj.GetName(), errors.New("denied by policy"))
	}

	t.Run("not updated, the disable still finishes", func(t *testing.T) {
		const foreign = "still recording by rules the operator did not create: app@% -> mine"
		cr := auditCR()
		fa, wanted := enabledFakeAudit(t, cr)
		fa.assign(auditPodNames(cr), "app@%", "mine")
		cr.Status.AuditLog = enabledStatus()
		cr.Spec.PXC.AuditLog.Enabled = false
		r := auditReconciler(t, fa, nil, append([]runtime.Object{cr, auditFlagCM(cr, "true")}, auditPods(cr, 3)...)...)
		putAuditState(t, r.client, cr, enabledState(cr, wanted, time.Now()))
		r.client = interceptor.NewClient(r.client.(client.WithWatch), interceptor.Funcs{
			Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if obj.GetName() == config.AuditStateConfigMapName(cr.Name) {
					return refuse(obj)
				}
				return cl.Update(ctx, obj, opts...)
			},
		})

		require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
		assert.Equal(t, api.AuditLogStateDisabled, cr.Status.AuditLog.State)
		assert.Equal(t, foreign, cr.Status.AuditLog.Message)
		assert.NotContains(t, fa.rules, "%")
		value, _ := flagValue(t, r.client, cr)
		assert.Equal(t, "false", value)
		connects := fa.connects

		require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
		assert.Equal(t, connects, fa.connects)
		assert.Equal(t, foreign, cr.Status.AuditLog.Message)
	})

	t.Run("no state ConfigMap, the disable creates none", func(t *testing.T) {
		cr := auditCR()
		fa, _ := enabledFakeAudit(t, cr)
		cr.Status.AuditLog = enabledStatus()
		cr.Spec.PXC.AuditLog.Enabled = false
		r := auditReconciler(t, fa, nil, append([]runtime.Object{cr, auditFlagCM(cr, "true")}, auditPods(cr, 3)...)...)
		creates := 0
		r.client = interceptor.NewClient(r.client.(client.WithWatch), interceptor.Funcs{
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if obj.GetName() == config.AuditStateConfigMapName(cr.Name) {
					creates++
					return refuse(obj)
				}
				return cl.Create(ctx, obj, opts...)
			},
		})

		require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
		assert.Zero(t, creates)
		assert.NotContains(t, fa.rules, "%")
		assert.Equal(t, api.AuditLogStateDisabled, cr.Status.AuditLog.State)
		assert.Empty(t, cr.Status.AuditLog.Message)
		value, _ := flagValue(t, r.client, cr)
		assert.Equal(t, "false", value)
		assert.Nil(t, storedAuditState(t, r.client, cr))
	})
}

func TestReconcileAuditLog_DisabledWithTheFlagOnRemovesTheRules(t *testing.T) {
	cr := auditCR()
	fa, _ := enabledFakeAudit(t, cr)
	cr.Status.AuditLog = &api.AuditLogStatus{State: api.AuditLogStateDisabled, Size: 3}
	cr.Spec.PXC.AuditLog.Enabled = false
	r := auditReconciler(t, fa, nil, append([]runtime.Object{cr, auditFlagCM(cr, "true")}, auditPods(cr, 3)...)...)
	checked := metav1.Now()
	putAuditState(t, r.client, cr, &audit.State{LastChecked: &checked})

	require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
	assert.Empty(t, fa.rules)
	value, _ := flagValue(t, r.client, cr)
	assert.Equal(t, "false", value)
	assert.Equal(t, api.AuditLogStateDisabled, cr.Status.AuditLog.State)
	assert.Equal(t, &audit.State{}, storedAuditState(t, r.client, cr))
}

func TestReconcileAuditLog_DisabledBelow80DropsTheStoredState(t *testing.T) {
	cr := auditCR()
	fa, wanted := enabledFakeAudit(t, cr)
	cr.Status.AuditLog = enabledStatus()
	cr.Spec.PXC.AuditLog.Enabled = false
	cr.Status.PXC.Version = "5.7.44"
	r := auditReconciler(t, fa, nil, append([]runtime.Object{cr, auditFlagCM(cr, "true")}, auditPods(cr, 3)...)...)
	putAuditState(t, r.client, cr, enabledState(cr, wanted, time.Now()))

	require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
	assert.Equal(t, 0, fa.connects)
	assert.Equal(t, api.AuditLogStateDisabled, cr.Status.AuditLog.State)
	assert.Equal(t, &audit.State{}, storedAuditState(t, r.client, cr))
}

func TestReconcileAuditLog_StateConfigMapThatCannotBeParsed(t *testing.T) {
	cr := auditCR()
	fa, _ := enabledFakeAudit(t, cr)
	cr.Status.AuditLog = enabledStatus()
	broken := config.NewConfigMap(cr, config.AuditStateConfigMapName(cr.Name), "state", "{")
	r := auditReconciler(t, fa, nil, append([]runtime.Object{cr, broken, auditFlagCM(cr, "true")}, auditPods(cr, 3)...)...)

	require.ErrorContains(t, r.reconcileAuditLog(t.Context(), cr), "parse configmap/audit-audit-state")
	assert.Equal(t, 0, fa.connects)
	assert.Equal(t, api.AuditLogStateEnabled, cr.Status.AuditLog.State)
	assert.Contains(t, cr.Status.AuditLog.Message, "parse configmap/audit-audit-state")
}

func TestReconcileAuditLog_RechecksWhenOld(t *testing.T) {
	cr := auditCR()
	fa, wanted := enabledFakeAudit(t, cr)
	cr.Status.AuditLog = enabledStatus()
	r := auditReconciler(t, fa, nil, append([]runtime.Object{cr, auditFlagCM(cr, "true")}, auditPods(cr, 3)...)...)
	putAuditState(t, r.client, cr, enabledState(cr, wanted, time.Now().Add(-11*time.Minute)))

	require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
	assert.NotZero(t, fa.connects)
	assert.Empty(t, fa.log)
	assert.True(t, storedAuditState(t, r.client, cr).LastChecked.After(time.Now().Add(-time.Minute)))
}

func TestReconcileAuditLog_RechecksAfterPodRestart(t *testing.T) {
	cr := auditCR()
	fa, wanted := enabledFakeAudit(t, cr)
	cr.Status.AuditLog = enabledStatus()
	pods := auditPods(cr, 3)
	pods[1].(*corev1.Pod).Status.ContainerStatuses[0].State.Running.StartedAt = metav1.NewTime(auditPodStart.Add(time.Hour))
	r := auditReconciler(t, fa, nil, append([]runtime.Object{cr, auditFlagCM(cr, "true")}, pods...)...)
	putAuditState(t, r.client, cr, enabledState(cr, wanted, time.Now().Add(-time.Minute)))

	require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
	assert.NotZero(t, fa.connects)
	assert.Empty(t, fa.log)
	assert.Equal(t, auditPodStart.Add(time.Hour), storedAuditState(t, r.client, cr).Pods[cr.Name+"-pxc-1"].StartedAt.Time.UTC())
}

func TestReconcileAuditLog_FlagRestoredWithRotation(t *testing.T) {
	cr := auditCR()
	fa, wanted := enabledFakeAudit(t, cr)
	cr.Status.AuditLog = enabledStatus()
	r := auditReconciler(t, fa, nil, append([]runtime.Object{cr}, auditPods(cr, 3)...)...)
	putAuditState(t, r.client, cr, enabledState(cr, wanted, time.Now().Add(-time.Minute)))

	require.NoError(t, r.reconcileAuditLog(t.Context(), cr))

	assert.Equal(t, 3, fa.count(":rotate"))
	assert.Equal(t, 0, fa.count(":flush"))
	value, exists := flagValue(t, r.client, cr)
	require.True(t, exists)
	assert.Equal(t, "true", value)
	assert.Equal(t, api.AuditLogStateEnabled, cr.Status.AuditLog.State)
}

func TestReconcileAuditLog_FailedEnableRotatesEachPodOnce(t *testing.T) {
	cr := auditCR()
	fa := newFakeAuditCluster()
	fa.rotateErr[cr.Name+"-pxc-2"] = errors.New("ERROR: Log rotation failed: 'no space left'")
	r := auditReconciler(t, fa, nil, append([]runtime.Object{cr}, auditPods(cr, 3)...)...)

	for range 3 {
		require.ErrorContains(t, r.reconcileAuditLog(t.Context(), cr), "audit file not rotated on "+cr.Name+"-pxc-2")
	}
	assert.Equal(t, api.AuditLogStateEnabling, cr.Status.AuditLog.State)
	assert.Contains(t, cr.Status.AuditLog.Message, "no space left")
	assert.Equal(t, 1, fa.count("-pxc-0:rotate"))
	assert.Equal(t, 1, fa.count("-pxc-1:rotate"))
	_, exists := flagValue(t, r.client, cr)
	assert.False(t, exists)

	delete(fa.rotateErr, cr.Name+"-pxc-2")
	require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
	assert.Equal(t, api.AuditLogStateEnabled, cr.Status.AuditLog.State)
	assert.Equal(t, 3, fa.count(":rotate"))
	st := storedAuditState(t, r.client, cr)
	require.NotNil(t, st)
	assert.Len(t, st.Pods, 3)
	for name, rec := range st.Pods {
		assert.False(t, rec.Rotated, name)
	}
}

func TestReconcileAuditLog_InstallFailure(t *testing.T) {
	tests := []struct {
		name    string
		exec    *fakeExec
		message []string
	}{
		{
			name:    "the script ends and the plugin is still not active",
			exec:    &fakeExec{stderr: "ERROR 1126 (HY000) at line 31: Can't open shared library 'audit_log_filter.so'\nexit code 1\n"},
			message: []string{"install audit_log_filter: the plugin is not active", "audit_log_filter.so", "exit code 1"},
		},
		{
			name:    "the script ends silently and the plugin is still not active",
			exec:    &fakeExec{},
			message: []string{"install audit_log_filter: the plugin is not active"},
		},
		{
			name:    "the command could not be run in the pod",
			exec:    &fakeExec{err: errors.New("failed to execute command in pod: connection refused")},
			message: []string{"install audit_log_filter: ", "connection refused"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cr := auditCR()
			fa := newFakeAuditCluster()
			fa.installed = false
			r := auditReconciler(t, fa, tt.exec, append([]runtime.Object{cr}, auditPods(cr, 3)...)...)

			require.NoError(t, r.reconcileAuditLog(t.Context(), cr))

			require.Len(t, tt.exec.commands, 1)
			assert.Contains(t, tt.exec.commands[0], "audit-pxc-0/pxc:")
			assert.Contains(t, tt.exec.commands[0], "audit_log_filter_linux_install.sql")
			assert.Equal(t, api.AuditLogStateError, cr.Status.AuditLog.State)
			for _, want := range tt.message {
				assert.Contains(t, cr.Status.AuditLog.Message, want)
			}
			assert.Empty(t, fa.log)
			_, exists := flagValue(t, r.client, cr)
			assert.False(t, exists)
		})
	}
}

func TestReconcileAuditLog_FailedInstallIsNotRepeatedOnTheNextPass(t *testing.T) {
	tests := []struct {
		name string
		exec *fakeExec
	}{
		{
			name: "the script ended and the plugin is not active",
			exec: &fakeExec{stderr: "exit code 1\n"},
		},
		{
			name: "the command could not be run in the pod",
			exec: &fakeExec{err: errors.New("failed to execute command in pod: connection refused")},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cr := auditCR()
			fa := newFakeAuditCluster()
			fa.installed = false
			r := auditReconciler(t, fa, tt.exec, append([]runtime.Object{cr}, auditPods(cr, 3)...)...)

			require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
			require.Len(t, tt.exec.commands, 1)
			message := cr.Status.AuditLog.Message

			require.NoError(t, r.reconcileAuditLog(t.Context(), cr))

			assert.Len(t, tt.exec.commands, 1)
			assert.Equal(t, api.AuditLogStateError, cr.Status.AuditLog.State)
			assert.Equal(t, message, cr.Status.AuditLog.Message)
			assert.NotNil(t, storedAuditState(t, r.client, cr).LastChecked, "the time of the attempt is stored")
		})
	}
}

func TestReconcileAuditLog_FailedInstallIsRetried(t *testing.T) {
	tests := []struct {
		name   string
		change func(t *testing.T, r *ReconcilePerconaXtraDBCluster, cr *api.PerconaXtraDBCluster)
	}{
		{
			name: "ten minutes after the attempt",
			change: func(t *testing.T, r *ReconcilePerconaXtraDBCluster, cr *api.PerconaXtraDBCluster) {
				attempted := metav1.NewTime(time.Now().Add(-11 * time.Minute))
				editAuditState(t, r.client, cr, func(st *audit.State) { st.LastChecked = &attempted })
			},
		},
		{
			name: "after a pxc container start",
			change: func(t *testing.T, r *ReconcilePerconaXtraDBCluster, cr *api.PerconaXtraDBCluster) {
				setAuditPodReady(t, r.client, cr, cr.Name+"-pxc-1", time.Now().Add(time.Minute))
			},
		},
		{
			name: "after a change of the spec",
			change: func(_ *testing.T, _ *ReconcilePerconaXtraDBCluster, cr *api.PerconaXtraDBCluster) {
				cr.Generation++
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cr := auditCR()
			fa := newFakeAuditCluster()
			fa.installed = false
			exec := &fakeExec{stderr: "exit code 1\n"}
			r := auditReconciler(t, fa, exec, append([]runtime.Object{cr}, auditPods(cr, 3)...)...)

			require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
			require.Len(t, exec.commands, 1)
			require.NotNil(t, storedAuditState(t, r.client, cr).LastChecked)

			tt.change(t, r, cr)
			require.NoError(t, r.reconcileAuditLog(t.Context(), cr))

			assert.Len(t, exec.commands, 2)
		})
	}
}

func TestReconcileAuditLog_FailedInstallWaitsWhileTheClusterStatusLags(t *testing.T) {
	cr := auditCR()
	cr.Generation = 2
	cr.Status.ObservedGeneration = 1
	fa := newFakeAuditCluster()
	fa.installed = false
	exec := &fakeExec{stderr: "exit code 1\n"}
	r := auditReconciler(t, fa, exec, append([]runtime.Object{cr}, auditPods(cr, 3)...)...)

	require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
	require.Len(t, exec.commands, 1)
	assert.EqualValues(t, 2, storedAuditState(t, r.client, cr).InstallAttemptGeneration)

	require.NoError(t, r.reconcileAuditLog(t.Context(), cr))

	assert.Len(t, exec.commands, 1)
	assert.Equal(t, api.AuditLogStateError, cr.Status.AuditLog.State)
}

func TestReconcileAuditLog_FailedInstallSurvivesAGuard(t *testing.T) {
	tests := []struct {
		name  string
		flag  bool
		on    func(t *testing.T, r *ReconcilePerconaXtraDBCluster, fa *fakeAuditCluster, cr *api.PerconaXtraDBCluster)
		off   func(t *testing.T, r *ReconcilePerconaXtraDBCluster, fa *fakeAuditCluster, cr *api.PerconaXtraDBCluster)
		error string
	}{
		{
			name: "a running backup",
			on: func(t *testing.T, r *ReconcilePerconaXtraDBCluster, _ *fakeAuditCluster, cr *api.PerconaXtraDBCluster) {
				require.NoError(t, r.client.Create(t.Context(), runningAuditBackup(cr)))
			},
			off: func(t *testing.T, r *ReconcilePerconaXtraDBCluster, _ *fakeAuditCluster, cr *api.PerconaXtraDBCluster) {
				require.NoError(t, r.client.Delete(t.Context(), runningAuditBackup(cr)))
			},
		},
		{
			name: "no ready pod",
			flag: true,
			on: func(t *testing.T, r *ReconcilePerconaXtraDBCluster, _ *fakeAuditCluster, cr *api.PerconaXtraDBCluster) {
				for _, name := range auditPodNames(cr) {
					setAuditPodNotReady(t, r.client, cr, name)
				}
			},
			off: func(t *testing.T, r *ReconcilePerconaXtraDBCluster, _ *fakeAuditCluster, cr *api.PerconaXtraDBCluster) {
				for i, name := range auditPodNames(cr) {
					setAuditPodReady(t, r.client, cr, name, auditPodStart.Add(time.Duration(i)*time.Minute))
				}
			},
		},
		{
			name: "a pod that is not ready on the first enable",
			on: func(t *testing.T, r *ReconcilePerconaXtraDBCluster, _ *fakeAuditCluster, cr *api.PerconaXtraDBCluster) {
				setAuditPodNotReady(t, r.client, cr, cr.Name+"-pxc-2")
			},
			off: func(t *testing.T, r *ReconcilePerconaXtraDBCluster, _ *fakeAuditCluster, cr *api.PerconaXtraDBCluster) {
				setAuditPodReady(t, r.client, cr, cr.Name+"-pxc-2", auditPodStart.Add(2*time.Minute))
			},
		},
		{
			name: "the first pod cannot be reached",
			on: func(_ *testing.T, _ *ReconcilePerconaXtraDBCluster, fa *fakeAuditCluster, cr *api.PerconaXtraDBCluster) {
				fa.unreachable[cr.Name+"-pxc-0"] = true
			},
			off: func(_ *testing.T, _ *ReconcilePerconaXtraDBCluster, fa *fakeAuditCluster, cr *api.PerconaXtraDBCluster) {
				fa.unreachable[cr.Name+"-pxc-0"] = false
			},
			error: "audit-pxc-0 unreachable",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cr := auditCR()
			fa := newFakeAuditCluster()
			fa.installed = false
			exec := &fakeExec{stderr: "exit code 1\n"}
			objs := append([]runtime.Object{cr}, auditPods(cr, 3)...)
			if tt.flag {
				objs = append(objs, auditFlagCM(cr, "true"))
			}
			r := auditReconciler(t, fa, exec, objs...)

			require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
			require.Len(t, exec.commands, 1)
			failed := cr.Status.AuditLog.DeepCopy()
			failedState := storedAuditState(t, r.client, cr)
			require.NotNil(t, failedState)

			tt.on(t, r, fa, cr)
			err := r.reconcileAuditLog(t.Context(), cr)
			if tt.error != "" {
				require.ErrorContains(t, err, tt.error)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, failed, cr.Status.AuditLog, "the failed install stays in the status")
			assert.Equal(t, failedState, storedAuditState(t, r.client, cr), "the failed install stays in the stored state")

			tt.off(t, r, fa, cr)
			require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
			assert.Len(t, exec.commands, 1, "no retry trigger happened")
		})
	}
}

func TestReconcileAuditLog_ErrorBeforeTheInstallIsInTheStatus(t *testing.T) {
	tests := []struct {
		name     string
		stored   func(cr *api.PerconaXtraDBCluster, wanted []audit.Rule) *audit.State
		filter   string
		notReady int
		noFlag   bool
		state    api.AuditLogState
		ready    int32
	}{
		{
			name:   "first enable",
			stored: func(*api.PerconaXtraDBCluster, []audit.Rule) *audit.State { return nil },
			state:  api.AuditLogStateEnabling,
		},
		{
			name: "re-check of an enabled cluster",
			stored: func(cr *api.PerconaXtraDBCluster, wanted []audit.Rule) *audit.State {
				return enabledState(cr, wanted, time.Now().Add(-11*time.Minute))
			},
			state: api.AuditLogStateEnabled,
			ready: 3,
		},
		{
			name: "enabled cluster with a new filter in the CR",
			stored: func(cr *api.PerconaXtraDBCluster, wanted []audit.Rule) *audit.State {
				return enabledState(cr, wanted, time.Now().Add(-time.Minute))
			},
			filter: `{"filter":{"log":true}}`,
			state:  api.AuditLogStateEnabling,
		},
		{
			name: "re-check of an enabled cluster with a pod that is not ready",
			stored: func(cr *api.PerconaXtraDBCluster, wanted []audit.Rule) *audit.State {
				return enabledState(cr, wanted, time.Now().Add(-11*time.Minute))
			},
			notReady: 1,
			state:    api.AuditLogStateEnabling,
		},
		{
			name: "re-check of an enabled cluster without the flag ConfigMap",
			stored: func(cr *api.PerconaXtraDBCluster, wanted []audit.Rule) *audit.State {
				return enabledState(cr, wanted, time.Now().Add(-11*time.Minute))
			},
			noFlag: true,
			state:  api.AuditLogStateEnabling,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cr := auditCR()
			fa, wanted := enabledFakeAudit(t, cr)
			st := tt.stored(cr, wanted)
			if st != nil {
				cr.Status.AuditLog = enabledStatus()
			}
			cr.Spec.PXC.AuditLog.Filter = tt.filter
			fa.unreachable[cr.Name+"-pxc-0"] = true
			objs := append([]runtime.Object{cr}, auditPods(cr, 3-tt.notReady)...)
			if !tt.noFlag {
				objs = append(objs, auditFlagCM(cr, "true"))
			}
			r := auditReconciler(t, fa, nil, objs...)
			if st != nil {
				putAuditState(t, r.client, cr, st)
			}

			require.ErrorContains(t, r.reconcileAuditLog(t.Context(), cr), "audit-pxc-0 unreachable")

			assert.Equal(t, tt.state, cr.Status.AuditLog.State)
			assert.Equal(t, tt.ready, cr.Status.AuditLog.Ready)
			assert.Contains(t, cr.Status.AuditLog.Message, "audit-pxc-0 unreachable")
			assert.Empty(t, fa.log)
		})
	}
}

func TestReconcileAuditLog_FailedRecheckKeepsTheEnabledState(t *testing.T) {
	cr := auditCR()
	fa, wanted := enabledFakeAudit(t, cr)
	cr.Status.AuditLog = enabledStatus()
	fa.filtersErr = errors.New("invalid connection")
	r := auditReconciler(t, fa, nil, append([]runtime.Object{cr, auditFlagCM(cr, "true")}, auditPods(cr, 3)...)...)
	putAuditState(t, r.client, cr, enabledState(cr, wanted, time.Now().Add(-11*time.Minute)))

	require.EqualError(t, r.reconcileAuditLog(t.Context(), cr), "read audit filters: invalid connection")

	assert.Equal(t, api.AuditLogStateEnabled, cr.Status.AuditLog.State)
	assert.EqualValues(t, 3, cr.Status.AuditLog.Ready)
	assert.Equal(t, "check failed: read audit filters: invalid connection", cr.Status.AuditLog.Message)
	assert.Empty(t, fa.log)

	fa.filtersErr = nil
	require.NoError(t, r.reconcileAuditLog(t.Context(), cr))

	assert.Equal(t, api.AuditLogStateEnabled, cr.Status.AuditLog.State)
	assert.Empty(t, cr.Status.AuditLog.Message)
	assert.True(t, storedAuditState(t, r.client, cr).LastChecked.After(time.Now().Add(-time.Minute)))
}

func TestReconcileAuditLog_FailedRecheckThatFoundChangedRulesIsNotEnabled(t *testing.T) {
	cr := auditCR()
	fa, wanted := enabledFakeAudit(t, cr)
	cr.Status.AuditLog = enabledStatus()
	fa.assign(auditPodNames(cr), "%", "log_all")
	fa.unreachable[cr.Name+"-pxc-2"] = true
	r := auditReconciler(t, fa, nil, append([]runtime.Object{cr, auditFlagCM(cr, "true")}, auditPods(cr, 3)...)...)
	putAuditState(t, r.client, cr, enabledState(cr, wanted, time.Now().Add(-11*time.Minute)))

	require.ErrorContains(t, r.reconcileAuditLog(t.Context(), cr), "compare audit tables with "+cr.Name+"-pxc-2")

	assert.Equal(t, api.AuditLogStateEnabling, cr.Status.AuditLog.State)
	assert.Contains(t, cr.Status.AuditLog.Message, "compare audit tables with "+cr.Name+"-pxc-2")
	assert.Empty(t, fa.log)
}

func TestReconcileAuditLog_PluginActiveAfterFailedInstallIsNoticedAtOnce(t *testing.T) {
	cr := auditCR()
	fa := newFakeAuditCluster()
	fa.installed = false
	exec := &fakeExec{stderr: "exit code 124\n"}
	r := auditReconciler(t, fa, exec, append([]runtime.Object{cr}, auditPods(cr, 3)...)...)

	require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
	require.Equal(t, api.AuditLogStateError, cr.Status.AuditLog.State)

	fa.installed = true
	require.NoError(t, r.reconcileAuditLog(t.Context(), cr))

	assert.Len(t, exec.commands, 1)
	assert.Equal(t, api.AuditLogStateEnabled, cr.Status.AuditLog.State)
}

func TestReconcileAuditLog_RulesOnOnePodOnlyAreAnErrorAndNothingIsWritten(t *testing.T) {
	cr := auditCR()
	fa := newFakeAuditCluster()
	fa.assign([]string{cr.Name + "-pxc-0"}, "%", "log_all")
	fa.noRows[cr.Name+"-pxc-1"] = true
	fa.noRows[cr.Name+"-pxc-2"] = true
	r := auditReconciler(t, fa, nil, append([]runtime.Object{cr}, auditPods(cr, 3)...)...)

	require.NoError(t, r.reconcileAuditLog(t.Context(), cr))

	assert.Equal(t, api.AuditLogStateError, cr.Status.AuditLog.State)
	assert.Contains(t, cr.Status.AuditLog.Message, "audit-pxc-1, audit-pxc-2 differ from audit-pxc-0")
	assert.Empty(t, fa.log)
	_, exists := flagValue(t, r.client, cr)
	assert.False(t, exists)

	fa.noRows = map[string]bool{}
	checked := metav1.NewTime(time.Now().Add(-11 * time.Minute))
	editAuditState(t, r.client, cr, func(st *audit.State) { st.LastChecked = &checked })
	require.NoError(t, r.reconcileAuditLog(t.Context(), cr))

	assert.Equal(t, api.AuditLogStateEnabled, cr.Status.AuditLog.State)
	assert.Equal(t, audit.DefaultFilterName, fa.rules["%"])
}

func TestReconcileAuditLog_TablesThatDifferAreComparedAgain(t *testing.T) {
	tests := []struct {
		name     string
		change   func(t *testing.T, r *ReconcilePerconaXtraDBCluster, cr *api.PerconaXtraDBCluster)
		compared bool
	}{
		{
			name:   "not on the next reconcile",
			change: func(*testing.T, *ReconcilePerconaXtraDBCluster, *api.PerconaXtraDBCluster) {},
		},
		{
			name: "after the recheck interval",
			change: func(t *testing.T, r *ReconcilePerconaXtraDBCluster, cr *api.PerconaXtraDBCluster) {
				checked := metav1.NewTime(time.Now().Add(-11 * time.Minute))
				editAuditState(t, r.client, cr, func(st *audit.State) { st.LastChecked = &checked })
			},
			compared: true,
		},
		{
			name: "after a pod restart",
			change: func(t *testing.T, r *ReconcilePerconaXtraDBCluster, cr *api.PerconaXtraDBCluster) {
				setAuditPodReady(t, r.client, cr, cr.Name+"-pxc-1", time.Now().Add(time.Hour))
			},
			compared: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cr := auditCR()
			fa := newFakeAuditCluster()
			fa.assign([]string{cr.Name + "-pxc-0"}, "%", "log_all")
			fa.noRows[cr.Name+"-pxc-1"] = true
			fa.noRows[cr.Name+"-pxc-2"] = true
			r := auditReconciler(t, fa, nil, append([]runtime.Object{cr}, auditPods(cr, 3)...)...)

			require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
			require.Equal(t, api.AuditLogStateError, cr.Status.AuditLog.State)
			connects := fa.connects

			tt.change(t, r, cr)
			require.NoError(t, r.reconcileAuditLog(t.Context(), cr))

			assert.Equal(t, api.AuditLogStateError, cr.Status.AuditLog.State)
			assert.Contains(t, cr.Status.AuditLog.Message, "differ from audit-pxc-0")
			assert.Equal(t, tt.compared, fa.connects > connects)
			assert.Empty(t, fa.log)
		})
	}
}

func TestReconcileAuditLog_StaleVersionInTheStatusDoesNotBlock(t *testing.T) {
	cr := auditCR()
	cr.Status.PXC.Version = "8.0.44-35.1"
	fa := newFakeAuditCluster()
	fa.version = "8.0.46-37.1"
	r := auditReconciler(t, fa, nil, append([]runtime.Object{cr}, auditPods(cr, 3)...)...)

	require.NoError(t, r.reconcileAuditLog(t.Context(), cr))

	assert.Equal(t, api.AuditLogStateEnabled, cr.Status.AuditLog.State)
	assert.EqualValues(t, 3, cr.Status.AuditLog.Ready)
}

func TestReconcileAuditLog_PodBelowTheVersionInTheStatus(t *testing.T) {
	cr := auditCR()
	fa := newFakeAuditCluster()
	fa.version = "8.0.44-35.1"
	fa.installed = false
	exec := &fakeExec{}
	r := auditReconciler(t, fa, exec, append([]runtime.Object{cr}, auditPods(cr, 3)...)...)

	require.NoError(t, r.reconcileAuditLog(t.Context(), cr))

	assert.Equal(t, api.AuditLogStateError, cr.Status.AuditLog.State)
	assert.Equal(t, "audit log requires PXC 8.0.45+ or 8.4.8+, found 8.0.44-35.1 on audit-pxc-0", cr.Status.AuditLog.Message)
	assert.Empty(t, exec.commands)
	assert.Empty(t, fa.log)
	_, exists := flagValue(t, r.client, cr)
	assert.False(t, exists)
}

func TestReconcileAuditLog_InstallCheckErrorKeepsTheScriptOutput(t *testing.T) {
	cr := auditCR()
	fa := newFakeAuditCluster()
	fa.installed = false
	exec := &fakeExec{stderr: "ERROR 2013 (HY000) at line 46: Lost connection to MySQL server during query\nexit code 1\n"}
	exec.onExec = func() { fa.installedErr = errors.New("connection refused") }
	r := auditReconciler(t, fa, exec, append([]runtime.Object{cr}, auditPods(cr, 3)...)...)

	require.NoError(t, r.reconcileAuditLog(t.Context(), cr))

	assert.Equal(t, api.AuditLogStateError, cr.Status.AuditLog.State)
	assert.Contains(t, cr.Status.AuditLog.Message, "Lost connection to MySQL server during query")
	assert.Contains(t, cr.Status.AuditLog.Message, "connection refused")
	assert.NotNil(t, storedAuditState(t, r.client, cr).LastChecked, "the time of the attempt is stored")
	assert.Empty(t, fa.log)
	_, exists := flagValue(t, r.client, cr)
	assert.False(t, exists)

	fa.installedErr = nil
	require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
	assert.Len(t, exec.commands, 1)
}

func TestAuditInstallCommand(t *testing.T) {
	assert.Contains(t, auditInstallCommand, `MYSQL_PWD="$(cat /etc/mysql/mysql-users-secret/operator)"`,
		"the password is read from the mounted secret, which follows a password change")
	assert.NotContains(t, auditInstallCommand, "OPERATOR_ADMIN_PASSWORD",
		"the env password is the one the container started with")
	assert.Contains(t, auditInstallCommand, "timeout 30 mysql ", "the client is bounded")
	assert.Contains(t, auditInstallCommand, "SET SESSION lock_wait_timeout=10", "a statement that waits for a global read lock gives up")
	assert.True(t, strings.HasSuffix(auditInstallCommand, `|| echo "exit code $?" >&2`),
		"a failed script is reported on stderr and is not retried by the exec helper")
}

func TestReconcileAuditLog_InstallThenEnable(t *testing.T) {
	cr := auditCR()
	fa := newFakeAuditCluster()
	fa.installed = false
	exec := &fakeExec{}
	exec.onExec = func() { fa.installed = true }
	r := auditReconciler(t, fa, exec, append([]runtime.Object{cr}, auditPods(cr, 3)...)...)

	require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
	assert.Len(t, exec.commands, 1)
	assert.Equal(t, api.AuditLogStateEnabled, cr.Status.AuditLog.State)
}

func TestReconcileAuditLog_RefusedDefinition(t *testing.T) {
	cr := auditCR()
	fa := newFakeAuditCluster()
	fa.refuse[audit.DefaultFilterName] = true
	r := auditReconciler(t, fa, nil, append([]runtime.Object{cr}, auditPods(cr, 3)...)...)

	require.NoError(t, r.reconcileAuditLog(t.Context(), cr))

	assert.Equal(t, api.AuditLogStateError, cr.Status.AuditLog.State)
	assert.Contains(t, cr.Status.AuditLog.Message, "auditLog.filter")
	assert.Contains(t, cr.Status.AuditLog.Message, "Incorrect rule definition")
	_, exists := flagValue(t, r.client, cr)
	assert.False(t, exists)
	assert.Equal(t, 0, fa.count(":rotate"))
}

func TestReconcileAuditLog_RefusedDefinitionIsSentAgainOnlyAfterAChange(t *testing.T) {
	tests := []struct {
		name   string
		change func(t *testing.T, r *ReconcilePerconaXtraDBCluster, cr *api.PerconaXtraDBCluster)
		calls  int
		state  api.AuditLogState
	}{
		{
			name:   "nothing changed",
			change: func(*testing.T, *ReconcilePerconaXtraDBCluster, *api.PerconaXtraDBCluster) {},
			calls:  1,
			state:  api.AuditLogStateError,
		},
		{
			name: "filter changed in the CR",
			change: func(_ *testing.T, _ *ReconcilePerconaXtraDBCluster, cr *api.PerconaXtraDBCluster) {
				cr.Spec.PXC.AuditLog.Filter = `{"filter":{"log":true}}`
			},
			calls: 1,
			state: api.AuditLogStateEnabled,
		},
		{
			name: "pod restarted",
			change: func(t *testing.T, r *ReconcilePerconaXtraDBCluster, cr *api.PerconaXtraDBCluster) {
				setAuditPodReady(t, r.client, cr, cr.Name+"-pxc-1", time.Now().Add(time.Hour))
			},
			calls: 2,
			state: api.AuditLogStateError,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cr := auditCR()
			fa := newFakeAuditCluster()
			fa.refuse[audit.DefaultFilterName] = true
			r := auditReconciler(t, fa, nil, append([]runtime.Object{cr}, auditPods(cr, 3)...)...)

			require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
			require.Equal(t, api.AuditLogStateError, cr.Status.AuditLog.State)

			tt.change(t, r, cr)
			require.NoError(t, r.reconcileAuditLog(t.Context(), cr))

			assert.Equal(t, tt.state, cr.Status.AuditLog.State)
			assert.Equal(t, tt.calls, fa.count(":set_filter("+audit.DefaultFilterName+")"))
		})
	}
}

func TestReconcileAuditLog_RefusedUserRuleIsNotSentAgain(t *testing.T) {
	cr := auditCR()
	bad := "averyveryverylongusernamethatistoolong@%"
	cr.Spec.PXC.AuditLog.UserFilters = []api.AuditLogUserFilter{{User: bad, Filter: `{"filter":{"log":true}}`}}
	fa := newFakeAuditCluster()
	fa.refuseUser[bad] = true
	r := auditReconciler(t, fa, nil, append([]runtime.Object{cr}, auditPods(cr, 3)...)...)

	require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
	sent := len(fa.log)
	require.NoError(t, r.reconcileAuditLog(t.Context(), cr))

	assert.Equal(t, api.AuditLogStateError, cr.Status.AuditLog.State)
	assert.Contains(t, cr.Status.AuditLog.Message, bad)
	assert.Len(t, fa.log, sent)
}

func TestReconcileAuditLog_CallThatFailedWithoutAnAnswerIsRepeated(t *testing.T) {
	cr := auditCR()
	fa := newFakeAuditCluster()
	fa.setFilterErr = errors.New("invalid connection")
	r := auditReconciler(t, fa, nil, append([]runtime.Object{cr}, auditPods(cr, 3)...)...)

	require.ErrorContains(t, r.reconcileAuditLog(t.Context(), cr), "invalid connection")
	require.ErrorContains(t, r.reconcileAuditLog(t.Context(), cr), "invalid connection")

	assert.Equal(t, api.AuditLogStateEnabling, cr.Status.AuditLog.State)
	assert.Contains(t, cr.Status.AuditLog.Message, "invalid connection")
	assert.Empty(t, r.recorder.(*record.FakeRecorder).Events)
	assert.Equal(t, 2, fa.count(":set_filter("+audit.DefaultFilterName+")"))
}

func TestReconcileAuditLog_ReplacedRuleIsReported(t *testing.T) {
	cr := auditCR()
	fa := newFakeAuditCluster()
	fa.assign(auditPodNames(cr), "%", "log_all")
	r := auditReconciler(t, fa, nil, append([]runtime.Object{cr}, auditPods(cr, 3)...)...)

	require.NoError(t, r.reconcileAuditLog(t.Context(), cr))

	assert.Contains(t, cr.Status.AuditLog.Message, "% -> log_all")
	events := r.recorder.(*record.FakeRecorder).Events
	require.Len(t, events, 1)
	assert.Contains(t, <-events, "AuditRuleReplaced")
}

func TestReconcileAuditLog_BelowGateDoesNothing(t *testing.T) {
	cr := auditCR()
	cr.Spec.CRVersion = "1.20.0"
	fa := newFakeAuditCluster()
	r := auditReconciler(t, fa, nil, append([]runtime.Object{cr}, auditPods(cr, 3)...)...)

	require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
	assert.Nil(t, cr.Status.AuditLog)
	assert.Equal(t, 0, fa.connects)
}

func runningAuditBackup(cr *api.PerconaXtraDBCluster) *api.PerconaXtraDBClusterBackup {
	return &api.PerconaXtraDBClusterBackup{
		ObjectMeta: metav1.ObjectMeta{Name: "b1", Namespace: cr.Namespace},
		Spec:       api.PXCBackupSpec{PXCCluster: cr.Name},
		Status:     api.PXCBackupStatus{State: api.BackupRunning},
	}
}

func setAuditPodReady(t *testing.T, cl client.Client, cr *api.PerconaXtraDBCluster, name string, started time.Time) {
	t.Helper()
	pod := &corev1.Pod{}
	require.NoError(t, cl.Get(t.Context(), types.NamespacedName{Name: name, Namespace: cr.Namespace}, pod))
	pod.Status.Conditions[0].Status = corev1.ConditionTrue
	pod.Status.ContainerStatuses[0].State.Running.StartedAt = metav1.NewTime(started)
	require.NoError(t, cl.Status().Update(t.Context(), pod))
}

func TestReconcileAuditLog_BackupLeavesEnabledAlone(t *testing.T) {
	tests := []struct {
		name        string
		lastChecked time.Duration
		filter      string
		message     string
	}{
		{name: "nothing to do", lastChecked: -time.Minute},
		{name: "re-check is due", lastChecked: -11 * time.Minute},
		{name: "rules changed", lastChecked: -time.Minute, filter: `{"filter":{"log":true}}`, message: "waiting for the running backup"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cr := auditCR()
			fa, wanted := enabledFakeAudit(t, cr)
			cr.Status.AuditLog = enabledStatus()
			cr.Spec.PXC.AuditLog.Filter = tt.filter
			r := auditReconciler(t, fa, nil, append([]runtime.Object{cr, auditFlagCM(cr, "true"), runningAuditBackup(cr)}, auditPods(cr, 3)...)...)
			putAuditState(t, r.client, cr, enabledState(cr, wanted, time.Now().Add(tt.lastChecked)))

			require.NoError(t, r.reconcileAuditLog(t.Context(), cr))

			assert.Equal(t, api.AuditLogStateEnabled, cr.Status.AuditLog.State)
			assert.Equal(t, tt.message, cr.Status.AuditLog.Message)
			assert.Equal(t, 0, fa.connects)
			assert.Empty(t, fa.log)
		})
	}
}

func TestReconcileAuditLog_NoRotationOnceTheFlagIsOn(t *testing.T) {
	cr := auditCR()
	bad := "averyveryverylongusernamethatistoolong@%"
	cr.Spec.PXC.AuditLog.UserFilters = []api.AuditLogUserFilter{{User: bad, Filter: `{"filter":{"log":true}}`}}
	fa := newFakeAuditCluster()
	fa.refuseUser[bad] = true
	r := auditReconciler(t, fa, nil, append([]runtime.Object{cr}, auditPods(cr, 3)...)...)

	for i := 0; i < 3; i++ {
		require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
		assert.Equal(t, api.AuditLogStateError, cr.Status.AuditLog.State)
		assert.Contains(t, cr.Status.AuditLog.Message, bad)
		assert.Equal(t, 3, fa.count(":rotate"), "pass %d", i+1)
		assert.Empty(t, fa.rules, "pass %d", i+1)
	}
}

func TestReconcileAuditLog_PodBackIsNeitherRotatedNorFlushed(t *testing.T) {
	tests := map[string]time.Time{
		"same mysqld":      auditPodStart.Add(2 * time.Minute),
		"restarted mysqld": auditPodStart.Add(time.Hour),
	}
	for name, started := range tests {
		t.Run(name, func(t *testing.T) {
			cr := auditCR()
			fa, wanted := enabledFakeAudit(t, cr)
			cr.Status.AuditLog = enabledStatus()
			r := auditReconciler(t, fa, nil, append([]runtime.Object{cr, auditFlagCM(cr, "true")}, auditPods(cr, 2)...)...)
			putAuditState(t, r.client, cr, enabledState(cr, wanted, time.Now().Add(-time.Minute)))

			require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
			assert.Equal(t, api.AuditLogStateEnabling, cr.Status.AuditLog.State)
			assert.EqualValues(t, 2, cr.Status.AuditLog.Ready)

			setAuditPodReady(t, r.client, cr, cr.Name+"-pxc-2", started)
			require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
			assert.Equal(t, api.AuditLogStateEnabled, cr.Status.AuditLog.State)
			assert.EqualValues(t, 3, cr.Status.AuditLog.Ready)
			assert.True(t, storedAuditState(t, r.client, cr).Pods[cr.Name+"-pxc-2"].StartedAt.Time.Equal(started))
			assert.Empty(t, fa.log)
		})
	}
}

func TestReconcileAuditLog_PodBackAfterARuleChangeIsFlushed(t *testing.T) {
	cr := auditCR()
	fa, wanted := enabledFakeAudit(t, cr)
	cr.Status.AuditLog = enabledStatus()
	r := auditReconciler(t, fa, nil, append([]runtime.Object{cr, auditFlagCM(cr, "true")}, auditPods(cr, 2)...)...)
	putAuditState(t, r.client, cr, enabledState(cr, wanted, time.Now().Add(-time.Minute)))

	cr.Spec.PXC.AuditLog.Filter = `{"filter":{"log":true}}`
	require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
	assert.Equal(t, 0, fa.count("-pxc-2:flush"))

	setAuditPodReady(t, r.client, cr, cr.Name+"-pxc-2", auditPodStart.Add(2*time.Minute))
	require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
	assert.Equal(t, api.AuditLogStateEnabled, cr.Status.AuditLog.State)
	assert.Equal(t, 1, fa.count("-pxc-2:flush"))
}

func TestReconcileAuditLog_RecordOfAPodBeyondTheSizeIsDropped(t *testing.T) {
	cr := auditCR()
	fa, wanted := enabledFakeAudit(t, cr)
	cr.Status.AuditLog = enabledStatus()
	cr.Spec.PXC.Size = 2
	r := auditReconciler(t, fa, nil, append([]runtime.Object{cr, auditFlagCM(cr, "true")}, auditPods(cr, 2)...)...)
	putAuditState(t, r.client, cr, enabledState(cr, wanted, time.Now().Add(-time.Minute)))

	require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
	assert.Equal(t, api.AuditLogStateEnabled, cr.Status.AuditLog.State)
	assert.NotContains(t, storedAuditState(t, r.client, cr).Pods, cr.Name+"-pxc-2")
}

func setAuditPodNotReady(t *testing.T, cl client.Client, cr *api.PerconaXtraDBCluster, name string) {
	t.Helper()
	pod := &corev1.Pod{}
	require.NoError(t, cl.Get(t.Context(), types.NamespacedName{Name: name, Namespace: cr.Namespace}, pod))
	pod.Status.Conditions[0].Status = corev1.ConditionFalse
	require.NoError(t, cl.Status().Update(t.Context(), pod))
}

func TestReconcileAuditLog_DisableWaitsForAllPods(t *testing.T) {
	cr := auditCR()
	fa, wanted := enabledFakeAudit(t, cr)
	cr.Status.AuditLog = enabledStatus()
	cr.Spec.PXC.AuditLog.Enabled = false
	r := auditReconciler(t, fa, nil, append([]runtime.Object{cr, auditFlagCM(cr, "true")}, auditPods(cr, 2)...)...)
	putAuditState(t, r.client, cr, enabledState(cr, wanted, time.Now().Add(-time.Minute)))

	require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
	assert.Equal(t, api.AuditLogStateDisabling, cr.Status.AuditLog.State)
	assert.Contains(t, cr.Status.AuditLog.Message, "waiting for all pods to be ready")
	assert.Empty(t, fa.log)
	assert.Equal(t, 0, fa.connects)
	value, _ := flagValue(t, r.client, cr)
	assert.Equal(t, "true", value)

	setAuditPodReady(t, r.client, cr, cr.Name+"-pxc-2", auditPodStart.Add(2*time.Minute))
	require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
	assert.Equal(t, api.AuditLogStateDisabled, cr.Status.AuditLog.State)
	assert.Equal(t, 1, fa.count("-pxc-1:flush"))
	assert.Equal(t, 1, fa.count("-pxc-2:flush"))
	assert.Empty(t, fa.mem[cr.Name+"-pxc-2"])
	value, _ = flagValue(t, r.client, cr)
	assert.Equal(t, "false", value)
}

func TestReconcileAuditLog_EnabledAgainWhileWaitingToDisable(t *testing.T) {
	cr := auditCR()
	fa, wanted := enabledFakeAudit(t, cr)
	cr.Status.AuditLog = enabledStatus()
	cr.Status.AuditLog.State = api.AuditLogStateEnabling
	cr.Status.AuditLog.Ready = 2
	cr.Spec.PXC.AuditLog.Enabled = false
	r := auditReconciler(t, fa, nil, append([]runtime.Object{cr, auditFlagCM(cr, "true")}, auditPods(cr, 2)...)...)
	putAuditState(t, r.client, cr, enabledState(cr, wanted, time.Now().Add(-time.Minute)))

	require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
	require.Equal(t, api.AuditLogStateDisabling, cr.Status.AuditLog.State)

	cr.Spec.PXC.AuditLog.Enabled = true
	require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
	assert.Equal(t, api.AuditLogStateEnabling, cr.Status.AuditLog.State)
	assert.EqualValues(t, 2, cr.Status.AuditLog.Ready)
	assert.NotContains(t, cr.Status.AuditLog.Message, "remove the operator's audit rules")
}

func TestReconcileAuditLog_DisableIgnoresPodsAboveSize(t *testing.T) {
	cr := auditCR()
	fa, wanted := enabledFakeAudit(t, cr)
	cr.Status.AuditLog = enabledStatus()
	cr.Spec.PXC.AuditLog.Enabled = false
	objs := append([]runtime.Object{cr, auditFlagCM(cr, "true"), auditPod(cr, 3, true)}, auditPods(cr, 3)...)
	r := auditReconciler(t, fa, nil, objs...)
	putAuditState(t, r.client, cr, enabledState(cr, wanted, time.Now().Add(-time.Minute)))
	setAuditPodNotReady(t, r.client, cr, cr.Name+"-pxc-1")

	require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
	assert.Equal(t, api.AuditLogStateDisabling, cr.Status.AuditLog.State)
	assert.Contains(t, cr.Status.AuditLog.Message, "waiting for all pods to be ready")
	assert.Equal(t, 0, fa.connects)
	value, _ := flagValue(t, r.client, cr)
	assert.Equal(t, "true", value)
}

func TestReconcileAuditLog_EnableIgnoresPodsAboveSize(t *testing.T) {
	cr := auditCR()
	fa := newFakeAuditCluster()
	objs := append([]runtime.Object{cr, auditPod(cr, 3, true)}, auditPods(cr, 3)...)
	r := auditReconciler(t, fa, nil, objs...)
	setAuditPodNotReady(t, r.client, cr, cr.Name+"-pxc-1")

	require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
	assert.Equal(t, api.AuditLogStateEnabling, cr.Status.AuditLog.State)
	assert.Contains(t, cr.Status.AuditLog.Message, "waiting for all pods to be ready")
	assert.Equal(t, 0, fa.connects)
}

func TestReconcileAuditLog_DisableAsksTheServerNotTheStatus(t *testing.T) {
	cr := auditCR()
	fa, wanted := enabledFakeAudit(t, cr)
	cr.Status.AuditLog = enabledStatus()
	cr.Spec.PXC.AuditLog.Enabled = false
	fa.installed = false
	fa.noTables = true
	r := auditReconciler(t, fa, nil, append([]runtime.Object{cr, auditFlagCM(cr, "true")}, auditPods(cr, 3)...)...)
	putAuditState(t, r.client, cr, enabledState(cr, wanted, time.Now().Add(-time.Minute)))

	require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
	assert.Equal(t, api.AuditLogStateDisabled, cr.Status.AuditLog.State)
	assert.Empty(t, fa.log)
	value, _ := flagValue(t, r.client, cr)
	assert.Equal(t, "false", value)
}

func TestReconcileAuditLog_DisableWaitsForTheInactivePlugin(t *testing.T) {
	tests := map[string]*api.AuditLogStatus{
		"enabled":  enabledStatus(),
		"disabled": {State: api.AuditLogStateDisabled, Size: 3},
		"lost":     nil,
	}
	for name, status := range tests {
		t.Run(name, func(t *testing.T) {
			cr := auditCR()
			fa, _ := enabledFakeAudit(t, cr)
			fa.installed = false
			cr.Status.AuditLog = status
			cr.Spec.PXC.AuditLog.Enabled = false
			r := auditReconciler(t, fa, nil, append([]runtime.Object{cr, auditFlagCM(cr, "true")}, auditPods(cr, 3)...)...)

			require.ErrorContains(t, r.reconcileAuditLog(t.Context(), cr), cr.Name+"-pxc-0: audit_log_filter is not active")
			require.NotNil(t, cr.Status.AuditLog)
			assert.Equal(t, api.AuditLogStateError, cr.Status.AuditLog.State)
			assert.Contains(t, cr.Status.AuditLog.Message, "audit_log_filter is not active")
			assert.Contains(t, fa.rules, "%")
			assert.Empty(t, fa.log)
			value, _ := flagValue(t, r.client, cr)
			assert.Equal(t, "true", value)

			fa.installed = true
			require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
			assert.Equal(t, api.AuditLogStateDisabled, cr.Status.AuditLog.State)
			assert.NotContains(t, fa.rules, "%")
			value, _ = flagValue(t, r.client, cr)
			assert.Equal(t, "false", value)
		})
	}
}

func TestReconcileAuditLog_DisableIsRepeatedUntilEveryPodIsFlushed(t *testing.T) {
	cr := auditCR()
	fa, wanted := enabledFakeAudit(t, cr)
	cr.Status.AuditLog = enabledStatus()
	cr.Spec.PXC.AuditLog.Enabled = false
	fa.unreachable[cr.Name+"-pxc-2"] = true
	r := auditReconciler(t, fa, nil, append([]runtime.Object{cr, auditFlagCM(cr, "true")}, auditPods(cr, 3)...)...)
	putAuditState(t, r.client, cr, enabledState(cr, wanted, time.Now().Add(-time.Minute)))

	require.ErrorContains(t, r.reconcileAuditLog(t.Context(), cr), "remove operator audit rules")
	assert.Equal(t, api.AuditLogStateError, cr.Status.AuditLog.State)
	assert.Contains(t, cr.Status.AuditLog.Message, cr.Name+"-pxc-2")
	assert.EqualValues(t, 0, cr.Status.AuditLog.Ready)
	value, _ := flagValue(t, r.client, cr)
	assert.Equal(t, "true", value)

	fa.unreachable[cr.Name+"-pxc-2"] = false
	require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
	assert.Equal(t, api.AuditLogStateDisabled, cr.Status.AuditLog.State)
	assert.Equal(t, 1, fa.count("-pxc-2:flush"))
	value, _ = flagValue(t, r.client, cr)
	assert.Equal(t, "false", value)
}

func TestReconcileAuditLog_WaitingStatusCountsNoReadyPods(t *testing.T) {
	cr := auditCR()
	cr.Status.PXC.Ready = 0
	fa, wanted := enabledFakeAudit(t, cr)
	cr.Status.AuditLog = enabledStatus()
	r := auditReconciler(t, fa, nil, append([]runtime.Object{cr, auditFlagCM(cr, "true")}, auditPods(cr, 0)...)...)
	putAuditState(t, r.client, cr, enabledState(cr, wanted, time.Now().Add(-time.Minute)))

	require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
	assert.Equal(t, api.AuditLogStateEnabling, cr.Status.AuditLog.State)
	assert.Equal(t, "waiting for a ready pod", cr.Status.AuditLog.Message)
	assert.EqualValues(t, 0, cr.Status.AuditLog.Ready)
	assert.Len(t, storedAuditState(t, r.client, cr).Pods, 3)
}

func TestReconcileAuditLog_PodsThatWaitForCrashRecoveryAreNotAsked(t *testing.T) {
	waiting := func(cr *api.PerconaXtraDBCluster) *fakeExec {
		return &fakeExec{logs: []string{logPrefix + ":" + cr.Name + "-pxc-0:6f1b3a52-8c0d-11f0-9b53-0a58a9feac02:7:"}}
	}

	t.Run("audit enabled", func(t *testing.T) {
		cr := auditCR()
		cr.Status.PXC.Ready = 0
		fa, wanted := enabledFakeAudit(t, cr)
		cr.Status.AuditLog = enabledStatus()
		r := auditReconciler(t, fa, waiting(cr), append([]runtime.Object{cr, auditFlagCM(cr, "true")}, auditPods(cr, 3)...)...)
		putAuditState(t, r.client, cr, enabledState(cr, wanted, time.Now().Add(-time.Hour)))

		require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
		assert.Equal(t, 0, fa.connects)
		assert.Equal(t, api.AuditLogStateEnabling, cr.Status.AuditLog.State)
		assert.Equal(t, "waiting for a ready pod", cr.Status.AuditLog.Message)
	})

	t.Run("audit switched off", func(t *testing.T) {
		cr := auditCR()
		cr.Status.PXC.Ready = 0
		fa, wanted := enabledFakeAudit(t, cr)
		cr.Status.AuditLog = enabledStatus()
		cr.Spec.PXC.AuditLog.Enabled = false
		r := auditReconciler(t, fa, waiting(cr), append([]runtime.Object{cr, auditFlagCM(cr, "true")}, auditPods(cr, 3)...)...)
		putAuditState(t, r.client, cr, enabledState(cr, wanted, time.Now().Add(-time.Minute)))

		require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
		assert.Equal(t, 0, fa.connects)
		assert.Equal(t, api.AuditLogStateDisabling, cr.Status.AuditLog.State)
		assert.Contains(t, cr.Status.AuditLog.Message, "waiting for all pods to be ready")
	})

	t.Run("audit not managed", func(t *testing.T) {
		cr := auditCR()
		cr.Status.PXC.Ready = 0
		cr.Spec.PXC.AuditLog = nil
		checked := metav1.NewTime(auditPodStart.Add(-time.Hour))
		cr.Status.AuditLog = &api.AuditLogStatus{State: api.AuditLogStateDisabled, Size: 3}
		fa := newFakeAuditCluster()
		r := auditReconciler(t, fa, waiting(cr), append([]runtime.Object{cr}, auditPods(cr, 3)...)...)
		putAuditState(t, r.client, cr, &audit.State{LastChecked: &checked})

		require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
		assert.Equal(t, 0, fa.connects)
		assert.Equal(t, api.AuditLogStateDisabled, cr.Status.AuditLog.State)
	})
}

func TestReconcileAuditLog_PodsThatServeWhileNoneCountsAsReadyAreAsked(t *testing.T) {
	cr := auditCR()
	cr.Status.PXC.Ready = 0
	fa, wanted := enabledFakeAudit(t, cr)
	cr.Status.AuditLog = enabledStatus()
	cr.Spec.PXC.AuditLog.Enabled = false
	r := auditReconciler(t, fa, nil, append([]runtime.Object{cr, auditFlagCM(cr, "true")}, auditPods(cr, 3)...)...)
	putAuditState(t, r.client, cr, enabledState(cr, wanted, time.Now().Add(-time.Minute)))

	require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
	assert.Equal(t, api.AuditLogStateDisabled, cr.Status.AuditLog.State)
	assert.Empty(t, fa.rules)
}

func TestReconcileAuditLog_PodsAreNotAskedWhenTheCrashRecoveryCheckFails(t *testing.T) {
	cr := auditCR()
	cr.Status.PXC.Ready = 0
	fa, wanted := enabledFakeAudit(t, cr)
	cr.Status.AuditLog = enabledStatus()
	exec := &fakeExec{logs: []string{logPrefix + ":bad"}}
	r := auditReconciler(t, fa, exec, append([]runtime.Object{cr, auditFlagCM(cr, "true")}, auditPods(cr, 3)...)...)
	putAuditState(t, r.client, cr, enabledState(cr, wanted, time.Now().Add(-time.Hour)))

	require.ErrorContains(t, r.reconcileAuditLog(t.Context(), cr), "check crash recovery")
	assert.Equal(t, 0, fa.connects)
	assert.Equal(t, api.AuditLogStateEnabled, cr.Status.AuditLog.State)
}

func TestReconcileAuditLog_ReplicaClusterIsNotWritten(t *testing.T) {
	t.Run("block removed after the error", func(t *testing.T) {
		cr := auditCR()
		cr.Spec.PXC.AuditLog = nil
		cr.Spec.PXC.ReplicationChannels = []api.ReplicationChannel{{Name: "from_source"}}
		cr.Status.AuditLog = &api.AuditLogStatus{State: api.AuditLogStateError, Message: "audit log is not supported on a replica cluster"}
		fa := newFakeAuditCluster()
		r := auditReconciler(t, fa, nil, append([]runtime.Object{cr}, auditPods(cr, 3)...)...)
		putAuditState(t, r.client, cr, &audit.State{Pods: map[string]audit.PodState{cr.Name + "-pxc-0": {Rotated: true}}})

		require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
		assert.Nil(t, cr.Status.AuditLog)
		assert.Equal(t, 0, fa.connects)
		assert.Equal(t, &audit.State{}, storedAuditState(t, r.client, cr))
	})

	t.Run("field off, operator rows came from the source", func(t *testing.T) {
		cr := auditCR()
		cr.Spec.PXC.AuditLog = nil
		cr.Spec.PXC.ReplicationChannels = []api.ReplicationChannel{{Name: "from_source"}}
		cr.Status.AuditLog = &api.AuditLogStatus{State: api.AuditLogStateDisabled, Size: 3}
		fa := newFakeAuditCluster()
		fa.assign(auditPodNames(cr), "%", audit.DefaultFilterName)
		r := auditReconciler(t, fa, nil, append([]runtime.Object{cr}, auditPods(cr, 3)...)...)

		require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
		assert.Equal(t, api.AuditLogStateDisabled, cr.Status.AuditLog.State)
		assert.Equal(t, 0, fa.connects)
		assert.Empty(t, fa.log)
		assert.Nil(t, storedAuditState(t, r.client, cr))
	})

	t.Run("field on, rules in the status", func(t *testing.T) {
		cr := auditCR()
		cr.Spec.PXC.ReplicationChannels = []api.ReplicationChannel{{Name: "from_source"}}
		fa, wanted := enabledFakeAudit(t, cr)
		cr.Status.AuditLog = enabledStatus()
		r := auditReconciler(t, fa, nil, append([]runtime.Object{cr, auditFlagCM(cr, "true")}, auditPods(cr, 3)...)...)
		putAuditState(t, r.client, cr, enabledState(cr, wanted, time.Now().Add(-time.Minute)))

		require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
		assert.Equal(t, api.AuditLogStateError, cr.Status.AuditLog.State)
		assert.Contains(t, cr.Status.AuditLog.Message, "replica cluster")
		assert.Empty(t, fa.log)
	})
}

func TestReconcileAuditLog_DisabledDoesNothingAfterPodRestart(t *testing.T) {
	cr := auditCR()
	cr.Spec.PXC.AuditLog = nil
	checked := metav1.NewTime(auditPodStart.Add(-time.Hour))
	cr.Status.AuditLog = &api.AuditLogStatus{State: api.AuditLogStateDisabled, Size: 3, Message: "still recording by rules the operator did not create: app@% -> mine"}
	status := *cr.Status.AuditLog
	fa := newFakeAuditCluster()
	r := auditReconciler(t, fa, nil, append([]runtime.Object{cr, auditFlagCM(cr, "false")}, auditPods(cr, 3)...)...)
	putAuditState(t, r.client, cr, &audit.State{LastChecked: &checked})

	require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
	assert.Equal(t, 0, fa.connects)
	assert.Equal(t, status, *cr.Status.AuditLog)
}

func TestReconcileAuditLog_PendingPodIsNamedInStatus(t *testing.T) {
	cr := auditCR()
	fa, wanted := enabledFakeAudit(t, cr)
	cr.Status.AuditLog = enabledStatus()
	st := enabledState(cr, wanted, time.Now().Add(-time.Minute))
	delete(st.Pods, cr.Name+"-pxc-2")
	fa.unreachable[cr.Name+"-pxc-2"] = true
	r := auditReconciler(t, fa, nil, append([]runtime.Object{cr, auditFlagCM(cr, "true")}, auditPods(cr, 3)...)...)
	putAuditState(t, r.client, cr, st)

	require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
	assert.Equal(t, api.AuditLogStateEnabling, cr.Status.AuditLog.State)
	assert.EqualValues(t, 2, cr.Status.AuditLog.Ready)
	assert.Contains(t, cr.Status.AuditLog.Message, "not verified")
	assert.Contains(t, cr.Status.AuditLog.Message, cr.Name+"-pxc-2")
	assert.Contains(t, cr.Status.AuditLog.Message, "unreachable")
}

func TestReconcileAuditLog_RuleChangeWaitsForAPodThatCannotBeRead(t *testing.T) {
	cr := auditCR()
	fa, wanted := enabledFakeAudit(t, cr)
	cr.Status.AuditLog = enabledStatus()
	cr.Spec.PXC.AuditLog.Filter = `{"filter":{"log":true}}`
	fa.unreachable[cr.Name+"-pxc-2"] = true
	r := auditReconciler(t, fa, nil, append([]runtime.Object{cr, auditFlagCM(cr, "true")}, auditPods(cr, 3)...)...)
	putAuditState(t, r.client, cr, enabledState(cr, wanted, time.Now().Add(-time.Minute)))

	err := r.reconcileAuditLog(t.Context(), cr)

	require.ErrorContains(t, err, "compare audit tables with "+cr.Name+"-pxc-2")
	assert.Equal(t, api.AuditLogStateEnabling, cr.Status.AuditLog.State)
	assert.Contains(t, cr.Status.AuditLog.Message, "compare audit tables with "+cr.Name+"-pxc-2")
	assert.Empty(t, fa.log)
	assert.Equal(t, audit.DefaultFilterName, fa.rules["%"])
}

func TestReconcileAuditLog_PodDownIsNotPolled(t *testing.T) {
	cr := auditCR()
	fa, wanted := enabledFakeAudit(t, cr)
	cr.Status.AuditLog = enabledStatus()
	r := auditReconciler(t, fa, nil, append([]runtime.Object{cr, auditFlagCM(cr, "true")}, auditPods(cr, 2)...)...)
	putAuditState(t, r.client, cr, enabledState(cr, wanted, time.Now().Add(-time.Minute)))

	require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
	assert.Equal(t, api.AuditLogStateEnabling, cr.Status.AuditLog.State)
	connects := fa.connects
	require.NotZero(t, connects)

	require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
	assert.Equal(t, connects, fa.connects)
	assert.Empty(t, fa.log)
}

func TestReconcileAuditLog_WaitingStateEndsWhenPodsAreBack(t *testing.T) {
	cr := auditCR()
	fa, wanted := enabledFakeAudit(t, cr)
	cr.Status.AuditLog = enabledStatus()
	r := auditReconciler(t, fa, nil, append([]runtime.Object{cr, auditFlagCM(cr, "true")}, auditPods(cr, 0)...)...)
	putAuditState(t, r.client, cr, enabledState(cr, wanted, time.Now().Add(-time.Minute)))

	require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
	assert.Equal(t, api.AuditLogStateEnabling, cr.Status.AuditLog.State)
	assert.Equal(t, "waiting for a ready pod", cr.Status.AuditLog.Message)

	for i, name := range auditPodNames(cr) {
		setAuditPodReady(t, r.client, cr, name, auditPodStart.Add(time.Duration(i)*time.Minute))
	}
	require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
	assert.Equal(t, api.AuditLogStateEnabled, cr.Status.AuditLog.State)
	assert.Empty(t, cr.Status.AuditLog.Message)
	assert.Empty(t, fa.log)
}

func TestReconcileAuditLog_OpenSessionsMessage(t *testing.T) {
	const msg = "sessions opened before the change are not recorded until they reconnect"

	t.Run("8.4 first enable", func(t *testing.T) {
		cr := auditCR()
		cr.Status.PXC.Version = "8.4.8-8.1"
		r := auditReconciler(t, newFakeAuditCluster(), nil, append([]runtime.Object{cr}, auditPods(cr, 3)...)...)

		require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
		assert.Equal(t, api.AuditLogStateEnabled, cr.Status.AuditLog.State)
		assert.Contains(t, cr.Status.AuditLog.Message, msg)
	})

	t.Run("8.0 first enable", func(t *testing.T) {
		cr := auditCR()
		r := auditReconciler(t, newFakeAuditCluster(), nil, append([]runtime.Object{cr}, auditPods(cr, 3)...)...)

		require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
		assert.NotContains(t, cr.Status.AuditLog.Message, msg)
	})

	t.Run("8.4 recheck with the same rules", func(t *testing.T) {
		cr := auditCR()
		cr.Status.PXC.Version = "8.4.8-8.1"
		fa, wanted := enabledFakeAudit(t, cr)
		cr.Status.AuditLog = enabledStatus()
		r := auditReconciler(t, fa, nil, append([]runtime.Object{cr, auditFlagCM(cr, "true")}, auditPods(cr, 3)...)...)
		putAuditState(t, r.client, cr, enabledState(cr, wanted, time.Now().Add(-11*time.Minute)))

		require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
		assert.NotContains(t, cr.Status.AuditLog.Message, msg)
	})
}

func TestReconcileAuditLog_WaitsUntilAuditIsActiveOnEveryPod(t *testing.T) {
	cr := auditCR()
	fa := newFakeAuditCluster()
	fa.notActive["audit-pxc-1"] = true
	r := auditReconciler(t, fa, nil, append([]runtime.Object{cr}, auditPods(cr, 3)...)...)

	require.ErrorContains(t, r.reconcileAuditLog(t.Context(), cr), "audit-pxc-1 (audit_log_filter is not active)")
	assert.Equal(t, api.AuditLogStateEnabling, cr.Status.AuditLog.State)
	assert.Contains(t, cr.Status.AuditLog.Message, "audit-pxc-1 (audit_log_filter is not active)")
	for _, w := range fa.log {
		assert.NotContains(t, w, "audit-pxc-1:")
	}
	_, exists := flagValue(t, r.client, cr)
	assert.False(t, exists)

	fa.notActive["audit-pxc-1"] = false
	require.NoError(t, r.reconcileAuditLog(t.Context(), cr))
	assert.Equal(t, api.AuditLogStateEnabled, cr.Status.AuditLog.State)
	assert.EqualValues(t, 3, cr.Status.AuditLog.Ready)
	value, _ := flagValue(t, r.client, cr)
	assert.Equal(t, "true", value)
}
