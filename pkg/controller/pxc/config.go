package pxc

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	k8sretry "k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	api "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/k8s"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/naming"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/app/config"
)

func (r *ReconcilePerconaXtraDBCluster) reconcileConfigMaps(ctx context.Context, cr *api.PerconaXtraDBCluster) (controllerutil.OperationResult, error) {
	result := controllerutil.OperationResultNone

	res, err := r.reconcileAutotuneConfigMap(ctx, cr)
	if err != nil {
		return result, errors.Wrap(err, "reconcile autotune config")
	}
	result = res

	res, err = r.reconcileCustomConfigMap(ctx, cr)
	if err != nil {
		return result, errors.Wrap(err, "reconcile custom config")
	}
	if result == controllerutil.OperationResultNone {
		result = res
	}

	res, err = r.reconcileProxySQLConfigMap(ctx, cr)
	if err != nil {
		return result, errors.Wrap(err, "reconcile proxysql config map")
	}
	if result == controllerutil.OperationResultNone {
		result = res
	}

	res, err = r.reconcileHAProxyConfigMap(ctx, cr)
	if err != nil {
		return result, errors.Wrap(err, "reconcile haproxy config map")
	}
	if result == controllerutil.OperationResultNone {
		result = res
	}

	res, err = r.reconcileLogcollectorConfigMap(ctx, cr)
	if err != nil {
		return result, errors.Wrap(err, "reconcile logcollector config map")
	}
	if result == controllerutil.OperationResultNone {
		result = res
	}

	res, err = r.reconcileLogrotateConfigMap(ctx, cr)
	if err != nil {
		return result, errors.Wrap(err, "reconcile logrotate config map")
	}
	if result == controllerutil.OperationResultNone {
		result = res
	}

	_, err = r.reconcileHookScriptConfigMaps(ctx, cr)
	if err != nil {
		return result, errors.Wrap(err, "reconcile hookscript config maps")
	}

	return result, nil
}

func (r *ReconcilePerconaXtraDBCluster) reconcileAutotuneConfigMap(ctx context.Context, cr *api.PerconaXtraDBCluster) (controllerutil.OperationResult, error) {
	autotuneCm := config.AutoTuneConfigMapName(cr.Name, naming.ComponentPXC)

	params, err := r.autoConfigParams(ctx, cr)
	switch {
	case errors.Is(err, config.ErrInsufficientStorage):
		r.warnOnce(ctx, cr, naming.EventAutoConfigInsufficientStorage, err.Error())
		return controllerutil.OperationResultNone, nil
	case errors.Is(err, config.ErrVersionMismatch):
		r.warnOnce(ctx, cr, naming.EventAutoConfigVersionMismatch, err.Error())
		return controllerutil.OperationResultNone, nil
	case err != nil:
		return controllerutil.OperationResultNone, errors.Wrap(err, "calculate auto config")
	}
	r.clearWarnings(ctx, cr, naming.EventAutoConfigInsufficientStorage, naming.EventAutoConfigVersionMismatch)

	if params == nil {
		err := deleteConfigMapIfExists(ctx, r.client, cr, autotuneCm)
		return controllerutil.OperationResultNone, errors.Wrap(err, "delete configmap")
	}

	configMap := config.NewAutoConfigMap(cr, autotuneCm, params.content)

	err = k8s.SetControllerReference(cr, configMap, r.scheme)
	if err != nil {
		return controllerutil.OperationResultNone, errors.Wrap(err, "set controller ref")
	}

	res, err := createOrUpdateConfigmap(ctx, r.client, configMap)
	if err != nil {
		return res, errors.Wrap(err, "create or update configmap")
	}

	if res != controllerutil.OperationResultNone && params.fallbackReason != "" {
		r.recorder.Event(cr, corev1.EventTypeWarning, naming.EventAutoConfigFallback,
			fmt.Sprintf("falling back to autotune: %s", params.fallbackReason))
	}

	return res, nil
}

type autoConfigParams struct {
	content        string
	fallbackReason string
}

type autoConfigCacheKey struct{}

type autoConfigCache struct {
	done   bool
	params *autoConfigParams
	err    error
}

func withAutoConfigCache(ctx context.Context) context.Context {
	return context.WithValue(ctx, autoConfigCacheKey{}, new(autoConfigCache))
}

func (r *ReconcilePerconaXtraDBCluster) autoConfigParams(ctx context.Context, cr *api.PerconaXtraDBCluster) (*autoConfigParams, error) {
	c, ok := ctx.Value(autoConfigCacheKey{}).(*autoConfigCache)
	if !ok {
		return r.calculateAutoConfigParams(ctx, cr)
	}
	if !c.done {
		c.params, c.err = r.calculateAutoConfigParams(ctx, cr)
		c.done = true
	}
	return c.params, c.err
}

func (r *ReconcilePerconaXtraDBCluster) calculateAutoConfigParams(ctx context.Context, cr *api.PerconaXtraDBCluster) (*autoConfigParams, error) {
	res := cr.Spec.PXC.Resources

	if !cr.Spec.PXC.AutoConfig.IsEnabled() || cr.CompareVersionWith(liveConfigVersion) < 0 {
		memory, ok := res.Limits[corev1.ResourceMemory]
		if !ok {
			return nil, nil
		}
		content, err := config.AutoTuneParams(cr, &memory)
		if err != nil {
			return nil, errors.Wrap(err, "autotune")
		}
		return &autoConfigParams{content: content}, nil
	}

	userConf, err := r.userMySQLConfig(ctx, cr)
	if err != nil {
		return nil, errors.Wrap(err, "get user configuration")
	}

	user, err := config.ParseMySQLd(userConf...)
	if err != nil {
		return nil, errors.Wrap(err, "parse user configuration")
	}

	if err := config.CheckVersionMatches(cr.Spec.PXC.AutoConfig.Version, cr.Status.PXC.Version); err != nil {
		return nil, err
	}

	storage, err := r.dataVolumeCapacity(ctx, cr)
	if err != nil {
		return nil, errors.Wrap(err, "get data volume capacity")
	}

	memory := k8s.LimitOrRequest(res, corev1.ResourceMemory)
	calculated, err := config.AutoConfigParams(config.AutoConfigRequest{
		Version:  cr.Spec.PXC.AutoConfig.Version,
		CPU:      k8s.LimitOrRequest(res, corev1.ResourceCPU),
		Memory:   memory,
		Storage:  storage,
		LoadType: cr.Spec.PXC.AutoConfig.LoadType,
		User:     user,
	})
	if errors.Is(err, config.ErrInsufficientStorage) {
		return nil, err
	}
	if err != nil {
		if memory == nil {
			return nil, err
		}
		return autotuneFallback(cr, memory, err.Error())
	}

	return &autoConfigParams{content: calculated.String()}, nil
}

func autotuneFallback(cr *api.PerconaXtraDBCluster, memory *resource.Quantity, reason string) (*autoConfigParams, error) {
	content, err := config.AutoTuneParams(cr, memory)
	if err != nil {
		return nil, errors.Wrap(err, "autotune")
	}
	return &autoConfigParams{content: content, fallbackReason: reason}, nil
}

func (r *ReconcilePerconaXtraDBCluster) userMySQLConfig(ctx context.Context, cr *api.PerconaXtraDBCluster) ([]string, error) {
	nn := types.NamespacedName{Namespace: cr.Namespace, Name: config.CustomConfigMapName(cr.Name, naming.ComponentPXC)}

	obj, err := r.getFirstExisting(ctx, nn, &corev1.Secret{}, &corev1.ConfigMap{})
	if err != nil {
		return nil, errors.Wrap(err, "get custom configuration")
	}

	if secret, ok := obj.(*corev1.Secret); ok {
		data := make(map[string]string, len(secret.Data))
		for k, v := range secret.Data {
			data[k] = string(v)
		}
		return cnfFiles(data), nil
	}

	// the cached ConfigMap can predate this reconcile's write
	if cr.Spec.PXC.Configuration != "" {
		return []string{cr.Spec.PXC.Configuration}, nil
	}

	cm, ok := obj.(*corev1.ConfigMap)
	if !ok || metav1.IsControlledBy(cm, cr) {
		return nil, nil
	}
	return cnfFiles(cm.Data), nil
}

func cnfFiles(data map[string]string) []string {
	var files []string
	for _, name := range slices.Sorted(maps.Keys(data)) {
		if strings.HasSuffix(name, ".cnf") {
			files = append(files, data[name])
		}
	}
	return files
}

func (r *ReconcilePerconaXtraDBCluster) reconcileCustomConfigMap(ctx context.Context, cr *api.PerconaXtraDBCluster) (controllerutil.OperationResult, error) {
	pxcConfigName := config.CustomConfigMapName(cr.Name, naming.ComponentPXC)

	if cr.Spec.PXC.Configuration == "" {
		err := deleteConfigMapIfExists(ctx, r.client, cr, pxcConfigName)
		return controllerutil.OperationResultNone, errors.Wrap(err, "delete config map")
	}

	configMap := config.NewConfigMap(cr, pxcConfigName, "init.cnf", cr.Spec.PXC.Configuration)

	err := k8s.SetControllerReference(cr, configMap, r.scheme)
	if err != nil {
		return controllerutil.OperationResultNone, errors.Wrap(err, "set controller ref")
	}

	res, err := createOrUpdateConfigmap(ctx, r.client, configMap)
	if err != nil {
		return res, errors.Wrap(err, "create or update config map")
	}

	return res, nil
}

func (r *ReconcilePerconaXtraDBCluster) reconcileHookScriptConfigMaps(ctx context.Context, cr *api.PerconaXtraDBCluster) (controllerutil.OperationResult, error) {
	pxcHookScriptName := config.HookScriptConfigMapName(cr.Name, naming.ComponentPXC)
	if cr.Spec.PXC != nil && cr.Spec.PXC.HookScript != "" {
		err := r.createHookScriptConfigMap(ctx, cr, cr.Spec.PXC.HookScript, pxcHookScriptName)
		if err != nil {
			return controllerutil.OperationResultNone, errors.Wrap(err, "create pxc hookscript config map")
		}
	} else {
		if err := deleteConfigMapIfExists(ctx, r.client, cr, pxcHookScriptName); err != nil {
			return controllerutil.OperationResultNone, errors.Wrap(err, "delete pxc hookscript config map")
		}
	}

	proxysqlHookScriptName := config.HookScriptConfigMapName(cr.Name, "proxysql")
	if cr.Spec.ProxySQL != nil && cr.Spec.ProxySQL.HookScript != "" {
		err := r.createHookScriptConfigMap(ctx, cr, cr.Spec.ProxySQL.HookScript, proxysqlHookScriptName)
		if err != nil {
			return controllerutil.OperationResultNone, errors.Wrap(err, "create proxysql hookscript config map")
		}
	} else {
		if err := deleteConfigMapIfExists(ctx, r.client, cr, proxysqlHookScriptName); err != nil {
			return controllerutil.OperationResultNone, errors.Wrap(err, "delete proxysql hookscript config map")
		}
	}

	haproxyHookScriptName := config.HookScriptConfigMapName(cr.Name, "haproxy")
	if cr.Spec.HAProxy != nil && cr.Spec.HAProxy.HookScript != "" {
		err := r.createHookScriptConfigMap(ctx, cr, cr.Spec.HAProxy.HookScript, haproxyHookScriptName)
		if err != nil {
			return controllerutil.OperationResultNone, errors.Wrap(err, "create haproxy hookscript config map")
		}
	} else {
		if err := deleteConfigMapIfExists(ctx, r.client, cr, haproxyHookScriptName); err != nil {
			return controllerutil.OperationResultNone, errors.Wrap(err, "delete haproxy config map")
		}
	}

	logCollectorHookScriptName := config.HookScriptConfigMapName(cr.Name, "logcollector")
	if cr.Spec.LogCollector != nil && cr.Spec.LogCollector.HookScript != "" {
		err := r.createHookScriptConfigMap(ctx, cr, cr.Spec.LogCollector.HookScript, logCollectorHookScriptName)
		if err != nil {
			return controllerutil.OperationResultNone, errors.Wrap(err, "create logcollector hookscript config map")
		}
	} else {
		if err := deleteConfigMapIfExists(ctx, r.client, cr, logCollectorHookScriptName); err != nil {
			return controllerutil.OperationResultNone, errors.Wrap(err, "delete logcollector config map")
		}
	}

	return controllerutil.OperationResultNone, nil
}

func (r *ReconcilePerconaXtraDBCluster) reconcileProxySQLConfigMap(ctx context.Context, cr *api.PerconaXtraDBCluster) (controllerutil.OperationResult, error) {
	proxysqlConfigName := config.CustomConfigMapName(cr.Name, "proxysql")

	if !cr.Spec.ProxySQLEnabled() || cr.Spec.ProxySQL.Configuration == "" {
		err := deleteConfigMapIfExists(ctx, r.client, cr, proxysqlConfigName)
		return controllerutil.OperationResultNone, errors.Wrap(err, "delete config map")
	}

	configMap := config.NewConfigMap(cr, proxysqlConfigName, "proxysql.cnf", cr.Spec.ProxySQL.Configuration)

	err := k8s.SetControllerReference(cr, configMap, r.scheme)
	if err != nil {
		return controllerutil.OperationResultNone, errors.Wrap(err, "set controller ref")
	}

	res, err := createOrUpdateConfigmap(ctx, r.client, configMap)
	if err != nil {
		return res, errors.Wrap(err, "create or update config map")
	}

	return res, nil
}

func (r *ReconcilePerconaXtraDBCluster) reconcileHAProxyConfigMap(ctx context.Context, cr *api.PerconaXtraDBCluster) (controllerutil.OperationResult, error) {
	haproxyConfigName := config.CustomConfigMapName(cr.Name, "haproxy")

	if !cr.HAProxyEnabled() || cr.Spec.HAProxy.Configuration == "" {
		err := deleteConfigMapIfExists(ctx, r.client, cr, haproxyConfigName)
		return controllerutil.OperationResultNone, errors.Wrap(err, "delete config map")
	}

	configMap := config.NewConfigMap(cr, haproxyConfigName, "haproxy-global.cfg", cr.Spec.HAProxy.Configuration)

	err := k8s.SetControllerReference(cr, configMap, r.scheme)
	if err != nil {
		return controllerutil.OperationResultNone, errors.Wrap(err, "set controller ref")
	}

	res, err := createOrUpdateConfigmap(ctx, r.client, configMap)
	if err != nil {
		return res, errors.Wrap(err, "create or update config map")
	}

	return res, nil
}

func (r *ReconcilePerconaXtraDBCluster) reconcileLogcollectorConfigMap(ctx context.Context, cr *api.PerconaXtraDBCluster) (controllerutil.OperationResult, error) {
	logCollectorConfigName := config.CustomConfigMapName(cr.Name, "logcollector")

	if cr.Spec.LogCollector == nil || cr.Spec.LogCollector.Configuration == "" {
		err := deleteConfigMapIfExists(ctx, r.client, cr, logCollectorConfigName)
		return controllerutil.OperationResultNone, errors.Wrap(err, "delete config map")
	}

	configMap := config.NewConfigMap(cr, logCollectorConfigName, "fluentbit_custom.conf", cr.Spec.LogCollector.Configuration)

	err := k8s.SetControllerReference(cr, configMap, r.scheme)
	if err != nil {
		return controllerutil.OperationResultNone, errors.Wrap(err, "set controller ref")
	}

	res, err := createOrUpdateConfigmap(ctx, r.client, configMap)
	if err != nil {
		return res, errors.Wrap(err, "create or update config map")
	}

	return res, nil
}

func (r *ReconcilePerconaXtraDBCluster) reconcileLogrotateConfigMap(ctx context.Context, cr *api.PerconaXtraDBCluster) (controllerutil.OperationResult, error) {
	logrotateConfigName := config.CustomConfigMapName(cr.Name, "logrotate")

	if cr.Spec.LogCollector == nil || cr.Spec.LogCollector.LogRotate == nil || cr.Spec.LogCollector.LogRotate.Configuration == "" {
		err := deleteConfigMapIfExists(ctx, r.client, cr, logrotateConfigName)
		return controllerutil.OperationResultNone, errors.Wrap(err, "delete config map")
	}

	configMap := config.NewConfigMap(cr, logrotateConfigName, "logrotate-mysql.conf", cr.Spec.LogCollector.LogRotate.Configuration)
	err := k8s.SetControllerReference(cr, configMap, r.scheme)
	if err != nil {
		return controllerutil.OperationResultNone, errors.Wrap(err, "set controller ref")
	}

	res, err := createOrUpdateConfigmap(ctx, r.client, configMap)
	if err != nil {
		return res, errors.Wrap(err, "create or update config map")
	}

	return res, nil
}

func (r *ReconcilePerconaXtraDBCluster) createHookScriptConfigMap(ctx context.Context, cr *api.PerconaXtraDBCluster, hookScript string, configMapName string) error {
	configMap := config.NewConfigMap(cr, configMapName, "hook.sh", hookScript)

	err := k8s.SetControllerReference(cr, configMap, r.scheme)
	if err != nil {
		return errors.Wrap(err, "set controller ref")
	}

	_, err = createOrUpdateConfigmap(ctx, r.client, configMap)
	if err != nil {
		return errors.Wrap(err, "create or update configmap")
	}

	return nil
}

func createOrUpdateConfigmap(ctx context.Context, cl client.Client, configMap *corev1.ConfigMap) (controllerutil.OperationResult, error) {
	log := logf.FromContext(ctx)

	nn := types.NamespacedName{Namespace: configMap.Namespace, Name: configMap.Name}

	currMap := &corev1.ConfigMap{}
	err := cl.Get(ctx, nn, currMap)
	if err != nil && !k8serrors.IsNotFound(err) {
		return controllerutil.OperationResultNone, errors.Wrap(err, "get current configmap")
	}

	if k8serrors.IsNotFound(err) {
		log.V(1).Info("Creating object", "object", configMap.Name, "kind", configMap.GetObjectKind())
		err := cl.Create(ctx, configMap)
		if k8serrors.IsAlreadyExists(err) {
			return controllerutil.OperationResultCreated, nil
		}
		return controllerutil.OperationResultCreated, err
	}

	if !reflect.DeepEqual(currMap.Data, configMap.Data) {
		log.V(1).Info("Updating object", "object", configMap.Name, "kind", configMap.GetObjectKind())
		err = k8sretry.RetryOnConflict(k8sretry.DefaultRetry, func() error {
			cm := &corev1.ConfigMap{}

			err := cl.Get(ctx, nn, cm)
			if err != nil {
				return err
			}

			cm.Data = configMap.Data

			return cl.Update(ctx, cm)
		})
		return controllerutil.OperationResultUpdated, err
	}

	return controllerutil.OperationResultNone, nil
}

func deleteConfigMapIfExists(ctx context.Context, cl client.Client, cr *api.PerconaXtraDBCluster, cmName string) error {
	log := logf.FromContext(ctx)

	configMap := &corev1.ConfigMap{}

	err := cl.Get(ctx, types.NamespacedName{Namespace: cr.Namespace, Name: cmName}, configMap)
	if err != nil && !k8serrors.IsNotFound(err) {
		return errors.Wrap(err, "get config map")
	}

	if k8serrors.IsNotFound(err) {
		return nil
	}

	if !metav1.IsControlledBy(configMap, cr) {
		return nil
	}

	log.V(1).Info("Deleting object", "object", configMap.Name, "kind", configMap.GetObjectKind())
	return client.IgnoreNotFound(cl.Delete(ctx, configMap))
}
