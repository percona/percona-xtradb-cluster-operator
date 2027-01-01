package pxc

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/percona/percona-xtradb-cluster-operator/pkg/apis"
	api "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/version"
)

func newConfigMapsCR() *api.PerconaXtraDBCluster {
	return &api.PerconaXtraDBCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster1", Namespace: "pxc", UID: "cluster1-uid"},
		Spec: api.PerconaXtraDBClusterSpec{
			CRVersion:    version.Version(),
			PXC:          &api.PXCSpec{PodSpec: &api.PodSpec{}},
			HAProxy:      &api.HAProxySpec{PodSpec: api.PodSpec{Enabled: true}},
			ProxySQL:     &api.ProxySQLSpec{},
			LogCollector: &api.LogCollectorSpec{},
		},
	}
}

func newConfigMapsReconciler(t *testing.T, funcs interceptor.Funcs, objs ...client.Object) *ReconcilePerconaXtraDBCluster {
	t.Helper()

	s := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(s))
	require.NoError(t, apis.AddToScheme(s))

	return &ReconcilePerconaXtraDBCluster{
		client: fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).WithInterceptorFuncs(funcs).Build(),
		scheme: s,
	}
}

func newTestConfigMap(name string, data map[string]string, owner *api.PerconaXtraDBCluster) *corev1.ConfigMap {
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "pxc"},
		Data:       data,
	}
	if owner != nil {
		cm.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(owner, api.SchemeGroupVersion.WithKind("PerconaXtraDBCluster"))}
	}
	return cm
}

func listConfigMaps(t *testing.T, cl client.Client) map[string]corev1.ConfigMap {
	t.Helper()

	list := new(corev1.ConfigMapList)
	require.NoError(t, cl.List(t.Context(), list, client.InNamespace("pxc")))

	cms := make(map[string]corev1.ConfigMap, len(list.Items))
	for _, cm := range list.Items {
		cms[cm.Name] = cm
	}
	return cms
}

func failFor(name string, err error) interceptor.Funcs {
	return interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if obj.GetName() == name {
				return err
			}
			return c.Create(ctx, obj, opts...)
		},
	}
}

func TestReconcileConfigMaps(t *testing.T) {
	configureAll := func(cr *api.PerconaXtraDBCluster) {
		cr.Spec.PXC.Resources.Limits = corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")}
		cr.Spec.PXC.Configuration = "[mysqld]\nmax_allowed_packet=64M"
		cr.Spec.PXC.HookScript = "echo pxc"
		cr.Spec.ProxySQL.Enabled = true
		cr.Spec.ProxySQL.Configuration = "datadir=/var/lib/proxysql"
		cr.Spec.ProxySQL.HookScript = "echo proxysql"
		cr.Spec.HAProxy.Configuration = "global\n  maxconn 2048"
		cr.Spec.HAProxy.HookScript = "echo haproxy"
		cr.Spec.LogCollector.Configuration = "[OUTPUT]"
		cr.Spec.LogCollector.HookScript = "echo logcollector"
		cr.Spec.LogCollector.LogRotate = &api.LogRotateSpec{Configuration: "rotate 7"}
	}
	allNames := []string{
		"auto-cluster1-pxc", "cluster1-pxc", "cluster1-proxysql", "cluster1-haproxy",
		"cluster1-logcollector", "cluster1-logrotate", "cluster1-pxc-hookscript",
		"cluster1-proxysql-hookscript", "cluster1-haproxy-hookscript", "cluster1-logcollector-hookscript",
	}

	tests := map[string]struct {
		modify     func(cr *api.PerconaXtraDBCluster)
		existing   func(cr *api.PerconaXtraDBCluster) []client.Object
		funcs      interceptor.Funcs
		want       controllerutil.OperationResult
		wantData   map[string]map[string]string
		wantKept   []string
		wantErrMsg string
	}{
		"nothing configured": {
			want:     controllerutil.OperationResultNone,
			wantData: map[string]map[string]string{},
		},
		"every component configured": {
			modify: configureAll,
			want:   controllerutil.OperationResultCreated,
			wantData: map[string]map[string]string{
				"cluster1-pxc":                     {"init.cnf": "[mysqld]\nmax_allowed_packet=64M"},
				"cluster1-proxysql":                {"proxysql.cnf": "datadir=/var/lib/proxysql"},
				"cluster1-haproxy":                 {"haproxy-global.cfg": "global\n  maxconn 2048"},
				"cluster1-logcollector":            {"fluentbit_custom.conf": "[OUTPUT]"},
				"cluster1-logrotate":               {"logrotate-mysql.conf": "rotate 7"},
				"cluster1-pxc-hookscript":          {"hook.sh": "echo pxc"},
				"cluster1-proxysql-hookscript":     {"hook.sh": "echo proxysql"},
				"cluster1-haproxy-hookscript":      {"hook.sh": "echo haproxy"},
				"cluster1-logcollector-hookscript": {"hook.sh": "echo logcollector"},
			},
		},
		"a changed autotune configuration is not masked by unchanged components": {
			modify: func(cr *api.PerconaXtraDBCluster) {
				cr.Spec.PXC.Resources.Limits = corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")}
			},
			want:     controllerutil.OperationResultCreated,
			wantData: map[string]map[string]string{},
		},
		"a single changed configuration is reported": {
			modify: func(cr *api.PerconaXtraDBCluster) {
				cr.Spec.ProxySQL.Enabled = true
				cr.Spec.ProxySQL.Configuration = "datadir=/var/lib/proxysql"
			},
			want: controllerutil.OperationResultCreated,
			wantData: map[string]map[string]string{
				"cluster1-proxysql": {"proxysql.cnf": "datadir=/var/lib/proxysql"},
			},
		},
		"disabled proxies ignore their configuration": {
			modify: func(cr *api.PerconaXtraDBCluster) {
				cr.Spec.ProxySQL.Configuration = "datadir=/var/lib/proxysql"
				cr.Spec.HAProxy.Enabled = false
				cr.Spec.HAProxy.Configuration = "global\n  maxconn 2048"
			},
			want:     controllerutil.OperationResultNone,
			wantData: map[string]map[string]string{},
		},
		"logrotate without configuration": {
			modify: func(cr *api.PerconaXtraDBCluster) {
				cr.Spec.LogCollector.LogRotate = &api.LogRotateSpec{}
			},
			want:     controllerutil.OperationResultNone,
			wantData: map[string]map[string]string{},
		},
		"changed configuration updates the configmap": {
			modify: func(cr *api.PerconaXtraDBCluster) {
				cr.Spec.PXC.Configuration = "[mysqld]\nmax_allowed_packet=128M"
			},
			existing: func(cr *api.PerconaXtraDBCluster) []client.Object {
				return []client.Object{newTestConfigMap("cluster1-pxc", map[string]string{"init.cnf": "[mysqld]\nmax_allowed_packet=64M"}, cr)}
			},
			want: controllerutil.OperationResultUpdated,
			wantData: map[string]map[string]string{
				"cluster1-pxc": {"init.cnf": "[mysqld]\nmax_allowed_packet=128M"},
			},
		},
		"removed configuration deletes the owned configmaps": {
			existing: func(cr *api.PerconaXtraDBCluster) []client.Object {
				var objs []client.Object
				for _, name := range allNames {
					objs = append(objs, newTestConfigMap(name, map[string]string{"x": "y"}, cr))
				}
				return objs
			},
			want:     controllerutil.OperationResultNone,
			wantData: map[string]map[string]string{},
		},
		"configmaps not owned by the cluster are kept": {
			existing: func(cr *api.PerconaXtraDBCluster) []client.Object {
				var objs []client.Object
				for _, name := range allNames {
					objs = append(objs, newTestConfigMap(name, map[string]string{"x": "y"}, nil))
				}
				return objs
			},
			want:     controllerutil.OperationResultNone,
			wantKept: allNames,
		},
		"the failing component is named": {
			modify:     configureAll,
			funcs:      failFor("cluster1-haproxy", k8serrors.NewForbidden(corev1.Resource("configmaps"), "cluster1-haproxy", nil)),
			want:       controllerutil.OperationResultCreated,
			wantErrMsg: "reconcile haproxy config map",
		},
		"a failing hookscript is named": {
			modify:     configureAll,
			funcs:      failFor("cluster1-logcollector-hookscript", k8serrors.NewForbidden(corev1.Resource("configmaps"), "x", nil)),
			want:       controllerutil.OperationResultCreated,
			wantErrMsg: "reconcile hookscript config maps: create logcollector hookscript config map",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cr := newConfigMapsCR()
			if tc.modify != nil {
				tc.modify(cr)
			}
			var objs []client.Object
			if tc.existing != nil {
				objs = tc.existing(cr)
			}
			r := newConfigMapsReconciler(t, tc.funcs, objs...)

			got, err := r.reconcileConfigMaps(t.Context(), cr)
			assert.Equal(t, tc.want, got)
			if tc.wantErrMsg != "" {
				require.ErrorContains(t, err, tc.wantErrMsg)
				return
			}
			require.NoError(t, err)

			cms := listConfigMaps(t, r.client)
			if tc.wantKept != nil {
				for _, name := range tc.wantKept {
					assert.Contains(t, cms, name)
				}
				return
			}

			if tc.modify != nil && cr.Spec.PXC.Resources.Limits != nil {
				auto, ok := cms["auto-cluster1-pxc"]
				require.True(t, ok, "autotune configmap")
				assert.Contains(t, auto.Data["auto-config.cnf"], "innodb_buffer_pool_size")
				assert.True(t, metav1.IsControlledBy(&auto, cr))
				delete(cms, "auto-cluster1-pxc")
			}

			gotData := make(map[string]map[string]string, len(cms))
			for name, cm := range cms {
				gotData[name] = cm.Data
				assert.True(t, metav1.IsControlledBy(&cm, cr), "%s is controlled by the cluster", name)
			}
			assert.Equal(t, tc.wantData, gotData)
		})
	}
}

func TestReconcileConfigMapsIsIdempotent(t *testing.T) {
	cr := newConfigMapsCR()
	cr.Spec.PXC.Configuration = "[mysqld]\nmax_allowed_packet=64M"
	cr.Spec.PXC.Resources.Limits = corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")}
	cr.Spec.HAProxy.HookScript = "echo haproxy"
	r := newConfigMapsReconciler(t, interceptor.Funcs{})

	got, err := r.reconcileConfigMaps(t.Context(), cr)
	require.NoError(t, err)
	assert.Equal(t, controllerutil.OperationResultCreated, got)
	first := listConfigMaps(t, r.client)

	got, err = r.reconcileConfigMaps(t.Context(), cr)
	require.NoError(t, err)
	assert.Equal(t, controllerutil.OperationResultNone, got)
	assert.Equal(t, first, listConfigMaps(t, r.client))
}

func TestReconcileAutotuneConfigMapLegacy(t *testing.T) {
	tests := map[string]struct {
		limits        corev1.ResourceList
		configuration string
		owned         bool
		wantExists    bool
		wantContains  []string
		wantMissing   []string
		wantErrMsg    string
	}{
		"memory limit": {
			limits:       corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")},
			wantExists:   true,
			wantContains: []string{"[mysqld]", "innodb_buffer_pool_size", "max_connections"},
		},
		"user options are not tuned": {
			limits:        corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")},
			configuration: "[mysqld]\ninnodb_buffer_pool_size=128M\nmax_connections=50",
			wantExists:    true,
			wantMissing:   []string{"innodb_buffer_pool_size", "max_connections"},
		},
		"user options with dashes are not tuned": {
			limits:        corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")},
			configuration: "[mysqld]\ninnodb-buffer-pool-size=128M\nmax-connections=50",
			wantExists:    true,
			wantMissing:   []string{"innodb_buffer_pool_size", "max_connections"},
		},
		"memory request only": {
			limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
		},
		"memory limit removed deletes the owned configmap": {
			owned: true,
		},
		"too little memory": {
			limits:     corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Mi")},
			wantErrMsg: "Not enough memory",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cr := newConfigMapsCR()
			cr.Spec.PXC.Resources.Limits = tc.limits
			cr.Spec.PXC.Resources.Requests = corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")}
			cr.Spec.PXC.Configuration = tc.configuration
			var objs []client.Object
			if tc.owned {
				objs = append(objs, newTestConfigMap("auto-cluster1-pxc", map[string]string{"auto-config.cnf": "x"}, cr))
			}
			r := newConfigMapsReconciler(t, interceptor.Funcs{}, objs...)

			_, err := r.reconcileAutotuneConfigMap(t.Context(), cr)
			if tc.wantErrMsg != "" {
				require.ErrorContains(t, err, tc.wantErrMsg)
				return
			}
			require.NoError(t, err)

			cm, ok := listConfigMaps(t, r.client)["auto-cluster1-pxc"]
			require.Equal(t, tc.wantExists, ok)
			for _, s := range tc.wantContains {
				assert.Contains(t, cm.Data["auto-config.cnf"], s)
			}
			for _, s := range tc.wantMissing {
				assert.NotContains(t, cm.Data["auto-config.cnf"], s)
			}
		})
	}
}

func TestCreateOrUpdateConfigmap(t *testing.T) {
	newConfigMap := func(data string) *corev1.ConfigMap {
		return newTestConfigMap("cluster1-pxc", map[string]string{"init.cnf": data}, nil)
	}
	staleGet := interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			return k8serrors.NewNotFound(corev1.Resource("configmaps"), key.Name)
		},
	}
	conflicts := 0
	conflictOnce := interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if conflicts == 0 {
				conflicts++
				return k8serrors.NewConflict(corev1.Resource("configmaps"), obj.GetName(), nil)
			}
			return c.Update(ctx, obj, opts...)
		},
	}

	tests := map[string]struct {
		existing   *corev1.ConfigMap
		funcs      interceptor.Funcs
		want       controllerutil.OperationResult
		wantData   string
		wantErrMsg string
	}{
		"creates a missing configmap": {
			want:     controllerutil.OperationResultCreated,
			wantData: "new",
		},
		"updates changed data": {
			existing: newConfigMap("old"),
			want:     controllerutil.OperationResultUpdated,
			wantData: "new",
		},
		"keeps equal data": {
			existing: newConfigMap("new"),
			want:     controllerutil.OperationResultNone,
			wantData: "new",
		},
		"configmap the cache has not seen yet": {
			existing: newConfigMap("new"),
			funcs:    staleGet,
			want:     controllerutil.OperationResultCreated,
			wantData: "new",
		},
		"update conflict is retried": {
			existing: newConfigMap("old"),
			funcs:    conflictOnce,
			want:     controllerutil.OperationResultUpdated,
			wantData: "new",
		},
		"get error": {
			funcs: interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					return k8serrors.NewForbidden(corev1.Resource("configmaps"), key.Name, nil)
				},
			},
			want:       controllerutil.OperationResultNone,
			wantErrMsg: "get current configmap",
		},
		"create error": {
			funcs:      failFor("cluster1-pxc", k8serrors.NewForbidden(corev1.Resource("configmaps"), "cluster1-pxc", nil)),
			want:       controllerutil.OperationResultCreated,
			wantErrMsg: "forbidden",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			var objs []client.Object
			if tc.existing != nil {
				objs = append(objs, tc.existing)
			}
			r := newConfigMapsReconciler(t, tc.funcs, objs...)

			got, err := createOrUpdateConfigmap(t.Context(), r.client, newConfigMap("new"))
			assert.Equal(t, tc.want, got)
			if tc.wantErrMsg != "" {
				require.ErrorContains(t, err, tc.wantErrMsg)
				return
			}
			require.NoError(t, err)

			cms := listConfigMaps(t, r.client)
			require.Len(t, cms, 1)
			assert.Equal(t, tc.wantData, cms["cluster1-pxc"].Data["init.cnf"])
		})
	}
}

func TestDeleteConfigMapIfExists(t *testing.T) {
	cr := newConfigMapsCR()
	other := newConfigMapsCR()
	other.Name, other.UID = "cluster2", "cluster2-uid"

	tests := map[string]struct {
		existing   *corev1.ConfigMap
		funcs      interceptor.Funcs
		wantKept   bool
		wantErrMsg string
	}{
		"missing configmap": {},
		"owned configmap is deleted": {
			existing: newTestConfigMap("cluster1-pxc", nil, cr),
		},
		"user configmap is kept": {
			existing: newTestConfigMap("cluster1-pxc", nil, nil),
			wantKept: true,
		},
		"configmap of another cluster is kept": {
			existing: newTestConfigMap("cluster1-pxc", nil, other),
			wantKept: true,
		},
		"get error": {
			existing: newTestConfigMap("cluster1-pxc", nil, cr),
			funcs: interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					return k8serrors.NewForbidden(corev1.Resource("configmaps"), key.Name, nil)
				},
			},
			wantKept:   true,
			wantErrMsg: "get config map",
		},
		"configmap deleted after the cached get": {
			existing: newTestConfigMap("cluster1-pxc", nil, cr),
			funcs: interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if err := c.Delete(ctx, obj, opts...); err != nil {
						return err
					}
					return k8serrors.NewNotFound(corev1.Resource("configmaps"), obj.GetName())
				},
			},
		},
		"delete error": {
			existing: newTestConfigMap("cluster1-pxc", nil, cr),
			funcs: interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					return k8serrors.NewForbidden(corev1.Resource("configmaps"), obj.GetName(), nil)
				},
			},
			wantKept:   true,
			wantErrMsg: "forbidden",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			var objs []client.Object
			if tc.existing != nil {
				objs = append(objs, tc.existing)
			}
			r := newConfigMapsReconciler(t, tc.funcs, objs...)

			err := deleteConfigMapIfExists(t.Context(), r.client, cr, "cluster1-pxc")
			if tc.wantErrMsg != "" {
				require.ErrorContains(t, err, tc.wantErrMsg)
			} else {
				require.NoError(t, err)
			}

			_, ok := listConfigMaps(t, r.client)["cluster1-pxc"]
			assert.Equal(t, tc.wantKept, ok)
		})
	}
}
