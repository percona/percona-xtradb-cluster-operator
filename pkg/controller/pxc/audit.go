package pxc

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	api "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/k8s"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/naming"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/app/config"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/audit"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/queries"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/users"
)

const (
	auditFlagKey         = "managed"
	auditOperatorAccount = users.Operator + "@%"
	auditRecheckInterval = 10 * time.Minute
	auditInstallCommand  = `MYSQL_PWD="$(cat ` + naming.MySQLUsersSecretMountPath + `/` + users.Operator + `)" ` +
		`timeout 30 mysql --init-command='SET SESSION lock_wait_timeout=10' -u` + users.Operator + ` mysql ` +
		`</usr/share/percona-xtradb-cluster/audit_log_filter_linux_install.sql || echo "exit code $?" >&2`
)

type sqlAuditCluster struct {
	client client.Client
	cr     *api.PerconaXtraDBCluster
}

func (c *sqlAuditCluster) Connect(ctx context.Context, pod string) (audit.Node, error) {
	db, err := queries.New(ctx, c.client, c.cr.Namespace, internalSecretsPrefix+c.cr.Name, users.Operator,
		pod+"."+c.cr.Name+"-pxc."+c.cr.Namespace, 33062, c.cr.Spec.PXC.ReadinessProbes.TimeoutSeconds)
	if err != nil {
		return nil, errors.Wrapf(err, "connect to %s", pod)
	}
	return &db, nil
}

func newSQLAuditCluster(cl client.Client, cr *api.PerconaXtraDBCluster) audit.Cluster {
	return &sqlAuditCluster{client: cl, cr: cr}
}

func (r *ReconcilePerconaXtraDBCluster) reconcileAuditLog(ctx context.Context, cr *api.PerconaXtraDBCluster) error {
	if cr.CompareVersionWith("1.21.0") < 0 {
		return nil
	}

	restoring, err := r.isRestoreRunning(ctx, cr.Name, cr.Namespace)
	if err != nil {
		return errors.Wrap(err, "check restore")
	}
	if restoring {
		return nil
	}

	if !cr.AuditLogManaged() {
		return r.disableAuditLog(ctx, cr)
	}

	if cr.IsReadOnly() {
		r.setAuditError(ctx, cr, "audit log is not supported on a replica cluster")
		return nil
	}
	cmp, err := cr.CompareMySQLVersion("8.0.0")
	if err != nil {
		setAuditState(cr, api.AuditLogStateEnabling, "waiting for the PXC version")
		return nil
	}
	if cmp < 0 {
		r.setAuditError(ctx, cr, "audit log is not supported below PXC 8.0")
		return nil
	}

	wanted, err := audit.WantedRules(cr.Spec.PXC.AuditLog)
	if err != nil {
		r.setAuditError(ctx, cr, err.Error())
		return nil
	}

	ready, err := r.readyAuditPods(ctx, cr)
	if err != nil {
		return err
	}
	flagOn, err := r.auditFlag(ctx, cr)
	if err != nil {
		return err
	}
	prev := cr.Status.AuditLog
	rotate := !flagOn
	hash := audit.RulesHash(wanted)
	if !rotate && auditStatusFresh(prev, hash, ready) {
		return nil
	}
	if prev != nil && prev.State == api.AuditLogStateError && prev.RefusedRulesHash == hash && !auditPodsStartedAfter(ready, prev.LastChecked) {
		return nil
	}
	if auditComparePostponed(prev, ready) {
		return nil
	}

	updating, err := r.upgradeInProgress(ctx, cr, naming.ComponentPXC)
	if err != nil {
		return errors.Wrap(err, "check update")
	}
	if updating {
		postponeAudit(cr, hash, "waiting for the update to finish")
		return nil
	}
	backupRunning, err := r.isBackupRunning(ctx, cr)
	if err != nil {
		return errors.Wrap(err, "check backup")
	}
	if backupRunning {
		postponeAudit(cr, hash, "waiting for the running backup")
		return nil
	}

	if len(ready) == 0 {
		waitForAudit(cr, "waiting for a ready pod")
		return nil
	}
	if rotate && int32(len(ready)) < cr.Spec.PXC.Size {
		waitForAudit(cr, "waiting for all pods to be ready")
		return nil
	}

	recheck := !rotate && prev != nil && prev.State == api.AuditLogStateEnabled && prev.RulesHash == hash && prev.Ready == int32(len(ready))

	cluster := r.newAuditClusterFunc(r.client, cr)
	ok, err := r.prepareAudit(ctx, cr, cluster, ready)
	if err != nil {
		if recheck {
			prev.Message = "check failed: " + err.Error()
			return err
		}
		waitForAudit(cr, err.Error())
		return err
	}
	if !ok {
		return nil
	}

	recorded := make(map[string]api.AuditLogPodStatus)
	if prev != nil {
		for _, name := range auditPodNames(cr) {
			if rec, ok := prev.Pods[name]; ok {
				recorded[name] = rec
			}
		}
	}
	res, err := audit.Apply(ctx, cluster, audit.Input{
		Pods:         ready,
		Wanted:       wanted,
		Recorded:     recorded,
		Rotate:       rotate,
		Account:      auditOperatorAccount,
		BeforeAssign: func(ctx context.Context) error { return r.setAuditFlag(ctx, cr, true) },
	})
	r.reportReplacedAuditRules(ctx, cr, res.Replaced)
	if err != nil {
		var defErr *audit.DefinitionError
		var ruleErr *audit.RuleError
		var diffErr *audit.TablesDifferError
		if errors.As(err, &defErr) || errors.As(err, &ruleErr) || errors.As(err, &diffErr) {
			r.setAuditError(ctx, cr, err.Error())
			var refused *queries.AuditRefusedError
			switch {
			case errors.As(err, &refused):
				now := metav1.Now()
				cr.Status.AuditLog.LastChecked = &now
				cr.Status.AuditLog.RefusedRulesHash = hash
			case errors.As(err, &diffErr):
				now := metav1.Now()
				cr.Status.AuditLog.LastChecked = &now
			}
			return nil
		}
		var readErr *audit.ReadError
		if recheck && errors.As(err, &readErr) {
			prev.Message = "check failed: " + err.Error()
			return err
		}
		setAuditState(cr, api.AuditLogStateEnabling, err.Error())
		if cr.Status.AuditLog.Pods == nil {
			cr.Status.AuditLog.Pods = make(map[string]api.AuditLogPodStatus)
		}
		for _, name := range res.Rotated {
			rec := cr.Status.AuditLog.Pods[name]
			rec.Rotated = true
			cr.Status.AuditLog.Pods[name] = rec
		}
		return err
	}

	r.writeAuditStatus(ctx, cr, prev, hash, res)
	return nil
}

func postponeAudit(cr *api.PerconaXtraDBCluster, hash, message string) {
	prev := cr.Status.AuditLog
	if auditErrorRemembered(prev) {
		return
	}
	if prev == nil || prev.State != api.AuditLogStateEnabled {
		setAuditState(cr, api.AuditLogStateEnabling, message)
		return
	}
	if prev.RulesHash != hash {
		prev.Message = message
	}
}

func (r *ReconcilePerconaXtraDBCluster) prepareAudit(ctx context.Context, cr *api.PerconaXtraDBCluster, cluster audit.Cluster, ready []audit.Pod) (bool, error) {
	first := ready[0]
	node, err := cluster.Connect(ctx, first.Name)
	if err != nil {
		return false, err
	}
	defer node.Close()

	version, err := node.Version()
	if err != nil {
		return false, errors.Wrapf(err, "get PXC version of %s", first.Name)
	}
	supported, err := audit.VersionSupported(version)
	if err != nil {
		return false, errors.Wrapf(err, "PXC version of %s", first.Name)
	}
	if !supported {
		r.setAuditError(ctx, cr, fmt.Sprintf("audit log requires PXC %s+ or %s+, found %s on %s",
			audit.MinVersion80, audit.MinVersion84, version, first.Name))
		return false, nil
	}

	legacy, err := node.LegacyAuditPluginActive(ctx)
	if err != nil {
		return false, errors.Wrap(err, "check legacy audit plugin")
	}
	if legacy {
		r.setAuditError(ctx, cr, "the legacy audit_log plugin is active")
		return false, nil
	}

	installed, err := node.AuditInstalled(ctx)
	if err != nil {
		return false, err
	}
	if installed {
		return true, nil
	}
	if auditInstallPostponed(cr, ready) {
		return false, nil
	}

	pod := &corev1.Pod{}
	if err := r.client.Get(ctx, types.NamespacedName{Name: first.Name, Namespace: cr.Namespace}, pod); err != nil {
		return false, errors.Wrapf(err, "get pod %s", first.Name)
	}
	var stderr bytes.Buffer
	if err := r.clientcmd.Exec(pod, naming.ContainerNamePXC, []string{"bash", "-c", auditInstallCommand}, nil, nil, &stderr, false); err != nil {
		r.setAuditInstallError(ctx, cr, "install audit_log_filter: "+strings.TrimSpace(stderr.String()+" "+err.Error()))
		return false, nil
	}
	out := strings.TrimSpace(stderr.String())

	installed, err = node.AuditInstalled(ctx)
	if err == nil && installed {
		logf.FromContext(ctx).Info("audit_log_filter installed", "pod", first.Name)
		return true, nil
	}
	msg := "install audit_log_filter: the plugin is not active"
	if err != nil {
		msg = "install audit_log_filter: " + err.Error()
	}
	if out != "" {
		msg += ": " + out
	}
	r.setAuditInstallError(ctx, cr, msg)
	return false, nil
}

func (r *ReconcilePerconaXtraDBCluster) setAuditInstallError(ctx context.Context, cr *api.PerconaXtraDBCluster, message string) {
	r.setAuditError(ctx, cr, message)
	now := metav1.Now()
	cr.Status.AuditLog.LastChecked = &now
	cr.Status.AuditLog.InstallAttemptGeneration = cr.Generation
}

func auditErrorRemembered(st *api.AuditLogStatus) bool {
	return st != nil && st.State == api.AuditLogStateError && st.LastChecked != nil
}

func waitForAudit(cr *api.PerconaXtraDBCluster, message string) {
	if auditErrorRemembered(cr.Status.AuditLog) {
		return
	}
	setAuditState(cr, api.AuditLogStateEnabling, message)
}

func auditInstallPostponed(cr *api.PerconaXtraDBCluster, ready []audit.Pod) bool {
	prev := cr.Status.AuditLog
	if !auditErrorRemembered(prev) {
		return false
	}
	if prev.InstallAttemptGeneration != cr.Generation {
		return false
	}
	if time.Since(prev.LastChecked.Time) >= auditRecheckInterval {
		return false
	}
	return !auditPodsStartedAfter(ready, prev.LastChecked)
}

func auditComparePostponed(prev *api.AuditLogStatus, ready []audit.Pod) bool {
	if !auditErrorRemembered(prev) || prev.RefusedRulesHash != "" || prev.InstallAttemptGeneration != 0 {
		return false
	}
	if time.Since(prev.LastChecked.Time) >= auditRecheckInterval {
		return false
	}
	return !auditPodsStartedAfter(ready, prev.LastChecked)
}

func (r *ReconcilePerconaXtraDBCluster) disableAuditLog(ctx context.Context, cr *api.PerconaXtraDBCluster) error {
	if cr.IsReadOnly() {
		if prev := cr.Status.AuditLog; prev != nil && prev.State == api.AuditLogStateError {
			cr.Status.AuditLog = nil
		}
		return nil
	}

	cmp, err := cr.CompareMySQLVersion("8.0.0")
	if err != nil {
		return nil
	}
	prev := cr.Status.AuditLog
	if cmp < 0 {
		cr.Status.AuditLog = &api.AuditLogStatus{State: api.AuditLogStateDisabled, Size: cr.Spec.PXC.Size}
		return nil
	}

	ready, err := r.readyAuditPods(ctx, cr)
	if err != nil {
		return err
	}
	if prev != nil && prev.State == api.AuditLogStateDisabled && !auditPodsStartedAfter(ready, prev.LastChecked) {
		return nil
	}

	foreign, done, err := r.removeAuditRules(ctx, cr, ready)
	if err != nil {
		if prev != nil && prev.State != api.AuditLogStateDisabled {
			r.setAuditError(ctx, cr, err.Error())
		}
		return err
	}
	if !done {
		return nil
	}

	now := metav1.Now()
	st := &api.AuditLogStatus{State: api.AuditLogStateDisabled, Size: cr.Spec.PXC.Size, LastChecked: &now}
	if len(foreign) > 0 {
		st.Message = "still recording by rules the operator did not create: " + strings.Join(foreign, ", ")
	}
	cr.Status.AuditLog = st
	return nil
}

func auditPodsStartedAfter(pods []audit.Pod, t *metav1.Time) bool {
	if t == nil {
		return true
	}
	for _, p := range pods {
		if p.StartedAt.After(t.Time) {
			return true
		}
	}
	return false
}

func (r *ReconcilePerconaXtraDBCluster) removeAuditRules(ctx context.Context, cr *api.PerconaXtraDBCluster, ready []audit.Pod) ([]string, bool, error) {
	needRemove := cr.Status.AuditLog != nil && cr.Status.AuditLog.RulesHash != ""
	if len(ready) == 0 {
		if needRemove {
			setAuditDisabling(cr)
		}
		return nil, false, nil
	}

	cluster := r.newAuditClusterFunc(r.client, cr)
	if !needRemove || int32(len(ready)) >= cr.Spec.PXC.Size {
		node, err := cluster.Connect(ctx, ready[0].Name)
		if err != nil {
			return nil, false, err
		}
		needRemove, err = audit.OperatorRowsPresent(ctx, node)
		node.Close()
		if err != nil {
			return nil, false, errors.Wrap(err, "look for operator audit rows")
		}
	}

	var foreign []string
	if needRemove {
		if int32(len(ready)) < cr.Spec.PXC.Size {
			setAuditDisabling(cr)
			return nil, false, nil
		}
		var err error
		foreign, err = audit.Remove(ctx, cluster, ready)
		if err != nil {
			return nil, false, errors.Wrap(err, "remove operator audit rules")
		}
	}

	flagOn, err := r.auditFlag(ctx, cr)
	if err != nil {
		return nil, false, err
	}
	if flagOn {
		if err := r.setAuditFlag(ctx, cr, false); err != nil {
			return nil, false, err
		}
	}
	return foreign, true, nil
}

func setAuditDisabling(cr *api.PerconaXtraDBCluster) {
	if cr.Status.AuditLog == nil {
		return
	}
	cr.Status.AuditLog.State = api.AuditLogStateDisabling
	cr.Status.AuditLog.Message = "waiting for all pods to be ready to remove the operator's audit rules"
}

func (r *ReconcilePerconaXtraDBCluster) reportReplacedAuditRules(ctx context.Context, cr *api.PerconaXtraDBCluster, replaced []string) {
	log := logf.FromContext(ctx)
	for _, rep := range replaced {
		log.Info("audit rule replaced", "rule", rep)
		r.recorder.Event(cr, corev1.EventTypeWarning, "AuditRuleReplaced", "audit rule replaced by the operator: "+rep)
	}
}

func (r *ReconcilePerconaXtraDBCluster) writeAuditStatus(ctx context.Context, cr *api.PerconaXtraDBCluster, prev *api.AuditLogStatus, hash string, res audit.Result) {
	log := logf.FromContext(ctx)

	size := cr.Spec.PXC.Size
	state := api.AuditLogStateEnabling
	if res.Ready == size {
		state = api.AuditLogStateEnabled
	}

	var messages []string
	if len(res.Replaced) > 0 {
		messages = append(messages, "replaced rules the operator did not create: "+strings.Join(res.Replaced, ", "))
	}
	if len(res.Pending) > 0 {
		messages = append(messages, "not verified: "+strings.Join(res.Pending, ", "))
	}
	if prev == nil || prev.RulesHash != hash {
		if cmp, err := cr.CompareMySQLVersion("8.4.0"); err == nil && cmp >= 0 {
			messages = append(messages, "sessions opened before the change are not recorded until they reconnect")
		}
	}
	if cr.Spec.LogCollector == nil || !cr.Spec.LogCollector.Enabled {
		messages = append(messages, "log collector is disabled: audit records are not collected and are only in the audit files on each pod")
	}

	message := strings.Join(messages, "; ")
	if len(res.Pending) > 0 && (prev == nil || prev.Message != message) {
		log.Info("audit log pods not verified", "pods", strings.Join(res.Pending, ", "))
	}

	now := metav1.Now()
	cr.Status.AuditLog = &api.AuditLogStatus{
		State:       state,
		Ready:       res.Ready,
		Size:        size,
		Message:     message,
		RulesHash:   hash,
		LastChecked: &now,
		Pods:        res.Pods,
	}
}

func (r *ReconcilePerconaXtraDBCluster) setAuditError(ctx context.Context, cr *api.PerconaXtraDBCluster, message string) {
	prev := cr.Status.AuditLog
	if prev == nil || prev.State != api.AuditLogStateError || prev.Message != message {
		logf.FromContext(ctx).Info("audit log error", "message", message)
		r.recorder.Event(cr, corev1.EventTypeWarning, "AuditLogError", message)
	}
	setAuditState(cr, api.AuditLogStateError, message)
}

func setAuditState(cr *api.PerconaXtraDBCluster, state api.AuditLogState, message string) {
	if cr.Status.AuditLog == nil {
		cr.Status.AuditLog = &api.AuditLogStatus{}
	}
	cr.Status.AuditLog.State = state
	cr.Status.AuditLog.Message = message
	cr.Status.AuditLog.Size = cr.Spec.PXC.Size
	cr.Status.AuditLog.Ready = 0
	cr.Status.AuditLog.LastChecked = nil
	cr.Status.AuditLog.InstallAttemptGeneration = 0
	cr.Status.AuditLog.RefusedRulesHash = ""
}

func auditStatusFresh(prev *api.AuditLogStatus, hash string, ready []audit.Pod) bool {
	if prev == nil || prev.RulesHash != hash || prev.LastChecked == nil {
		return false
	}
	if prev.State != api.AuditLogStateEnabled && prev.State != api.AuditLogStateEnabling {
		return false
	}
	if time.Since(prev.LastChecked.Time) >= auditRecheckInterval {
		return false
	}
	if int32(len(ready)) != prev.Ready {
		return false
	}
	for _, p := range ready {
		if !prev.Pods[p.Name].StartedAt.Equal(&p.StartedAt) {
			return false
		}
	}
	return true
}

func (r *ReconcilePerconaXtraDBCluster) readyAuditPods(ctx context.Context, cr *api.PerconaXtraDBCluster) ([]audit.Pod, error) {
	list := corev1.PodList{}
	if err := r.client.List(ctx, &list, &client.ListOptions{
		Namespace:     cr.Namespace,
		LabelSelector: labels.SelectorFromSet(naming.LabelsPXC(cr)),
	}); err != nil {
		return nil, errors.Wrap(err, "list pxc pods")
	}

	members := auditPodNames(cr)
	var pods []audit.Pod
	for _, pod := range list.Items {
		if !slices.Contains(members, pod.Name) || !k8s.IsPodReady(pod) {
			continue
		}
		p := audit.Pod{Name: pod.Name}
		for _, cs := range pod.Status.ContainerStatuses {
			if cs.Name == naming.ContainerNamePXC && cs.State.Running != nil {
				p.StartedAt = cs.State.Running.StartedAt
			}
		}
		pods = append(pods, p)
	}
	sort.Slice(pods, func(i, j int) bool { return pods[i].Name < pods[j].Name })

	if cr.Status.PXC.Ready > 0 || len(pods) == 0 {
		return pods, nil
	}
	waiting, _, _, err := r.isPodWaitingForRecovery(ctx, cr.Namespace, pods[0].Name)
	if err != nil {
		return nil, errors.Wrap(err, "check crash recovery")
	}
	if waiting {
		return nil, nil
	}
	return pods, nil
}

func auditPodNames(cr *api.PerconaXtraDBCluster) []string {
	var names []string
	for i := range cr.Spec.PXC.Size {
		names = append(names, fmt.Sprintf("%s-%s-%d", cr.Name, naming.ComponentPXC, i))
	}
	return names
}

func (r *ReconcilePerconaXtraDBCluster) auditFlag(ctx context.Context, cr *api.PerconaXtraDBCluster) (bool, error) {
	cm := &corev1.ConfigMap{}
	nn := types.NamespacedName{Name: config.AuditFlagConfigMapName(cr.Name), Namespace: cr.Namespace}
	if err := r.client.Get(ctx, nn, cm); client.IgnoreNotFound(err) != nil {
		return false, errors.Wrap(err, "get audit flag")
	}
	return cm.Data[auditFlagKey] == "true", nil
}

func (r *ReconcilePerconaXtraDBCluster) setAuditFlag(ctx context.Context, cr *api.PerconaXtraDBCluster, on bool) error {
	cm := config.NewConfigMap(cr, config.AuditFlagConfigMapName(cr.Name), auditFlagKey, strconv.FormatBool(on))
	if err := k8s.SetControllerReference(cr, cm, r.scheme); err != nil {
		return errors.Wrap(err, "set controller ref")
	}
	res, err := createOrUpdateConfigmap(ctx, r.client, cm)
	if err != nil {
		return errors.Wrap(err, "write audit flag")
	}
	if res != controllerutil.OperationResultNone {
		logf.FromContext(ctx).Info("audit flag written", "value", on)
	}
	return nil
}
