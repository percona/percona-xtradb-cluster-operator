package pxc

import (
	"context"
	stderrors "errors"
	"maps"
	"strings"
	"time"

	"github.com/pkg/errors"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	api "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/k8s"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/naming"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/app/config"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/app/statefulset"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/queries"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/users"
)

const (
	mysqlConfigRestartAnnotation = "percona.com/mysql-config-restarted-at"
	appliedMySQLConfigKey        = "applied.json"

	// never equal to a desired value, so the option is set again
	pendingMySQLConfigValue = "\x00pending"

	liveConfigVersion = "1.21.0"
)

type globalVariables interface {
	SetGlobalVariable(name, value string) error
	GlobalVariable(name string) (string, error)
	Close() error
}

type globalVariablesConnector func(ctx context.Context, pod corev1.Pod) (globalVariables, error)

func (r *ReconcilePerconaXtraDBCluster) reconcileMySQLConfig(ctx context.Context, cr *api.PerconaXtraDBCluster, templateChanged bool) {
	err := r.syncMySQLConfig(ctx, cr, r.connectGlobalVariables(cr), templateChanged)
	switch {
	case err == nil:
		r.clearWarnings(ctx, cr, naming.EventMySQLConfigSyncFailed)
	// desiredMySQLConfig returns these from autoConfigParams, and reconcileAutotuneConfigMap already warns about them
	case errors.Is(err, config.ErrInsufficientStorage), errors.Is(err, config.ErrVersionMismatch):
	default:
		r.warnOnce(ctx, cr, naming.EventMySQLConfigSyncFailed, err.Error())
	}
}

// warnOnce records a warning event only when the message for this reason changes.
// The event recorder does not make this redundant: its spam filter allows 25 events
// and then 1 every 5 minutes per object and event type, not per reason, so a warning
// repeated every reconcile would take that budget and drop other warnings for the cluster.
func (r *ReconcilePerconaXtraDBCluster) warnOnce(ctx context.Context, cr *api.PerconaXtraDBCluster, reason, message string) {
	key := string(cr.UID) + "/" + reason
	if prev, ok := r.warned.Load(key); ok && prev == message {
		return
	}
	r.warned.Store(key, message)
	logf.FromContext(ctx).Info("mysqld options are not applied", "reason", reason, "message", message)
	r.recorder.Event(cr, corev1.EventTypeWarning, reason, message)
}

func (r *ReconcilePerconaXtraDBCluster) clearWarnings(ctx context.Context, cr *api.PerconaXtraDBCluster, reasons ...string) {
	for _, reason := range reasons {
		if _, ok := r.warned.LoadAndDelete(string(cr.UID) + "/" + reason); ok {
			logf.FromContext(ctx).Info("mysqld options problem resolved", "reason", reason)
		}
	}
}

func (r *ReconcilePerconaXtraDBCluster) syncMySQLConfig(
	ctx context.Context,
	cr *api.PerconaXtraDBCluster,
	connect globalVariablesConnector,
	templateChanged bool,
) error {
	if cr.CompareVersionWith(liveConfigVersion) < 0 || cr.Spec.Pause || cr.PVCResizeInProgress() {
		return nil
	}

	log := logf.FromContext(ctx)

	sts := statefulset.NewNode(cr).StatefulSet()
	if err := r.client.Get(ctx, client.ObjectKeyFromObject(sts), sts); err != nil {
		return errors.Wrap(client.IgnoreNotFound(err), "get statefulset")
	}
	if !sts.DeletionTimestamp.IsZero() {
		return nil
	}

	desired, err := r.desiredMySQLConfig(ctx, cr)
	if err != nil {
		return errors.Wrap(err, "get mysql config")
	}

	applied, recorded, err := r.appliedMySQLConfig(ctx, cr)
	if err != nil {
		return errors.Wrap(err, "get applied mysql config")
	}
	if !recorded {
		current, err := r.podsRunCurrentConfig(ctx, cr, sts)
		if err != nil {
			return errors.Wrap(err, "check the configuration pods started with")
		}
		if !current {
			log.Info("mysqld configuration changed before the upgrade, restarting PXC pods")
			r.recorder.Event(cr, corev1.EventTypeNormal, naming.EventMySQLConfigRestart, "restarting PXC pods, the configuration changed before the upgrade")
		}
		return r.recordMySQLConfig(ctx, cr, sts, desired, !current && !templateChanged)
	}

	changed, removed := desired.Diff(applied)
	if len(changed) == 0 && len(removed) == 0 {
		return nil
	}

	if templateChanged {
		log.Info("mysqld options changed with the pod template, the rollout restarts PXC pods", "changed", changed, "removed", removed)
		return r.writeAppliedMySQLConfig(ctx, cr, desired)
	}

	if len(removed) > 0 {
		log.Info("mysqld options removed, restarting PXC pods", "options", removed)
		r.recorder.Eventf(cr, corev1.EventTypeNormal, naming.EventMySQLConfigRestart, "restarting PXC pods, options removed: %s", strings.Join(removed, ", "))
		return r.recordMySQLConfig(ctx, cr, sts, desired, true)
	}

	if rolloutInProgress(sts) {
		return nil
	}

	pods, err := r.readyPXCPods(ctx, cr)
	if err != nil {
		return errors.Wrap(err, "get ready pods")
	}
	if pods == nil {
		return nil
	}

	restartNeeded, err := setGlobalVariables(ctx, pods, connect, desired, changed)
	if err != nil {
		pending := maps.Clone(applied)
		for _, option := range changed {
			pending[option] = pendingMySQLConfigValue
		}
		return errors.Wrap(stderrors.Join(err, r.writeAppliedMySQLConfig(ctx, cr, pending)), "set global variables")
	}
	if restartNeeded {
		log.Info("mysqld options need a restart, restarting PXC pods", "options", changed)
		r.recorder.Eventf(cr, corev1.EventTypeNormal, naming.EventMySQLConfigRestart, "restarting PXC pods for options: %s", strings.Join(changed, ", "))
	} else {
		log.Info("mysqld options applied without restart", "options", changed)
		r.recorder.Eventf(cr, corev1.EventTypeNormal, naming.EventMySQLConfigApplied, "applied without restart: %s", strings.Join(changed, ", "))
	}

	return r.recordMySQLConfig(ctx, cr, sts, desired, restartNeeded)
}

func (r *ReconcilePerconaXtraDBCluster) podsRunCurrentConfig(ctx context.Context, cr *api.PerconaXtraDBCluster, sts *appsv1.StatefulSet) (bool, error) {
	started, ok := sts.Spec.Template.Annotations[configHashAnnotation]
	if !ok {
		return true, nil
	}
	if cr.Spec.PXC.AutoConfig.IsEnabled() {
		return false, nil
	}
	hash, err := r.getComponentConfigHash(ctx, cr, statefulset.NewNode(cr))
	if err != nil {
		return false, errors.Wrap(err, "get custom config hash")
	}
	return strings.HasPrefix(started, hash), nil
}

func (r *ReconcilePerconaXtraDBCluster) desiredMySQLConfig(ctx context.Context, cr *api.PerconaXtraDBCluster) (config.MySQLdConfig, error) {
	auto, err := r.autoConfigParams(ctx, cr)
	if err != nil {
		return nil, errors.Wrap(err, "get auto config")
	}
	user, err := r.userMySQLConfig(ctx, cr)
	if err != nil {
		return nil, errors.Wrap(err, "get user configuration")
	}

	parts := user
	if auto != nil {
		parts = append([]string{auto.content}, user...)
	}
	return config.ParseMySQLd(parts...)
}

func appliedMySQLConfigSecretName(cr *api.PerconaXtraDBCluster) string {
	return cr.Name + "-pxc-applied-config"
}

func (r *ReconcilePerconaXtraDBCluster) appliedMySQLConfig(ctx context.Context, cr *api.PerconaXtraDBCluster) (config.MySQLdConfig, bool, error) {
	nn := types.NamespacedName{Namespace: cr.Namespace, Name: appliedMySQLConfigSecretName(cr)}
	secret, err := r.getAppliedMySQLConfigSecret(ctx, cr, nn)
	if err != nil {
		return nil, false, errors.Wrapf(err, "get secret/%s", nn.Name)
	}
	if secret == nil {
		return nil, false, nil
	}

	applied, err := config.ParseMySQLdJSON(string(secret.Data[appliedMySQLConfigKey]))
	if err != nil {
		return nil, false, errors.Wrapf(err, "parse secret/%s", nn.Name)
	}
	return applied, true, nil
}

// getAppliedMySQLConfigSecret reads the Secret from the cache unless the cache
// lags behind our last write: a stale record would apply or restart the same change again.
// It returns nil if the Secret does not exist.
func (r *ReconcilePerconaXtraDBCluster) getAppliedMySQLConfigSecret(ctx context.Context, cr *api.PerconaXtraDBCluster, nn types.NamespacedName) (*corev1.Secret, error) {
	secret := new(corev1.Secret)
	err := r.client.Get(ctx, nn, secret)
	if client.IgnoreNotFound(err) != nil {
		return nil, err
	}
	found := err == nil

	written, ok := r.appliedConfigVersions.Load(cr.UID)
	if !ok || (found && written == secret.ResourceVersion) {
		if !found {
			return nil, nil
		}
		return secret, nil
	}

	if err := r.apiReader.Get(ctx, nn, secret); err != nil {
		if k8serrors.IsNotFound(err) {
			r.appliedConfigVersions.Delete(cr.UID)
			return nil, nil
		}
		return nil, err
	}
	r.appliedConfigVersions.Store(cr.UID, secret.ResourceVersion)
	return secret, nil
}

func (r *ReconcilePerconaXtraDBCluster) recordMySQLConfig(
	ctx context.Context,
	cr *api.PerconaXtraDBCluster,
	sts *appsv1.StatefulSet,
	conf config.MySQLdConfig,
	restart bool,
) error {
	// restart first: a failed write then repeats the restart instead of skipping it
	if restart {
		patch := client.MergeFrom(sts.DeepCopy())
		if sts.Spec.Template.Annotations == nil {
			sts.Spec.Template.Annotations = make(map[string]string)
		}
		restartedAt := time.Now().UTC().Format(time.RFC3339Nano)
		sts.Spec.Template.Annotations[mysqlConfigRestartAnnotation] = restartedAt
		if err := r.client.Patch(ctx, sts, patch); err != nil {
			return errors.Wrapf(err, "patch statefulset/%s", sts.Name)
		}
		r.mysqlConfigRestarts.Store(cr.UID, restartedAt)
	}
	return r.writeAppliedMySQLConfig(ctx, cr, conf)
}

func (r *ReconcilePerconaXtraDBCluster) writeAppliedMySQLConfig(ctx context.Context, cr *api.PerconaXtraDBCluster, conf config.MySQLdConfig) error {
	data, err := conf.JSON()
	if err != nil {
		return err
	}

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      appliedMySQLConfigSecretName(cr),
			Namespace: cr.Namespace,
			Labels:    naming.LabelsCluster(cr),
		},
		Data: map[string][]byte{appliedMySQLConfigKey: []byte(data)},
	}
	if err := k8s.SetControllerReference(cr, secret, r.scheme); err != nil {
		return errors.Wrap(err, "set controller reference")
	}

	err = r.client.Create(ctx, secret)
	if k8serrors.IsAlreadyExists(err) {
		err = r.client.Update(ctx, secret)
	}
	if err != nil {
		return errors.Wrapf(err, "write secret/%s", secret.Name)
	}
	r.appliedConfigVersions.Store(cr.UID, secret.ResourceVersion)
	return nil
}

func rolloutInProgress(sts *appsv1.StatefulSet) bool {
	replicas := int32(1)
	if sts.Spec.Replicas != nil {
		replicas = *sts.Spec.Replicas
	}
	return sts.Status.ObservedGeneration < sts.Generation || sts.Status.UpdatedReplicas < replicas
}

// readyPXCPods returns all PXC pods only when the cluster is ready and every
// pod of spec.pxc.size exists and is ready. Otherwise it returns nil, never a subset,
// so a live update reaches either all pods or none.
func (r *ReconcilePerconaXtraDBCluster) readyPXCPods(ctx context.Context, cr *api.PerconaXtraDBCluster) ([]corev1.Pod, error) {
	if cr.Status.PXC.Status != api.AppStateReady {
		return nil, nil
	}

	podList := new(corev1.PodList)
	if err := r.client.List(ctx, podList, client.InNamespace(cr.Namespace), client.MatchingLabels(naming.LabelsPXC(cr))); err != nil {
		return nil, errors.Wrap(err, "list pods")
	}

	if len(podList.Items) != int(cr.Spec.PXC.Size) {
		return nil, nil
	}
	for _, pod := range podList.Items {
		if !k8s.IsPodReady(pod) {
			return nil, nil
		}
	}
	return podList.Items, nil
}

func (r *ReconcilePerconaXtraDBCluster) connectGlobalVariables(cr *api.PerconaXtraDBCluster) globalVariablesConnector {
	return func(ctx context.Context, pod corev1.Pod) (globalVariables, error) {
		db, err := queries.New(ctx, r.client, cr.Namespace, internalSecretsPrefix+cr.Name, users.Operator,
			pxc.PodFQDN(pod.Name, statefulset.NewNode(cr).StatefulSet()), 33062, cr.Spec.PXC.ReadinessProbe.TimeoutSeconds)
		if err != nil {
			return nil, err
		}
		return &db, nil
	}
}

func setGlobalVariables(
	ctx context.Context,
	pods []corev1.Pod,
	connect globalVariablesConnector,
	conf config.MySQLdConfig,
	options []string,
) (bool, error) {
	restartNeeded := false
	for _, pod := range pods {
		restart, err := setPodGlobalVariables(ctx, pod, connect, conf, options)
		if err != nil {
			return false, errors.Wrapf(err, "pod %s", pod.Name)
		}
		restartNeeded = restartNeeded || restart
	}
	return restartNeeded, nil
}

func setPodGlobalVariables(
	ctx context.Context,
	pod corev1.Pod,
	connect globalVariablesConnector,
	conf config.MySQLdConfig,
	options []string,
) (restartNeeded bool, err error) {
	log := logf.FromContext(ctx)

	db, err := connect(ctx, pod)
	if err != nil {
		return false, errors.Wrap(err, "connect")
	}
	defer func() {
		err = stderrors.Join(err, db.Close())
	}()

	for _, option := range options {
		name := config.VariableName(option)
		value := conf[option]

		err := db.SetGlobalVariable(name, config.CanonicalValue(value))
		switch {
		case err == nil:
		case notSettable(err) && config.IsLooseOption(option):
			log.V(1).Info("skipping unknown loose option", "option", option, "pod", pod.Name)
		case notSettable(err):
			// a startup option without a system variable, or a name we cannot set at runtime
			restartNeeded = true
		case errors.Is(err, queries.ErrReadOnlyVariable),
			errors.Is(err, queries.ErrIncorrectArguments) && name == config.ProviderOptionsVariable:
			current, getErr := db.GlobalVariable(name)
			if getErr != nil || !config.ValueMatches(name, current, value) {
				restartNeeded = true
			}
		case errors.Is(err, queries.ErrIncorrectArguments), errors.Is(err, queries.ErrValueRejected):
			log.Info("mysqld rejected the option at runtime, it applies on restart", "option", option, "pod", pod.Name, "error", err.Error())
			restartNeeded = true
		default:
			return false, errors.Wrapf(err, "set %s", name)
		}
	}
	return restartNeeded, nil
}

func notSettable(err error) bool {
	return errors.Is(err, queries.ErrUnknownVariable) || errors.Is(err, queries.ErrInvalidVariableName)
}
