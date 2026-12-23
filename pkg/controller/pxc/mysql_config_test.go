package pxc

import (
	"context"
	"crypto/md5"
	"errors"
	"fmt"
	"maps"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/percona/percona-xtradb-cluster-operator/pkg/apis"
	api "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/naming"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/app/config"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/app/statefulset"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/queries"
)

type fakeGlobalVariables struct {
	setErrs  map[string]error
	current  map[string]string
	getErr   error
	closeErr error
	set      map[string]string
	closed   bool
}

func (f *fakeGlobalVariables) SetGlobalVariable(name, value string) error {
	if err, ok := f.setErrs[name]; ok {
		return err
	}
	if f.set == nil {
		f.set = make(map[string]string)
	}
	f.set[name] = value
	return nil
}

func (f *fakeGlobalVariables) GlobalVariable(name string) (string, error) {
	if f.getErr != nil {
		return "", f.getErr
	}
	return f.current[name], nil
}

func (f *fakeGlobalVariables) Close() error {
	f.closed = true
	return f.closeErr
}

func connectTo(db globalVariables, err error) globalVariablesConnector {
	return func(context.Context, corev1.Pod) (globalVariables, error) {
		return db, err
	}
}

func TestSetPodGlobalVariables(t *testing.T) {
	errClose := errors.New("close failed")
	errConnect := errors.New("connection refused")
	errDriver := errors.New("driver: bad connection")

	conf := config.MySQLdConfig{
		"max_connections":                 "200",
		"innodb_buffer_pool_chunk_size":   "128M",
		"loose_audit_log_policy":          "ALL",
		"plugin_load_add":                 "audit_log.so",
		"audit_log_filter.max_size":       "536870912",
		"loose_audit_log_filter.max_size": "536870912",
		"wsrep_provider_options":          "gcs.fc_limit=73;gcache.size=128M",
	}

	tests := map[string]struct {
		options     []string
		db          *fakeGlobalVariables
		connectErr  error
		wantRestart bool
		wantSet     map[string]string
		wantErr     error
		wantErrMsg  string
	}{
		"dynamic options": {
			options: []string{"max_connections", "wsrep_provider_options"},
			db:      &fakeGlobalVariables{},
			wantSet: map[string]string{
				"max_connections":        "200",
				"wsrep_provider_options": "gcs.fc_limit=73;gcache.size=128M",
			},
		},
		"read-only option already holding the value": {
			options: []string{"innodb_buffer_pool_chunk_size"},
			db: &fakeGlobalVariables{
				setErrs: map[string]error{"innodb_buffer_pool_chunk_size": queries.ErrReadOnlyVariable},
				current: map[string]string{"innodb_buffer_pool_chunk_size": "134217728"},
			},
		},
		"read-only option with another value": {
			options: []string{"innodb_buffer_pool_chunk_size"},
			db: &fakeGlobalVariables{
				setErrs: map[string]error{"innodb_buffer_pool_chunk_size": queries.ErrReadOnlyVariable},
				current: map[string]string{"innodb_buffer_pool_chunk_size": "1048576"},
			},
			wantRestart: true,
		},
		"read-only option that cannot be read back": {
			options: []string{"innodb_buffer_pool_chunk_size"},
			db: &fakeGlobalVariables{
				setErrs: map[string]error{"innodb_buffer_pool_chunk_size": queries.ErrReadOnlyVariable},
				getErr:  errDriver,
			},
			wantRestart: true,
		},
		"provider options rejected but held": {
			options: []string{"wsrep_provider_options"},
			db: &fakeGlobalVariables{
				setErrs: map[string]error{"wsrep_provider_options": queries.ErrIncorrectArguments},
				current: map[string]string{"wsrep_provider_options": "gcache.size = 134217728; gcs.fc_limit = 73; pc.weight = 10"},
			},
		},
		"provider options rejected and not held": {
			options: []string{"wsrep_provider_options"},
			db: &fakeGlobalVariables{
				setErrs: map[string]error{"wsrep_provider_options": queries.ErrIncorrectArguments},
				current: map[string]string{"wsrep_provider_options": "gcache.size = 128M; gcs.fc_limit = 16"},
			},
			wantRestart: true,
		},
		"unknown loose option": {
			options: []string{"loose_audit_log_policy"},
			db: &fakeGlobalVariables{
				setErrs: map[string]error{"audit_log_policy": queries.ErrUnknownVariable},
			},
		},
		"name rejected by validation restarts and applies the rest": {
			options: []string{"audit_log_filter.max_size", "max_connections"},
			db: &fakeGlobalVariables{
				setErrs: map[string]error{"audit_log_filter.max_size": queries.ErrInvalidVariableName},
			},
			wantRestart: true,
			wantSet:     map[string]string{"max_connections": "200"},
		},
		"loose option rejected by validation": {
			options: []string{"loose_audit_log_filter.max_size"},
			db: &fakeGlobalVariables{
				setErrs: map[string]error{"audit_log_filter.max_size": queries.ErrInvalidVariableName},
			},
		},
		"startup option without a variable": {
			options: []string{"plugin_load_add"},
			db: &fakeGlobalVariables{
				setErrs: map[string]error{"plugin_load_add": queries.ErrUnknownVariable},
			},
			wantRestart: true,
		},
		"incorrect arguments for another option": {
			options: []string{"max_connections"},
			db: &fakeGlobalVariables{
				setErrs: map[string]error{"max_connections": queries.ErrIncorrectArguments},
			},
			wantRestart: true,
		},
		"value rejected at runtime": {
			options: []string{"max_connections"},
			db: &fakeGlobalVariables{
				setErrs: map[string]error{"max_connections": queries.ErrValueRejected},
			},
			wantRestart: true,
		},
		"non mysql error": {
			options: []string{"max_connections"},
			db: &fakeGlobalVariables{
				setErrs: map[string]error{"max_connections": errDriver},
			},
			wantErr: errDriver,
		},
		"connection fails": {
			options:    []string{"max_connections"},
			connectErr: errConnect,
			wantErr:    errConnect,
		},
		"close fails": {
			options: []string{"max_connections"},
			db:      &fakeGlobalVariables{closeErr: errClose},
			wantErr: errClose,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			var db globalVariables
			if tc.db != nil {
				db = tc.db
			}
			pod := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "cluster1-pxc-0"}}

			restart, err := setPodGlobalVariables(t.Context(), pod, connectTo(db, tc.connectErr), conf, tc.options)
			switch {
			case tc.wantErr != nil:
				require.ErrorIs(t, err, tc.wantErr)
				assert.False(t, restart)
				return
			case tc.wantErrMsg != "":
				require.ErrorContains(t, err, tc.wantErrMsg)
				assert.False(t, restart)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantRestart, restart)
			assert.Equal(t, tc.wantSet, tc.db.set)
			assert.True(t, tc.db.closed)
		})
	}
}

func TestSetGlobalVariablesAcrossPods(t *testing.T) {
	pods := []corev1.Pod{
		{ObjectMeta: metav1.ObjectMeta{Name: "cluster1-pxc-0"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "cluster1-pxc-1"}},
	}
	conf := config.MySQLdConfig{"innodb_purge_threads": "4"}

	dbs := map[string]*fakeGlobalVariables{
		"cluster1-pxc-0": {current: map[string]string{"innodb_purge_threads": "4"}},
		"cluster1-pxc-1": {current: map[string]string{"innodb_purge_threads": "1"}},
	}
	for _, db := range dbs {
		db.setErrs = map[string]error{"innodb_purge_threads": queries.ErrReadOnlyVariable}
	}
	connect := func(_ context.Context, pod corev1.Pod) (globalVariables, error) {
		return dbs[pod.Name], nil
	}

	restart, err := setGlobalVariables(t.Context(), pods, connect, conf, []string{"innodb_purge_threads"})
	require.NoError(t, err)
	assert.True(t, restart)

	failing := func(_ context.Context, pod corev1.Pod) (globalVariables, error) {
		return nil, errors.New("refused")
	}
	_, err = setGlobalVariables(t.Context(), pods, failing, conf, []string{"innodb_purge_threads"})
	require.ErrorContains(t, err, "pod cluster1-pxc-0")
}

func TestPodsRunCurrentConfig(t *testing.T) {
	emptyHash := fmt.Sprintf("%x", md5.Sum(nil))

	tests := map[string]struct {
		annotations map[string]string
		autoConfig  bool
		funcs       interceptor.Funcs
		want        bool
		wantErr     error
	}{
		"created on a live config version": {want: true},
		"started with the current configuration": {
			annotations: map[string]string{configHashAnnotation: emptyHash},
			want:        true,
		},
		"started with the current configuration and logcollector": {
			annotations: map[string]string{configHashAnnotation: emptyHash + "logcollector"},
			want:        true,
		},
		"configuration changed since the pods started": {
			annotations: map[string]string{configHashAnnotation: "stale"},
		},
		"autoconfig enabled": {
			annotations: map[string]string{configHashAnnotation: emptyHash},
			autoConfig:  true,
		},
		"custom configuration unreadable": {
			annotations: map[string]string{configHashAnnotation: emptyHash},
			funcs:       interceptor.Funcs{Get: failGet[*corev1.Secret]()},
			wantErr:     errAPI,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cr := newMySQLConfigCR()
			if tc.autoConfig {
				cr.Spec.PXC.AutoConfig.Enabled = new(true)
			}
			sts := newMySQLConfigSts(cr)
			sts.Spec.Template.Annotations = tc.annotations
			r := newConfigReconcilerWithFuncs(t, tc.funcs, cr, sts)

			got, err := r.podsRunCurrentConfig(t.Context(), cr, sts)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestReconcileMySQLConfigReportsFailures(t *testing.T) {
	tests := map[string]struct {
		modify    func(cr *api.PerconaXtraDBCluster)
		funcs     interceptor.Funcs
		wantEvent string
	}{
		"sync failure is an event once": {
			modify:    func(cr *api.PerconaXtraDBCluster) {},
			funcs:     interceptor.Funcs{Get: failGet[*corev1.Secret]()},
			wantEvent: naming.EventMySQLConfigSyncFailed,
		},
		"held configuration is not reported again": {
			modify: func(cr *api.PerconaXtraDBCluster) {
				cr.Spec.PXC.Configuration = ""
				cr.Spec.PXC.AutoConfig = api.AutoConfigSpec{Enabled: new(true), Version: "8.4.7"}
				cr.Spec.PXC.Resources.Limits = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourceMemory: resource.MustParse("4Gi")}
				cr.Status.PXC.Version = "8.0.46-37.1"
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cr := newMySQLConfigCR()
			tc.modify(cr)
			r := newConfigReconcilerWithFuncs(t, tc.funcs, cr, newMySQLConfigSts(cr))
			recorder := record.NewFakeRecorder(10)
			r.recorder = recorder

			r.reconcileMySQLConfig(t.Context(), cr, false)
			r.reconcileMySQLConfig(t.Context(), cr, false)

			if tc.wantEvent == "" {
				assert.Empty(t, recorder.Events)
				return
			}
			require.Len(t, recorder.Events, 1)
			assert.Contains(t, <-recorder.Events, tc.wantEvent)
		})
	}
}

func TestWarnOnce(t *testing.T) {
	type step struct {
		report  []string
		resolve string
	}
	tests := map[string]struct {
		steps      []step
		wantEvents int
	}{
		"first problem is reported": {
			steps:      []step{{report: []string{"Reason", "message"}}},
			wantEvents: 1,
		},
		"same problem is not reported again": {
			steps:      []step{{report: []string{"Reason", "message"}}, {report: []string{"Reason", "message"}}},
			wantEvents: 1,
		},
		"changed message is reported": {
			steps:      []step{{report: []string{"Reason", "old"}}, {report: []string{"Reason", "new"}}},
			wantEvents: 2,
		},
		"problem that returns after it was resolved is reported again": {
			steps:      []step{{report: []string{"Reason", "message"}}, {resolve: "Reason"}, {report: []string{"Reason", "message"}}},
			wantEvents: 2,
		},
		"resolving another reason keeps the problem": {
			steps:      []step{{report: []string{"Reason", "message"}}, {resolve: "Other"}, {report: []string{"Reason", "message"}}},
			wantEvents: 1,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cr := newMySQLConfigCR()
			r := newConfigReconciler(t, cr)
			recorder := record.NewFakeRecorder(10)
			r.recorder = recorder

			for _, s := range tc.steps {
				if s.report != nil {
					r.warnOnce(t.Context(), cr, s.report[0], s.report[1])
				}
				if s.resolve != "" {
					r.clearWarnings(t.Context(), cr, s.resolve)
				}
			}
			assert.Len(t, recorder.Events, tc.wantEvents)
		})
	}
}

func TestMySQLConfigEventsOncePerChange(t *testing.T) {
	cr := newMySQLConfigCR()
	cr.Spec.PXC.Configuration = ""
	cr.Spec.PXC.AutoConfig = api.AutoConfigSpec{Enabled: new(true), LoadType: api.AutoConfigLoadTypeSomeWrites, Version: "8.4.7"}
	cr.Spec.PXC.Resources.Limits = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourceMemory: resource.MustParse("4Gi")}
	cr.Status.PXC.Version = "8.0.46-37.1"
	r := newConfigReconciler(t, cr, newMySQLConfigSts(cr))
	recorder := record.NewFakeRecorder(10)
	r.recorder = recorder

	for range 3 {
		_, err := r.reconcileAutotuneConfigMap(t.Context(), cr)
		require.NoError(t, err)
		r.reconcileMySQLConfig(t.Context(), cr, false)
	}
	require.Len(t, recorder.Events, 1)
	assert.Contains(t, <-recorder.Events, naming.EventAutoConfigVersionMismatch)

	cr.Status.PXC.Version = "8.4.11-12.1"
	_, err := r.reconcileAutotuneConfigMap(t.Context(), cr)
	require.NoError(t, err)
	cr.Status.PXC.Version = "8.0.46-37.1"
	_, err = r.reconcileAutotuneConfigMap(t.Context(), cr)
	require.NoError(t, err)
	require.Len(t, recorder.Events, 1, "a mismatch that comes back is reported again")
}

func TestSyncMySQLConfigChangeEvents(t *testing.T) {
	tests := map[string]struct {
		applied   config.MySQLdConfig
		db        *fakeGlobalVariables
		wantEvent string
	}{
		"applied live": {
			applied:   config.MySQLdConfig{"max_connections": "100"},
			db:        &fakeGlobalVariables{},
			wantEvent: naming.EventMySQLConfigApplied,
		},
		"restart for a read-only option": {
			applied: config.MySQLdConfig{"max_connections": "100"},
			db: &fakeGlobalVariables{
				setErrs: map[string]error{"max_connections": queries.ErrReadOnlyVariable},
				current: map[string]string{"max_connections": "100"},
			},
			wantEvent: naming.EventMySQLConfigRestart,
		},
		"restart for a removed option": {
			applied:   config.MySQLdConfig{"max_connections": "200", "sync_binlog": "1"},
			db:        &fakeGlobalVariables{},
			wantEvent: naming.EventMySQLConfigRestart,
		},
		"nothing changed": {
			applied: config.MySQLdConfig{"max_connections": "200"},
			db:      &fakeGlobalVariables{},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cr := newMySQLConfigCR()
			r := newConfigReconciler(t, append([]client.Object{cr, newMySQLConfigSts(cr), appliedRecordOf(t, cr, tc.applied)}, newReadyPXCPods(cr, true)...)...)
			recorder := record.NewFakeRecorder(10)
			r.recorder = recorder

			require.NoError(t, r.syncMySQLConfig(t.Context(), cr, connectTo(tc.db, nil), false))
			require.NoError(t, r.syncMySQLConfig(t.Context(), cr, connectTo(tc.db, nil), false))

			if tc.wantEvent == "" {
				assert.Empty(t, recorder.Events)
				return
			}
			require.Len(t, recorder.Events, 1, "the second sync has nothing to change")
			assert.Contains(t, <-recorder.Events, tc.wantEvent)
		})
	}
}

func TestAutoConfigParamsCachedPerReconcile(t *testing.T) {
	cr := newMySQLConfigCR()
	cr.Spec.PXC.Configuration = ""
	cr.Spec.PXC.AutoConfig = api.AutoConfigSpec{Enabled: new(true), LoadType: api.AutoConfigLoadTypeSomeWrites, Version: "8.4.7"}
	cr.Spec.PXC.Resources.Limits = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourceMemory: resource.MustParse("4Gi")}
	cr.Spec.PXC.VolumeSpec = &api.VolumeSpec{PersistentVolumeClaim: &corev1.PersistentVolumeClaimSpec{
		Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("100Gi")}},
	}}

	lists := 0
	r := newConfigReconcilerWithFuncs(t, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*corev1.PersistentVolumeClaimList); ok {
				lists++
			}
			return c.List(ctx, list, opts...)
		},
	}, cr)

	ctx := withAutoConfigCache(t.Context())
	first, err := r.autoConfigParams(ctx, cr)
	require.NoError(t, err)
	second, err := r.autoConfigParams(ctx, cr)
	require.NoError(t, err)
	assert.Same(t, first, second)
	assert.Equal(t, 1, lists)

	_, err = r.autoConfigParams(t.Context(), cr)
	require.NoError(t, err)
	assert.Equal(t, 2, lists, "without the cache every call calculates")
}

func TestRolloutInProgress(t *testing.T) {
	tests := map[string]struct {
		sts  appsv1.StatefulSet
		want bool
	}{
		"rolled out": {
			sts: appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{Generation: 2},
				Spec:       appsv1.StatefulSetSpec{Replicas: new(int32(3))},
				Status:     appsv1.StatefulSetStatus{ObservedGeneration: 2, UpdatedReplicas: 3},
			},
		},
		"spec not observed yet": {
			sts: appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{Generation: 3},
				Spec:       appsv1.StatefulSetSpec{Replicas: new(int32(3))},
				Status:     appsv1.StatefulSetStatus{ObservedGeneration: 2, UpdatedReplicas: 3},
			},
			want: true,
		},
		"pods left to replace": {
			sts: appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{Generation: 2},
				Spec:       appsv1.StatefulSetSpec{Replicas: new(int32(3))},
				Status:     appsv1.StatefulSetStatus{ObservedGeneration: 2, UpdatedReplicas: 1},
			},
			want: true,
		},
		"replicas default to one": {
			sts:  appsv1.StatefulSet{Status: appsv1.StatefulSetStatus{UpdatedReplicas: 1}},
			want: false,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, rolloutInProgress(&tc.sts))
		})
	}
}

func newMySQLConfigCR() *api.PerconaXtraDBCluster {
	cr := newCR("cluster1", "pxc")
	cr.Spec.CRVersion = liveConfigVersion
	cr.Spec.PXC.Configuration = "[mysqld]\nmax_connections=200"
	cr.Status.PXC.Status = api.AppStateReady
	return cr
}

func newMySQLConfigSts(cr *api.PerconaXtraDBCluster) *appsv1.StatefulSet {
	sts := statefulset.NewNode(cr).StatefulSet()
	sts.Spec.Replicas = new(cr.Spec.PXC.Size)
	sts.Status.UpdatedReplicas = cr.Spec.PXC.Size
	return sts
}

func newAppliedRecord(cr *api.PerconaXtraDBCluster, data string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: appliedMySQLConfigSecretName(cr), Namespace: cr.Namespace},
		Data:       map[string][]byte{appliedMySQLConfigKey: []byte(data)},
	}
}

func appliedRecordOf(t *testing.T, cr *api.PerconaXtraDBCluster, applied config.MySQLdConfig) *corev1.Secret {
	t.Helper()
	data, err := applied.JSON()
	require.NoError(t, err)
	return newAppliedRecord(cr, data)
}

func readAppliedRecord(t *testing.T, r *ReconcilePerconaXtraDBCluster, cr *api.PerconaXtraDBCluster) config.MySQLdConfig {
	t.Helper()
	applied, ok, err := r.appliedMySQLConfig(t.Context(), cr)
	require.NoError(t, err)
	if !ok {
		return nil
	}
	return applied
}

func newReadyPXCPods(cr *api.PerconaXtraDBCluster, ready bool) []client.Object {
	status := corev1.ConditionTrue
	if !ready {
		status = corev1.ConditionFalse
	}
	var pods []client.Object
	for _, name := range []string{"cluster1-pxc-0", "cluster1-pxc-1", "cluster1-pxc-2"} {
		pods = append(pods, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: cr.Namespace, Labels: naming.LabelsPXC(cr)},
			Status: corev1.PodStatus{
				Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: status}},
			},
		})
	}
	return pods
}

func newConfigReconciler(t *testing.T, objs ...client.Object) *ReconcilePerconaXtraDBCluster {
	t.Helper()
	return newConfigReconcilerWithFuncs(t, interceptor.Funcs{}, objs...)
}

func newConfigReconcilerWithFuncs(t *testing.T, funcs interceptor.Funcs, objs ...client.Object) *ReconcilePerconaXtraDBCluster {
	t.Helper()

	s := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(s))
	require.NoError(t, apis.AddToScheme(s))

	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).WithInterceptorFuncs(funcs).Build()
	return &ReconcilePerconaXtraDBCluster{client: cl, apiReader: cl, scheme: s, recorder: new(record.FakeRecorder)}
}

var errAPI = errors.New("api server unavailable")

func failGet[T client.Object]() func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
	return func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if _, ok := obj.(T); ok {
			return errAPI
		}
		return c.Get(ctx, key, obj, opts...)
	}
}

func failList[T client.ObjectList]() func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
	return func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
		if _, ok := list.(T); ok {
			return errAPI
		}
		return c.List(ctx, list, opts...)
	}
}

func failPatch[T client.Object]() func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
	return func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
		if _, ok := obj.(T); ok {
			return errAPI
		}
		return c.Patch(ctx, obj, patch, opts...)
	}
}

func failUpdate[T client.Object]() func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error {
	return func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
		if _, ok := obj.(T); ok {
			return errAPI
		}
		return c.Update(ctx, obj, opts...)
	}
}

func TestSyncMySQLConfigClientErrors(t *testing.T) {
	isRecord := func(name string) bool { return name == "cluster1-pxc-applied-config" }
	failRecordGet := func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if isRecord(key.Name) {
			return errAPI
		}
		return c.Get(ctx, key, obj, opts...)
	}
	failRecordCreate := func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
		if isRecord(obj.GetName()) {
			return errAPI
		}
		return c.Create(ctx, obj, opts...)
	}
	recorded := config.MySQLdConfig{"max_connections": "100"}

	tests := map[string]struct {
		applied    config.MySQLdConfig
		funcs      interceptor.Funcs
		wantErrMsg string
	}{
		"get statefulset": {
			funcs:      interceptor.Funcs{Get: failGet[*appsv1.StatefulSet]()},
			wantErrMsg: "get statefulset",
		},
		"get custom configuration": {
			funcs:      interceptor.Funcs{Get: failGet[*corev1.Secret]()},
			wantErrMsg: "get mysql config",
		},
		"get the record": {
			funcs:      interceptor.Funcs{Get: failRecordGet},
			wantErrMsg: "get applied mysql config: get secret/cluster1-pxc-applied-config",
		},
		"record the first configuration": {
			funcs:      interceptor.Funcs{Create: failRecordCreate},
			wantErrMsg: "write secret/cluster1-pxc-applied-config",
		},
		"update the record": {
			applied:    recorded,
			funcs:      interceptor.Funcs{Update: failUpdate[*corev1.Secret]()},
			wantErrMsg: "write secret/cluster1-pxc-applied-config",
		},
		"restart for a removed option": {
			applied:    config.MySQLdConfig{"max_connections": "200", "sync_binlog": "1"},
			funcs:      interceptor.Funcs{Patch: failPatch[*appsv1.StatefulSet]()},
			wantErrMsg: "patch statefulset/cluster1-pxc",
		},
		"list pods": {
			applied:    recorded,
			funcs:      interceptor.Funcs{List: failList[*corev1.PodList]()},
			wantErrMsg: "get ready pods",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cr := newMySQLConfigCR()
			objs := append([]client.Object{cr, newMySQLConfigSts(cr)}, newReadyPXCPods(cr, true)...)
			if tc.applied != nil {
				objs = append(objs, appliedRecordOf(t, cr, tc.applied))
			}
			r := newConfigReconcilerWithFuncs(t, tc.funcs, objs...)

			err := r.syncMySQLConfig(t.Context(), cr, connectTo(&fakeGlobalVariables{}, nil), false)
			require.ErrorIs(t, err, errAPI)
			assert.ErrorContains(t, err, tc.wantErrMsg)
		})
	}
}

func TestSyncMySQLConfigMalformedRecord(t *testing.T) {
	cr := newMySQLConfigCR()
	r := newConfigReconciler(t, cr, newMySQLConfigSts(cr), newAppliedRecord(cr, "{"))

	err := r.syncMySQLConfig(t.Context(), cr, connectTo(&fakeGlobalVariables{}, nil), false)
	require.ErrorContains(t, err, "parse secret/cluster1-pxc-applied-config")
}

func TestWriteAppliedMySQLConfig(t *testing.T) {
	cr := newMySQLConfigCR()
	cr.UID = "cr-uid"
	r := newConfigReconciler(t, cr)

	require.NoError(t, r.writeAppliedMySQLConfig(t.Context(), cr, config.MySQLdConfig{"max_connections": "100"}))
	require.NoError(t, r.writeAppliedMySQLConfig(t.Context(), cr, config.MySQLdConfig{"max_connections": "200"}))

	secret := new(corev1.Secret)
	require.NoError(t, r.client.Get(t.Context(), client.ObjectKey{Namespace: cr.Namespace, Name: appliedMySQLConfigSecretName(cr)}, secret))
	assert.True(t, metav1.IsControlledBy(secret, cr))
	assert.Equal(t, naming.LabelsCluster(cr), secret.Labels)
	written, _ := r.appliedConfigVersions.Load(cr.UID)
	assert.Equal(t, secret.ResourceVersion, written)
	assert.Equal(t, config.MySQLdConfig{"max_connections": "200"}, readAppliedRecord(t, r, cr))
}

func TestAppliedMySQLConfigReadsAPIOnlyWhenCacheIsStale(t *testing.T) {
	cr := newMySQLConfigCR()
	cr.UID = "cr-uid"
	cached := config.MySQLdConfig{"max_connections": "100"}
	fresh := config.MySQLdConfig{"max_connections": "200"}

	tests := map[string]struct {
		cacheObjs   []client.Object
		apiObjs     []client.Object
		written     string
		want        config.MySQLdConfig
		wantAPIRead bool
		wantWritten string
	}{
		"nothing written by this operator": {
			cacheObjs: []client.Object{appliedRecordOf(t, cr, cached)},
			apiObjs:   []client.Object{appliedRecordOf(t, cr, fresh)},
			want:      cached,
		},
		"cache has our last write": {
			cacheObjs:   []client.Object{appliedRecordOf(t, cr, cached)},
			apiObjs:     []client.Object{appliedRecordOf(t, cr, fresh)},
			written:     "999",
			want:        cached,
			wantWritten: "999",
		},
		"cache lags behind our last write": {
			cacheObjs:   []client.Object{appliedRecordOf(t, cr, cached)},
			apiObjs:     []client.Object{appliedRecordOf(t, cr, fresh)},
			written:     "1000",
			want:        fresh,
			wantAPIRead: true,
			wantWritten: "999",
		},
		"cache misses our first write": {
			apiObjs:     []client.Object{appliedRecordOf(t, cr, fresh)},
			written:     "1",
			want:        fresh,
			wantAPIRead: true,
			wantWritten: "999",
		},
		"record deleted": {
			written:     "1",
			wantAPIRead: true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := newConfigReconciler(t, tc.cacheObjs...)

			apiRead := false
			r.apiReader = fake.NewClientBuilder().WithScheme(r.scheme).WithObjects(tc.apiObjs...).
				WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						apiRead = true
						return c.Get(ctx, key, obj, opts...)
					},
				}).Build()
			if tc.written != "" {
				r.appliedConfigVersions.Store(cr.UID, tc.written)
			}

			assert.Equal(t, tc.want, readAppliedRecord(t, r, cr))
			assert.Equal(t, tc.wantAPIRead, apiRead)

			written, ok := r.appliedConfigVersions.Load(cr.UID)
			if tc.wantWritten == "" {
				assert.False(t, ok)
				return
			}
			assert.Equal(t, tc.wantWritten, written)
		})
	}
}

func TestAutoConfigParamsClientErrors(t *testing.T) {
	enabled := func(cr *api.PerconaXtraDBCluster) {
		cr.Spec.PXC.Configuration = ""
		cr.Spec.PXC.AutoConfig = api.AutoConfigSpec{Enabled: new(true), LoadType: api.AutoConfigLoadTypeSomeWrites, Version: "8.4.7"}
		cr.Spec.PXC.Resources.Limits = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourceMemory: resource.MustParse("4Gi")}
	}

	tests := map[string]struct {
		modify     func(cr *api.PerconaXtraDBCluster)
		objs       []client.Object
		funcs      interceptor.Funcs
		wantErr    error
		wantErrMsg string
	}{
		"get custom configuration": {
			modify:     enabled,
			funcs:      interceptor.Funcs{Get: failGet[*corev1.Secret]()},
			wantErr:    errAPI,
			wantErrMsg: "get user configuration",
		},
		"list data volume claims": {
			modify: func(cr *api.PerconaXtraDBCluster) {
				enabled(cr)
				cr.Spec.PXC.VolumeSpec = &api.VolumeSpec{PersistentVolumeClaim: &corev1.PersistentVolumeClaimSpec{}}
			},
			funcs:      interceptor.Funcs{List: failList[*corev1.PersistentVolumeClaimList]()},
			wantErr:    errAPI,
			wantErrMsg: "get data volume capacity",
		},
		"fallback autotune cannot read the cr configuration": {
			modify: func(cr *api.PerconaXtraDBCluster) {
				enabled(cr)
				cr.Spec.PXC.AutoConfig.Version = "8.0.32"
				cr.Spec.PXC.Configuration = "[mysqld"
			},
			objs: []client.Object{&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "cluster1-pxc", Namespace: "pxc"},
				Data:       map[string][]byte{"my.cnf": []byte("[mysqld]\nmax_connections=10")},
			}},
			wantErrMsg: "autotune",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cr := newMySQLConfigCR()
			tc.modify(cr)
			r := newConfigReconcilerWithFuncs(t, tc.funcs, append([]client.Object{cr}, tc.objs...)...)

			got, err := r.autoConfigParams(t.Context(), cr)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
			}
			require.ErrorContains(t, err, tc.wantErrMsg)
			assert.Nil(t, got)
		})
	}
}

func TestGetConfigHashComponentConfigError(t *testing.T) {
	cr := newMySQLConfigCR()
	cr.Spec.CRVersion = "1.20.0"
	r := newConfigReconcilerWithFuncs(t, interceptor.Funcs{Get: failGet[*corev1.Secret]()}, cr)

	got, err := r.getConfigHash(t.Context(), cr, statefulset.NewNode(cr))
	require.ErrorIs(t, err, errAPI)
	assert.ErrorContains(t, err, "failed to get component config hash")
	assert.Empty(t, got)
}

func TestSyncMySQLConfig(t *testing.T) {
	desired := config.MySQLdConfig{"max_connections": "200"}
	stale := config.MySQLdConfig{"max_connections": "100"}

	tests := map[string]struct {
		cr              func() *api.PerconaXtraDBCluster
		sts             func(cr *api.PerconaXtraDBCluster) *appsv1.StatefulSet
		applied         config.MySQLdConfig
		podsReady       bool
		db              *fakeGlobalVariables
		templateChanged bool
		wantApplied     config.MySQLdConfig
		wantRestart     bool
		wantSet         map[string]string
		wantErrMsg      string
	}{
		"older cr version keeps restarting through the config hash": {
			cr: func() *api.PerconaXtraDBCluster {
				cr := newMySQLConfigCR()
				cr.Spec.CRVersion = "1.20.0"
				return cr
			},
			sts: newMySQLConfigSts,
		},
		"paused": {
			cr: func() *api.PerconaXtraDBCluster {
				cr := newMySQLConfigCR()
				cr.Spec.Pause = true
				return cr
			},
			sts: newMySQLConfigSts,
		},
		"pvc resize in progress": {
			cr: func() *api.PerconaXtraDBCluster {
				cr := newMySQLConfigCR()
				cr.Annotations = map[string]string{api.AnnotationPVCResizeInProgress: "2026-12-01T00:00:00Z"}
				return cr
			},
			sts:         newMySQLConfigSts,
			applied:     stale,
			podsReady:   true,
			db:          &fakeGlobalVariables{},
			wantApplied: stale,
		},
		"no statefulset yet": {
			cr: newMySQLConfigCR,
		},
		"first pass records the configuration pods start with": {
			cr:          newMySQLConfigCR,
			sts:         newMySQLConfigSts,
			wantApplied: desired,
		},
		"nothing changed": {
			cr:          newMySQLConfigCR,
			sts:         newMySQLConfigSts,
			applied:     desired,
			podsReady:   true,
			db:          &fakeGlobalVariables{},
			wantApplied: desired,
		},
		"removed option restarts": {
			cr:          newMySQLConfigCR,
			sts:         newMySQLConfigSts,
			applied:     config.MySQLdConfig{"max_connections": "200", "sync_binlog": "1"},
			wantApplied: desired,
			wantRestart: true,
		},
		"removed option restarts with the pod template change": {
			cr:              newMySQLConfigCR,
			sts:             newMySQLConfigSts,
			applied:         config.MySQLdConfig{"max_connections": "200", "sync_binlog": "1"},
			templateChanged: true,
			wantApplied:     desired,
		},
		"changed option restarts with the pod template change": {
			cr:              newMySQLConfigCR,
			sts:             newMySQLConfigSts,
			applied:         stale,
			podsReady:       true,
			db:              &fakeGlobalVariables{},
			templateChanged: true,
			wantApplied:     desired,
		},
		"first pass on an upgraded cluster restarts with the pod template change": {
			cr: newMySQLConfigCR,
			sts: func(cr *api.PerconaXtraDBCluster) *appsv1.StatefulSet {
				sts := newMySQLConfigSts(cr)
				sts.Spec.Template.Annotations = map[string]string{configHashAnnotation: "stale"}
				return sts
			},
			templateChanged: true,
			wantApplied:     desired,
		},
		"nothing changed with a pod template change": {
			cr:              newMySQLConfigCR,
			sts:             newMySQLConfigSts,
			applied:         desired,
			templateChanged: true,
			wantApplied:     desired,
		},
		"first pass on an upgraded cluster that runs the configuration": {
			cr: newMySQLConfigCR,
			sts: func(cr *api.PerconaXtraDBCluster) *appsv1.StatefulSet {
				sts := newMySQLConfigSts(cr)
				sts.Spec.Template.Annotations = map[string]string{configHashAnnotation: fmt.Sprintf("%x", md5.Sum(nil))}
				return sts
			},
			wantApplied: desired,
		},
		"first pass on an upgraded cluster with a changed configuration restarts": {
			cr: newMySQLConfigCR,
			sts: func(cr *api.PerconaXtraDBCluster) *appsv1.StatefulSet {
				sts := newMySQLConfigSts(cr)
				sts.Spec.Template.Annotations = map[string]string{configHashAnnotation: "stale"}
				return sts
			},
			podsReady:   true,
			db:          &fakeGlobalVariables{},
			wantApplied: desired,
			wantRestart: true,
		},
		"restart again after returning to an earlier configuration": {
			cr: newMySQLConfigCR,
			sts: func(cr *api.PerconaXtraDBCluster) *appsv1.StatefulSet {
				sts := newMySQLConfigSts(cr)
				sts.Spec.Template.Annotations = map[string]string{mysqlConfigRestartAnnotation: "2026-12-01T00:00:00Z"}
				return sts
			},
			applied:     config.MySQLdConfig{"max_connections": "200", "sort_buffer_size": "262144"},
			wantApplied: desired,
			wantRestart: true,
		},
		"changed option is applied live": {
			cr:          newMySQLConfigCR,
			sts:         newMySQLConfigSts,
			applied:     stale,
			podsReady:   true,
			db:          &fakeGlobalVariables{},
			wantApplied: desired,
			wantSet:     map[string]string{"max_connections": "200"},
		},
		"pending option is set again": {
			cr:          newMySQLConfigCR,
			sts:         newMySQLConfigSts,
			applied:     config.MySQLdConfig{"max_connections": pendingMySQLConfigValue},
			podsReady:   true,
			db:          &fakeGlobalVariables{},
			wantApplied: desired,
			wantSet:     map[string]string{"max_connections": "200"},
		},
		"changed option that needs a restart": {
			cr:        newMySQLConfigCR,
			sts:       newMySQLConfigSts,
			applied:   stale,
			podsReady: true,
			db: &fakeGlobalVariables{
				setErrs: map[string]error{"max_connections": queries.ErrReadOnlyVariable},
				current: map[string]string{"max_connections": "100"},
			},
			wantApplied: desired,
			wantRestart: true,
		},
		"changed option waits for the rollout": {
			cr: newMySQLConfigCR,
			sts: func(cr *api.PerconaXtraDBCluster) *appsv1.StatefulSet {
				sts := newMySQLConfigSts(cr)
				sts.Status.UpdatedReplicas = 1
				return sts
			},
			applied:     stale,
			podsReady:   true,
			db:          &fakeGlobalVariables{},
			wantApplied: stale,
		},
		"changed option waits for ready pods": {
			cr:          newMySQLConfigCR,
			sts:         newMySQLConfigSts,
			applied:     stale,
			db:          &fakeGlobalVariables{},
			wantApplied: stale,
		},
		"changed option waits for a ready cluster": {
			cr: func() *api.PerconaXtraDBCluster {
				cr := newMySQLConfigCR()
				cr.Status.PXC.Status = api.AppStateInit
				return cr
			},
			sts:         newMySQLConfigSts,
			applied:     stale,
			podsReady:   true,
			db:          &fakeGlobalVariables{},
			wantApplied: stale,
		},
		"statefulset being deleted": {
			cr: newMySQLConfigCR,
			sts: func(cr *api.PerconaXtraDBCluster) *appsv1.StatefulSet {
				sts := newMySQLConfigSts(cr)
				sts.DeletionTimestamp = new(metav1.Now())
				sts.Finalizers = []string{"percona.com/test"}
				return sts
			},
			applied:     stale,
			podsReady:   true,
			db:          &fakeGlobalVariables{},
			wantApplied: stale,
		},
		"changed option waits while pods are added or removed": {
			cr: func() *api.PerconaXtraDBCluster {
				cr := newMySQLConfigCR()
				cr.Spec.PXC.Size = 5
				return cr
			},
			sts:         newMySQLConfigSts,
			applied:     stale,
			podsReady:   true,
			db:          &fakeGlobalVariables{},
			wantApplied: stale,
		},
		"failed apply marks the options pending": {
			cr:        newMySQLConfigCR,
			sts:       newMySQLConfigSts,
			applied:   stale,
			podsReady: true,
			db: &fakeGlobalVariables{
				setErrs: map[string]error{"max_connections": errors.New("incorrect argument type")},
			},
			wantApplied: config.MySQLdConfig{"max_connections": pendingMySQLConfigValue},
			wantErrMsg:  "set global variables",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cr := tc.cr()
			objs := []client.Object{cr}
			if tc.sts != nil {
				objs = append(objs, tc.sts(cr))
			}
			if tc.applied != nil {
				objs = append(objs, appliedRecordOf(t, cr, tc.applied))
			}
			objs = append(objs, newReadyPXCPods(cr, tc.podsReady)...)
			r := newConfigReconciler(t, objs...)

			var db globalVariables = &fakeGlobalVariables{}
			if tc.db != nil {
				db = tc.db
			}

			err := r.syncMySQLConfig(t.Context(), cr, connectTo(db, nil), tc.templateChanged)
			if tc.wantErrMsg != "" {
				require.ErrorContains(t, err, tc.wantErrMsg)
			} else {
				require.NoError(t, err)
			}

			assert.Equal(t, tc.wantApplied, readAppliedRecord(t, r, cr))

			if tc.sts == nil {
				return
			}

			sts := new(appsv1.StatefulSet)
			require.NoError(t, r.client.Get(t.Context(), client.ObjectKeyFromObject(tc.sts(cr)), sts))
			before := tc.sts(cr).Spec.Template.Annotations[mysqlConfigRestartAnnotation]
			after := sts.Spec.Template.Annotations[mysqlConfigRestartAnnotation]
			assert.Equal(t, tc.wantRestart, after != before, "restart annotation %q -> %q", before, after)

			if tc.db != nil {
				assert.Equal(t, tc.wantSet, tc.db.set)
			}
		})
	}
}

func TestUserMySQLConfig(t *testing.T) {
	cr := newMySQLConfigCR()
	ownerRef := metav1.OwnerReference{
		APIVersion: api.SchemeGroupVersion.String(), Kind: "PerconaXtraDBCluster",
		Name: cr.Name, UID: cr.UID, Controller: new(true),
	}

	tests := map[string]struct {
		configuration string
		objs          []client.Object
		want          []string
	}{
		"secret wins over everything": {
			configuration: "[mysqld]\nmax_connections=200",
			objs: []client.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "cluster1-pxc", Namespace: cr.Namespace},
					Data:       map[string][]byte{"b.cnf": []byte("b"), "a.cnf": []byte("a"), "README": []byte("x")},
				},
			},
			want: []string{"a", "b"},
		},
		"spec configuration": {
			configuration: "[mysqld]\nmax_connections=200",
			want:          []string{"[mysqld]\nmax_connections=200"},
		},
		"configmap the user created": {
			objs: []client.Object{
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{Name: "cluster1-pxc", Namespace: cr.Namespace},
					Data:       map[string]string{"init.cnf": "[mysqld]\nsync_binlog=1"},
				},
			},
			want: []string{"[mysqld]\nsync_binlog=1"},
		},
		"configmap left from a cleared configuration": {
			objs: []client.Object{
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{Name: "cluster1-pxc", Namespace: cr.Namespace, OwnerReferences: []metav1.OwnerReference{ownerRef}},
					Data:       map[string]string{"init.cnf": "[mysqld]\nsync_binlog=1"},
				},
			},
		},
		"none": {},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cr := cr.DeepCopy()
			cr.Spec.PXC.Configuration = tc.configuration
			r := newConfigReconciler(t, append([]client.Object{cr}, tc.objs...)...)

			got, err := r.userMySQLConfig(t.Context(), cr)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestAutoConfigParams(t *testing.T) {
	withResources := func(cpu, memory string, limits bool) func(cr *api.PerconaXtraDBCluster) {
		return func(cr *api.PerconaXtraDBCluster) {
			list := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourceMemory: resource.MustParse(memory)}
			if limits {
				cr.Spec.PXC.Resources.Limits = list
			} else {
				cr.Spec.PXC.Resources.Requests = list
			}
		}
	}
	enable := func(cr *api.PerconaXtraDBCluster) {
		cr.Spec.PXC.Configuration = ""
		cr.Spec.PXC.AutoConfig = api.AutoConfigSpec{Enabled: new(true), LoadType: api.AutoConfigLoadTypeSomeWrites, Version: "8.4.7"}
	}

	tests := map[string]struct {
		modify     []func(cr *api.PerconaXtraDBCluster)
		objs       []client.Object
		check      func(t *testing.T, got *autoConfigParams)
		wantErr    error
		wantErrMsg string
	}{
		"no memory limit": {
			modify: []func(cr *api.PerconaXtraDBCluster){withResources("1", "4Gi", false)},
			check: func(t *testing.T, got *autoConfigParams) {
				assert.Nil(t, got)
			},
		},
		"autotune": {
			modify: []func(cr *api.PerconaXtraDBCluster){withResources("1", "4Gi", true)},
			check: func(t *testing.T, got *autoConfigParams) {
				require.NotNil(t, got)
				assert.Contains(t, got.content, "innodb_buffer_pool_size")
				assert.NotContains(t, got.content, "wsrep_provider_options")
				assert.Empty(t, got.fallbackReason)
			},
		},
		"autotune with too little memory": {
			modify: []func(cr *api.PerconaXtraDBCluster){withResources("1", "1Mi", true), func(cr *api.PerconaXtraDBCluster) {
				cr.Spec.PXC.Configuration = ""
			}},
			wantErrMsg: "Not enough memory",
		},
		"autoconfig from requests": {
			modify: []func(cr *api.PerconaXtraDBCluster){withResources("2", "4Gi", false), enable},
			check: func(t *testing.T, got *autoConfigParams) {
				require.NotNil(t, got)
				assert.Contains(t, got.content, "wsrep_provider_options=")
				assert.Empty(t, got.fallbackReason)
			},
		},
		"user secret setting a calculated option falls back": {
			modify: []func(cr *api.PerconaXtraDBCluster){withResources("2", "4Gi", true), enable},
			objs: []client.Object{&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "cluster1-pxc", Namespace: "pxc"},
				Data:       map[string][]byte{"my.cnf": []byte("[mysqld]\nwsrep-provider-options=pc.weight=10")},
			}},
			check: func(t *testing.T, got *autoConfigParams) {
				require.NotNil(t, got)
				assert.Contains(t, got.content, "innodb_buffer_pool_size")
				assert.NotContains(t, got.content, "wsrep_provider_options=")
				assert.Contains(t, got.fallbackReason, "wsrep_provider_options")
			},
		},
		"user configuration in the cr setting a calculated option falls back": {
			modify: []func(cr *api.PerconaXtraDBCluster){withResources("2", "4Gi", true), enable, func(cr *api.PerconaXtraDBCluster) {
				cr.Spec.PXC.Configuration = "[mysqld]\nmax_connections=250\nloose-sync_binlog=0"
			}},
			check: func(t *testing.T, got *autoConfigParams) {
				require.NotNil(t, got)
				assert.NotContains(t, got.content, "wsrep_provider_options=")
				assert.Contains(t, got.fallbackReason, "max_connections, sync_binlog")
			},
		},
		"versioned mysqld group setting a calculated option falls back": {
			modify: []func(cr *api.PerconaXtraDBCluster){withResources("2", "4Gi", true), enable, func(cr *api.PerconaXtraDBCluster) {
				cr.Spec.PXC.Configuration = "[mysqld-8.4]\ninnodb_buffer_pool_size=128M"
			}},
			check: func(t *testing.T, got *autoConfigParams) {
				require.NotNil(t, got)
				assert.NotContains(t, got.content, "wsrep_provider_options=")
				assert.Contains(t, got.fallbackReason, "innodb_buffer_pool_size")
			},
		},
		"user configuration with other options keeps the calculation": {
			modify: []func(cr *api.PerconaXtraDBCluster){withResources("2", "4Gi", true), enable, func(cr *api.PerconaXtraDBCluster) {
				cr.Spec.PXC.Configuration = "[mysqld]\nlog_error_verbosity=3\n[sst]\nsst-idle-timeout=0"
			}},
			check: func(t *testing.T, got *autoConfigParams) {
				require.NotNil(t, got)
				assert.Contains(t, got.content, "wsrep_provider_options=")
				assert.NotContains(t, got.content, "log_error_verbosity")
				assert.Empty(t, got.fallbackReason)
			},
		},
		"user configuration does not skip the version check": {
			modify: []func(cr *api.PerconaXtraDBCluster){withResources("2", "4Gi", true), enable, func(cr *api.PerconaXtraDBCluster) {
				cr.Spec.PXC.Configuration = "[mysqld]\nmax_connections=250"
				cr.Status.PXC.Version = "8.0.46-37.1"
			}},
			wantErr: config.ErrVersionMismatch,
		},
		"user configuration overriding the redo log falls back before the storage check": {
			modify: []func(cr *api.PerconaXtraDBCluster){withResources("2", "4Gi", true), enable, func(cr *api.PerconaXtraDBCluster) {
				cr.Spec.PXC.Configuration = "[mysqld]\ninnodb_redo_log_capacity=104857600"
				cr.Spec.PXC.VolumeSpec = &api.VolumeSpec{PersistentVolumeClaim: &corev1.PersistentVolumeClaimSpec{
					Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("2Gi")}},
				}}
			}},
			check: func(t *testing.T, got *autoConfigParams) {
				require.NotNil(t, got)
				assert.Contains(t, got.fallbackReason, "innodb_redo_log_capacity")
			},
		},
		"secret without cnf files is not a user configuration": {
			modify: []func(cr *api.PerconaXtraDBCluster){withResources("2", "4Gi", true), enable},
			objs: []client.Object{&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "cluster1-pxc", Namespace: "pxc"},
				Data:       map[string][]byte{"README": []byte("x")},
			}},
			check: func(t *testing.T, got *autoConfigParams) {
				require.NotNil(t, got)
				assert.Contains(t, got.content, "wsrep_provider_options=")
				assert.Empty(t, got.fallbackReason)
			},
		},
		"user configuration without memory fails the calculation": {
			modify: []func(cr *api.PerconaXtraDBCluster){enable, func(cr *api.PerconaXtraDBCluster) {
				cr.Spec.PXC.Configuration = "[mysqld]\nlog_error_verbosity=3"
				cr.Spec.PXC.Resources.Limits = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")}
			}},
			wantErrMsg: "memory is required for autoconfig",
		},
		"autoconfig falls back to autotune": {
			modify: []func(cr *api.PerconaXtraDBCluster){withResources("2", "4Gi", true), enable, func(cr *api.PerconaXtraDBCluster) {
				cr.Spec.PXC.AutoConfig.Version = "8.0.32"
			}},
			check: func(t *testing.T, got *autoConfigParams) {
				require.NotNil(t, got)
				assert.Contains(t, got.content, "innodb_buffer_pool_size")
				assert.NotContains(t, got.content, "wsrep_provider_options")
				assert.Contains(t, got.fallbackReason, "out of the autoconfig supported range")
			},
		},
		"autoconfig without a version falls back to autotune": {
			modify: []func(cr *api.PerconaXtraDBCluster){withResources("2", "4Gi", true), enable, func(cr *api.PerconaXtraDBCluster) {
				cr.Spec.PXC.AutoConfig.Version = ""
			}},
			check: func(t *testing.T, got *autoConfigParams) {
				require.NotNil(t, got)
				assert.Contains(t, got.content, "innodb_buffer_pool_size")
				assert.NotContains(t, got.content, "wsrep_provider_options")
				assert.Contains(t, got.fallbackReason, "parse mysql version")
			},
		},
		"autoconfig version not matching the running server": {
			modify: []func(cr *api.PerconaXtraDBCluster){withResources("2", "4Gi", true), enable, func(cr *api.PerconaXtraDBCluster) {
				cr.Status.PXC.Version = "8.0.46-37.1"
			}},
			wantErr: config.ErrVersionMismatch,
		},
		"autoconfig ignores the image version": {
			modify: []func(cr *api.PerconaXtraDBCluster){withResources("2", "4Gi", true), enable, func(cr *api.PerconaXtraDBCluster) {
				cr.Spec.PXC.Image = "percona/percona-xtradb-cluster:8.0.32-24.2"
				cr.Status.PXC.Version = "8.4.11-12.1"
			}},
			check: func(t *testing.T, got *autoConfigParams) {
				require.NotNil(t, got)
				assert.Contains(t, got.content, "wsrep_provider_options=")
				assert.Empty(t, got.fallbackReason)
			},
		},
		"autoconfig without memory has nothing to fall back to": {
			modify: []func(cr *api.PerconaXtraDBCluster){enable, func(cr *api.PerconaXtraDBCluster) {
				cr.Spec.PXC.Resources.Limits = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")}
			}},
			wantErrMsg: "memory is required for autoconfig",
		},
		"autoconfig with a volume too small": {
			modify: []func(cr *api.PerconaXtraDBCluster){withResources("2", "4Gi", true), enable, func(cr *api.PerconaXtraDBCluster) {
				cr.Spec.PXC.VolumeSpec = &api.VolumeSpec{PersistentVolumeClaim: &corev1.PersistentVolumeClaimSpec{
					Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("2Gi")}},
				}}
			}},
			wantErr: config.ErrInsufficientStorage,
		},
		"autoconfig needs a live config cr version": {
			modify: []func(cr *api.PerconaXtraDBCluster){withResources("2", "4Gi", true), enable, func(cr *api.PerconaXtraDBCluster) {
				cr.Spec.CRVersion = "1.20.0"
			}},
			check: func(t *testing.T, got *autoConfigParams) {
				require.NotNil(t, got)
				assert.NotContains(t, got.content, "wsrep_provider_options")
				assert.Empty(t, got.fallbackReason)
			},
		},
		"malformed user configuration": {
			modify: []func(cr *api.PerconaXtraDBCluster){withResources("2", "4Gi", true), enable, func(cr *api.PerconaXtraDBCluster) {
				cr.Spec.PXC.Configuration = "[mysqld"
			}},
			wantErrMsg: "parse user configuration",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cr := newMySQLConfigCR()
			for _, m := range tc.modify {
				m(cr)
			}
			r := newConfigReconciler(t, append([]client.Object{cr}, tc.objs...)...)

			got, err := r.autoConfigParams(t.Context(), cr)
			switch {
			case tc.wantErr != nil:
				require.ErrorIs(t, err, tc.wantErr)
				assert.Nil(t, got)
				return
			case tc.wantErrMsg != "":
				require.ErrorContains(t, err, tc.wantErrMsg)
				assert.Nil(t, got)
				return
			}
			require.NoError(t, err)
			tc.check(t, got)
		})
	}
}

func TestConfigHashAnnotationKey(t *testing.T) {
	tests := map[string]struct {
		crVersion string
		sfs       func(cr *api.PerconaXtraDBCluster) api.StatefulApp
		want      string
	}{
		"pxc on a live config version": {
			crVersion: liveConfigVersion,
			sfs:       statefulset.NewNode,
			want:      logCollectorConfigHashAnnotation,
		},
		"pxc on an older version": {
			crVersion: "1.20.0",
			sfs:       statefulset.NewNode,
			want:      configHashAnnotation,
		},
		"haproxy on a live config version": {
			crVersion: liveConfigVersion,
			sfs:       statefulset.NewHAProxy,
			want:      configHashAnnotation,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cr := newMySQLConfigCR()
			cr.Spec.CRVersion = tc.crVersion
			assert.Equal(t, tc.want, configHashAnnotationKey(cr, tc.sfs(cr)))
		})
	}
}

func TestSetHashAnnotations(t *testing.T) {
	tests := map[string]struct {
		current map[string]string
		hashes  map[string]string
		want    map[string]string
	}{
		"crVersion bump keeps the old configuration hash": {
			current: map[string]string{configHashAnnotation: "old"},
			hashes:  map[string]string{logCollectorConfigHashAnnotation: "", sslHashAnnotation: "ssl"},
			want:    map[string]string{configHashAnnotation: "old", sslHashAnnotation: "ssl"},
		},
		"logcollector config added": {
			current: map[string]string{configHashAnnotation: "old"},
			hashes:  map[string]string{logCollectorConfigHashAnnotation: "lc"},
			want:    map[string]string{configHashAnnotation: "old", logCollectorConfigHashAnnotation: "lc"},
		},
		"logcollector config removed": {
			current: map[string]string{logCollectorConfigHashAnnotation: "lc"},
			hashes:  map[string]string{logCollectorConfigHashAnnotation: ""},
			want:    map[string]string{logCollectorConfigHashAnnotation: ""},
		},
		"empty configuration hash is still written": {
			current: map[string]string{configHashAnnotation: "old"},
			hashes:  map[string]string{configHashAnnotation: ""},
			want:    map[string]string{configHashAnnotation: ""},
		},
		"other empty hashes are skipped": {
			current: map[string]string{},
			hashes:  map[string]string{sslHashAnnotation: "", vaultConfigHashAnnotation: "vault"},
			want:    map[string]string{vaultConfigHashAnnotation: "vault"},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			setHashAnnotations(tc.current, tc.hashes)
			assert.Equal(t, tc.want, tc.current)
		})
	}
}

func TestPodTemplateChanged(t *testing.T) {
	withVolume := func(cr *api.PerconaXtraDBCluster) *appsv1.StatefulSet {
		sts := newMySQLConfigSts(cr)
		sts.Spec.Template.Spec.Volumes = []corev1.Volume{{Name: "config"}}
		return sts
	}
	scaled := func(cr *api.PerconaXtraDBCluster) *appsv1.StatefulSet {
		sts := newMySQLConfigSts(cr)
		sts.Spec.Replicas = new(int32(5))
		sts.Labels = map[string]string{"new": "label"}
		return sts
	}

	tests := map[string]struct {
		res   controllerutil.OperationResult
		after func(cr *api.PerconaXtraDBCluster) *appsv1.StatefulSet
		want  bool
	}{
		"template updated": {
			res:   controllerutil.OperationResultUpdated,
			after: withVolume,
			want:  true,
		},
		"replicas and metadata updated": {
			res:   controllerutil.OperationResultUpdated,
			after: scaled,
		},
		"created": {
			res:   controllerutil.OperationResultCreated,
			after: withVolume,
		},
		"unchanged": {
			res:   controllerutil.OperationResultNone,
			after: withVolume,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cr := newMySQLConfigCR()
			assert.Equal(t, tc.want, podTemplateChanged(tc.res, newMySQLConfigSts(cr), tc.after(cr)))
		})
	}
}

func TestCreateOrUpdateResult(t *testing.T) {
	cr := newMySQLConfigCR()
	r := newConfigReconciler(t, cr)

	res, err := r.createOrUpdate(t.Context(), newMySQLConfigSts(cr))
	require.NoError(t, err)
	assert.Equal(t, controllerutil.OperationResultCreated, res)

	res, err = r.createOrUpdate(t.Context(), newMySQLConfigSts(cr))
	require.NoError(t, err)
	assert.Equal(t, controllerutil.OperationResultNone, res)

	sts := newMySQLConfigSts(cr)
	sts.Spec.Template.Spec.Volumes = []corev1.Volume{{Name: "config"}}
	res, err = r.createOrUpdate(t.Context(), sts)
	require.NoError(t, err)
	assert.Equal(t, controllerutil.OperationResultUpdated, res)

	_, err = newConfigReconcilerWithFuncs(t, interceptor.Funcs{Update: failUpdate[*appsv1.StatefulSet]()}, cr, newMySQLConfigSts(cr)).createOrUpdate(t.Context(), sts)
	require.ErrorIs(t, err, errAPI)
}

func TestGetConfigHashExcludesLiveConfig(t *testing.T) {
	userConfig := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster1-pxc", Namespace: "pxc"},
		Data:       map[string]string{"init.cnf": "[mysqld]\nmax_connections=200"},
	}

	tests := map[string]struct {
		crVersion string
		app       func(cr *api.PerconaXtraDBCluster) api.StatefulApp
		wantEmpty bool
	}{
		"pxc on a live config version": {
			crVersion: liveConfigVersion,
			app:       func(cr *api.PerconaXtraDBCluster) api.StatefulApp { return statefulset.NewNode(cr) },
			wantEmpty: true,
		},
		"pxc on an older version": {
			crVersion: "1.20.0",
			app:       func(cr *api.PerconaXtraDBCluster) api.StatefulApp { return statefulset.NewNode(cr) },
		},
		"haproxy keeps its config hash": {
			crVersion: liveConfigVersion,
			app:       func(cr *api.PerconaXtraDBCluster) api.StatefulApp { return statefulset.NewHAProxy(cr) },
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cr := newMySQLConfigCR()
			cr.Spec.CRVersion = tc.crVersion
			r := newConfigReconciler(t, cr, userConfig)

			got, err := r.getConfigHash(t.Context(), cr, tc.app(cr))
			require.NoError(t, err)
			assert.Equal(t, tc.wantEmpty, got == "")
		})
	}
}

func TestGetConfigHashTracksLogCollectorOnLiveConfig(t *testing.T) {
	configMap := func(name, data string) *corev1.ConfigMap {
		return &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "pxc"},
			Data:       map[string]string{"conf": data},
		}
	}
	withLogCollector := func(cr *api.PerconaXtraDBCluster) {
		cr.Spec.LogCollector = &api.LogCollectorSpec{
			Configuration: "[OUTPUT]",
			LogRotate: &api.LogRotateSpec{
				Configuration: "rotate 7",
				ExtraConfig:   corev1.LocalObjectReference{Name: "extra-logrotate"},
			},
		}
	}
	objects := func() map[string]*corev1.ConfigMap {
		return map[string]*corev1.ConfigMap{
			"cluster1-pxc":          configMap("cluster1-pxc", "[mysqld]\nmax_connections=200"),
			"cluster1-logcollector": configMap("cluster1-logcollector", "[OUTPUT]"),
			"cluster1-logrotate":    configMap("cluster1-logrotate", "rotate 7"),
			"extra-logrotate":       configMap("extra-logrotate", "compress"),
		}
	}

	tests := map[string]struct {
		change      func(cms map[string]*corev1.ConfigMap)
		wantChanged bool
	}{
		"pxc configuration changed": {
			change: func(cms map[string]*corev1.ConfigMap) {
				cms["cluster1-pxc"].Data["conf"] = "[mysqld]\nmax_connections=300"
			},
		},
		"logcollector configuration changed": {
			change: func(cms map[string]*corev1.ConfigMap) {
				cms["cluster1-logcollector"].Data["conf"] = "[INPUT]"
			},
			wantChanged: true,
		},
		"logrotate configuration changed": {
			change: func(cms map[string]*corev1.ConfigMap) {
				cms["cluster1-logrotate"].Data["conf"] = "rotate 14"
			},
			wantChanged: true,
		},
		"logrotate extra configuration changed": {
			change: func(cms map[string]*corev1.ConfigMap) {
				cms["extra-logrotate"].Data["conf"] = "nocompress"
			},
			wantChanged: true,
		},
	}

	hash := func(t *testing.T, cms map[string]*corev1.ConfigMap) string {
		t.Helper()
		cr := newMySQLConfigCR()
		withLogCollector(cr)
		objs := []client.Object{cr}
		for _, cm := range cms {
			objs = append(objs, cm)
		}
		r := newConfigReconciler(t, objs...)

		got, err := r.getConfigHash(t.Context(), cr, statefulset.NewNode(cr))
		require.NoError(t, err)
		return got
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cms := objects()
			before := hash(t, cms)
			require.NotEmpty(t, before)

			tc.change(cms)
			after := hash(t, cms)

			assert.Equal(t, tc.wantChanged, before != after)
		})
	}
}

func TestGetConfigHashMissingLogCollectorConfigMap(t *testing.T) {
	cr := newMySQLConfigCR()
	cr.Spec.LogCollector = &api.LogCollectorSpec{Configuration: "[OUTPUT]"}
	r := newConfigReconciler(t, cr)

	got, err := r.getConfigHash(t.Context(), cr, statefulset.NewNode(cr))
	require.ErrorContains(t, err, "failed to get logcollector config hash")
	assert.Empty(t, got)
}

func TestReconcileAutotuneConfigMap(t *testing.T) {
	resources := corev1.ResourceRequirements{Limits: corev1.ResourceList{
		corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourceMemory: resource.MustParse("4Gi"),
	}}
	enabled := func(version string) func(cr *api.PerconaXtraDBCluster) {
		return func(cr *api.PerconaXtraDBCluster) {
			cr.Spec.PXC.Resources = resources
			cr.Spec.PXC.Configuration = ""
			cr.Spec.PXC.AutoConfig = api.AutoConfigSpec{Enabled: new(true), LoadType: api.AutoConfigLoadTypeSomeWrites, Version: version}
		}
	}

	tests := map[string]struct {
		modify      func(cr *api.PerconaXtraDBCluster)
		existing    bool
		wantContent string
		wantDeleted bool
		wantEvent   string
	}{
		"calculated": {
			modify:      enabled("8.4.7"),
			wantContent: "wsrep_provider_options=",
		},
		"fallback is reported": {
			modify:      enabled("8.0.32"),
			wantContent: "innodb_buffer_pool_size",
			wantEvent:   naming.EventAutoConfigFallback,
		},
		"insufficient storage keeps the configmap": {
			modify: func(cr *api.PerconaXtraDBCluster) {
				enabled("8.4.7")(cr)
				cr.Spec.PXC.VolumeSpec = &api.VolumeSpec{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: new(resource.MustParse("1Gi"))}}
			},
			existing:    true,
			wantContent: "max_connections=1",
			wantEvent:   naming.EventAutoConfigInsufficientStorage,
		},
		"version mismatch keeps the configmap": {
			modify: func(cr *api.PerconaXtraDBCluster) {
				enabled("8.4.7")(cr)
				cr.Status.PXC.Version = "8.0.46-37.1"
			},
			existing:    true,
			wantContent: "max_connections=1",
			wantEvent:   naming.EventAutoConfigVersionMismatch,
		},
		"nothing to tune deletes the owned configmap": {
			modify:      func(cr *api.PerconaXtraDBCluster) {},
			existing:    true,
			wantDeleted: true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cr := newMySQLConfigCR()
			cr.UID = "cr-uid"
			tc.modify(cr)

			name := config.AutoTuneConfigMapName(cr.Name, naming.ComponentPXC)
			objs := []client.Object{cr}
			if tc.existing {
				cm := config.NewAutoConfigMap(cr, name, "\nmax_connections=1")
				cm.OwnerReferences = []metav1.OwnerReference{{
					APIVersion: api.SchemeGroupVersion.String(), Kind: "PerconaXtraDBCluster",
					Name: cr.Name, UID: cr.UID, Controller: new(true),
				}}
				objs = append(objs, cm)
			}
			r := newConfigReconciler(t, objs...)
			recorder := record.NewFakeRecorder(10)
			r.recorder = recorder

			_, err := r.reconcileAutotuneConfigMap(t.Context(), cr)
			require.NoError(t, err)

			if tc.wantEvent != "" {
				require.Len(t, recorder.Events, 1)
				assert.Contains(t, <-recorder.Events, tc.wantEvent)
			} else {
				assert.Empty(t, recorder.Events)
			}

			cm := new(corev1.ConfigMap)
			err = r.client.Get(t.Context(), client.ObjectKey{Namespace: cr.Namespace, Name: name}, cm)
			if tc.wantContent == "" {
				assert.True(t, client.IgnoreNotFound(err) == nil && err != nil, "configmap should not exist")
				return
			}
			require.NoError(t, err)
			assert.Contains(t, cm.Data[config.AutoConfigKey], tc.wantContent)
			assert.True(t, metav1.IsControlledBy(cm, cr))
		})
	}
}

func TestKeepMySQLConfigRestart(t *testing.T) {
	cr := newMySQLConfigCR()
	sts := newMySQLConfigSts(cr)
	staleTemplate := sts.Spec.Template.DeepCopy()
	r := newConfigReconciler(t, sts)

	annotations := map[string]string{}
	r.keepMySQLConfigRestart(cr, annotations)
	assert.NotContains(t, annotations, mysqlConfigRestartAnnotation, "nothing restarted yet")

	require.NoError(t, r.recordMySQLConfig(t.Context(), cr, sts, config.MySQLdConfig{"max_connections": "200"}, true))
	patched := sts.Spec.Template.Annotations[mysqlConfigRestartAnnotation]
	require.NotEmpty(t, patched)

	annotations = maps.Clone(staleTemplate.Annotations)
	if annotations == nil {
		annotations = map[string]string{}
	}
	r.keepMySQLConfigRestart(cr, annotations)
	assert.Equal(t, patched, annotations[mysqlConfigRestartAnnotation], "a template built from the stale cache keeps the restart")
}
