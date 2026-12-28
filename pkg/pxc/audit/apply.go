package audit

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/pkg/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/queries"
)

type Node interface {
	Version() (string, error)
	AuditInstalled(ctx context.Context) (bool, error)
	AuditTablesExist(ctx context.Context) (bool, error)
	LegacyAuditPluginActive(ctx context.Context) (bool, error)
	AuditFilters(ctx context.Context) (map[string]uint64, error)
	AuditRules(ctx context.Context) ([]queries.AuditRule, error)
	AuditTablesSynced(ctx context.Context) (map[string]uint64, []queries.AuditRule, error)
	AuditSetFilter(ctx context.Context, name, definition string) error
	AuditRemoveFilter(ctx context.Context, name string) error
	AuditSetUser(ctx context.Context, account, filter string) error
	AuditRemoveUser(ctx context.Context, account string) error
	AuditFlush(ctx context.Context) error
	AuditRotate(ctx context.Context) error
	AuditSessionFilterID(ctx context.Context) (uint64, error)
	Close() error
}

type Cluster interface {
	Connect(ctx context.Context, pod string) (Node, error)
}

type Pod struct {
	Name      string
	StartedAt metav1.Time
}

type Input struct {
	Pods         []Pod
	Wanted       []Rule
	Recorded     map[string]PodState
	Rotate       bool
	Account      string
	BeforeAssign func(ctx context.Context) error
}

type Result struct {
	Pods     map[string]PodState
	Ready    int32
	Replaced []string
	Pending  []string
	Rotated  []string
}

type RuleError struct {
	User string
	Err  error
}

func (e *RuleError) Error() string {
	return fmt.Sprintf("auditLog rule for %s: %v", e.User, e.Err)
}

func (e *RuleError) Unwrap() error {
	return e.Err
}

type TablesDifferError struct {
	First string
	Pods  []string
}

func (e *TablesDifferError) Error() string {
	return fmt.Sprintf("audit filters or rules on %s differ from %s: nothing is written until mysql.audit_log_filter and mysql.audit_log_user are the same on every pod",
		strings.Join(e.Pods, ", "), e.First)
}

type ReadError struct {
	Err error
}

func (e *ReadError) Error() string {
	return e.Err.Error()
}

func (e *ReadError) Unwrap() error {
	return e.Err
}

func readError(err error, writes bool) error {
	if writes {
		return err
	}
	return &ReadError{Err: err}
}

func Apply(ctx context.Context, c Cluster, in Input) (Result, error) {
	log := logf.FromContext(ctx)

	first, err := c.Connect(ctx, in.Pods[0].Name)
	if err != nil {
		return Result{}, &ReadError{Err: err}
	}
	defer first.Close()

	existing, current, err := first.AuditTablesSynced(ctx)
	if err != nil {
		return Result{}, &ReadError{Err: errors.Wrap(err, "read audit tables")}
	}
	writes := writesTables(existing, current, in.Wanted)
	if writes {
		if err := compareTables(ctx, c, in.Pods, existing, current); err != nil {
			return Result{}, err
		}
	}

	if err := createFilters(ctx, first, existing, in.Wanted); err != nil {
		return Result{}, err
	}

	hash := RulesHash(in.Wanted)
	tablesRight := sameRules(current, in.Wanted)
	result := Result{Pods: make(map[string]PodState)}
	var flushed []string

	if !tablesRight || !allRecorded(in.Pods, in.Recorded, hash) || in.Rotate {
		if in.Rotate {
			var notRotated []string
			for _, p := range in.Pods {
				if in.Recorded[p.Name].Rotated {
					continue
				}
				if err := onPod(ctx, c, p.Name, func(n Node) error { return n.AuditRotate(ctx) }); err != nil {
					notRotated = append(notRotated, fmt.Sprintf("%s (%v)", p.Name, err))
					continue
				}
				log.Info("audit file rotated", "pod", p.Name)
				result.Rotated = append(result.Rotated, p.Name)
			}
			if len(notRotated) > 0 {
				return Result{Rotated: result.Rotated}, errors.Errorf("audit file not rotated on %s", strings.Join(notRotated, ", "))
			}
		}

		if err := in.BeforeAssign(ctx); err != nil {
			return Result{Rotated: result.Rotated}, errors.Wrap(err, "before assign")
		}

		if !tablesRight {
			replaced, err := assign(ctx, first, current, in.Wanted)
			if err != nil {
				return Result{Replaced: replaced}, err
			}
			result.Replaced = replaced
			result.Pods[in.Pods[0].Name] = podState(hash, in.Pods[0])
			log.Info("audit rules written", "pod", in.Pods[0].Name, "rulesHash", hash)
		}

		for _, p := range in.Pods {
			if _, done := result.Pods[p.Name]; done {
				continue
			}
			if tablesRight && in.Recorded[p.Name].RulesHash == hash {
				result.Pods[p.Name] = podState(hash, p)
				continue
			}
			if err := onPod(ctx, c, p.Name, func(n Node) error { return n.AuditFlush(ctx) }); err != nil {
				result.Pending = append(result.Pending, fmt.Sprintf("%s: flush: %v", p.Name, err))
				continue
			}
			flushed = append(flushed, p.Name)
			result.Pods[p.Name] = podState(hash, p)
		}
	} else {
		for _, p := range in.Pods {
			result.Pods[p.Name] = podState(hash, p)
		}
	}

	if err := removeUnusedFiltersElsewhere(ctx, c, first, in.Pods, in.Wanted); err != nil {
		return Result{Replaced: result.Replaced}, readError(err, writes)
	}

	filters, err := first.AuditFilters(ctx)
	if err != nil {
		return Result{Replaced: result.Replaced}, readError(errors.Wrap(err, "read audit filters"), writes)
	}
	wantID := filters[probeFilter(in.Wanted, in.Account)]
	unread := make(map[string]PodState)
	for _, p := range in.Pods {
		rec, ok := result.Pods[p.Name]
		if !ok {
			continue
		}
		reason, stale := probe(ctx, c, p.Name, wantID)
		if reason == "" {
			continue
		}
		delete(result.Pods, p.Name)
		result.Pending = append(result.Pending, p.Name+": "+reason)
		if !stale {
			unread[p.Name] = rec
		}
	}
	result.Ready = int32(len(result.Pods))
	for _, name := range flushed {
		if _, ok := result.Pods[name]; ok {
			log.Info("audit rules reloaded", "pod", name)
		}
	}
	maps.Copy(result.Pods, unread)
	if tablesRight {
		for name, rec := range in.Recorded {
			if !slices.ContainsFunc(in.Pods, func(p Pod) bool { return p.Name == name }) {
				result.Pods[name] = rec
			}
		}
	}

	return result, nil
}

func Remove(ctx context.Context, c Cluster, pods []Pod) ([]string, error) {
	first, err := c.Connect(ctx, pods[0].Name)
	if err != nil {
		return nil, err
	}
	defer first.Close()

	if err := requireActive(ctx, first); err != nil {
		return nil, errors.Wrap(err, pods[0].Name)
	}

	current, err := first.AuditRules(ctx)
	if err != nil {
		return nil, errors.Wrap(err, "read audit rules")
	}

	var foreign []string
	for _, r := range current {
		if !IsOperatorFilter(r.Filter) {
			foreign = append(foreign, r.Account()+" -> "+r.Filter)
			continue
		}
		if err := first.AuditRemoveUser(ctx, r.Account()); err != nil {
			return foreign, errors.Wrapf(err, "remove rule for %s", r.Account())
		}
	}

	var flushErr error
	for _, p := range pods {
		if err := onPod(ctx, c, p.Name, func(n Node) error { return n.AuditFlush(ctx) }); err != nil && flushErr == nil {
			flushErr = errors.Wrapf(err, "flush %s", p.Name)
		}
	}
	if flushErr != nil {
		return foreign, flushErr
	}

	if err := removeUnusedFilters(ctx, first, nil); err != nil {
		return foreign, err
	}

	logf.FromContext(ctx).Info("operator audit rules and filters removed")
	return foreign, nil
}

func OperatorRowsPresent(ctx context.Context, n Node) (bool, error) {
	exist, err := n.AuditTablesExist(ctx)
	if err != nil || !exist {
		return false, err
	}

	filters, err := n.AuditFilters(ctx)
	if err != nil {
		return false, errors.Wrap(err, "read audit filters")
	}
	for name := range filters {
		if IsOperatorFilter(name) {
			return true, nil
		}
	}

	rules, err := n.AuditRules(ctx)
	if err != nil {
		return false, errors.Wrap(err, "read audit rules")
	}
	for _, r := range rules {
		if IsOperatorFilter(r.Filter) {
			return true, nil
		}
	}
	return false, nil
}

func writesTables(existing map[string]uint64, current []queries.AuditRule, wanted []Rule) bool {
	if !sameRules(current, wanted) {
		return true
	}
	used := make(map[string]bool, len(wanted))
	for _, r := range wanted {
		if _, ok := existing[r.Filter]; !ok {
			return true
		}
		used[r.Filter] = true
	}
	for name := range existing {
		if IsOperatorFilter(name) && !used[name] {
			return true
		}
	}
	return false
}

func compareTables(ctx context.Context, c Cluster, pods []Pod, filters map[string]uint64, rules []queries.AuditRule) error {
	want := assignments(rules)
	var differ []string
	for _, p := range pods[1:] {
		podFilters, podRules, err := readTables(ctx, c, p.Name)
		if err != nil {
			return errors.Wrapf(err, "compare audit tables with %s", p.Name)
		}
		if !maps.Equal(filters, podFilters) || !maps.Equal(want, assignments(podRules)) {
			differ = append(differ, p.Name)
		}
	}
	if len(differ) > 0 {
		return &TablesDifferError{First: pods[0].Name, Pods: differ}
	}
	return nil
}

func readTables(ctx context.Context, c Cluster, pod string) (map[string]uint64, []queries.AuditRule, error) {
	n, err := c.Connect(ctx, pod)
	if err != nil {
		return nil, nil, err
	}
	defer n.Close()

	return n.AuditTablesSynced(ctx)
}

func assignments(rules []queries.AuditRule) map[string]string {
	m := make(map[string]string, len(rules))
	for _, r := range rules {
		m[r.Account()] = r.Filter
	}
	return m
}

func createFilters(ctx context.Context, n Node, existing map[string]uint64, wanted []Rule) error {
	for _, r := range wanted {
		if _, ok := existing[r.Filter]; ok {
			continue
		}
		if err := n.AuditSetFilter(ctx, r.Filter, r.Definition); err != nil {
			if refused(err) {
				return &DefinitionError{Entry: entryOf(r), Err: err}
			}
			return err
		}
		existing[r.Filter] = 0
	}
	return nil
}

func refused(err error) bool {
	var r *queries.AuditRefusedError
	return errors.As(err, &r)
}

func assign(ctx context.Context, n Node, current []queries.AuditRule, wanted []Rule) ([]string, error) {
	have := assignments(current)
	want := make(map[string]string, len(wanted))
	for _, r := range wanted {
		want[r.User] = r.Filter
	}

	var changed []string
	for _, r := range wanted {
		if have[r.User] == r.Filter {
			continue
		}
		if err := n.AuditSetUser(ctx, r.User, r.Filter); err != nil {
			wrongRule := refused(err)
			if rbErr := rollback(ctx, n, changed, have); rbErr != nil {
				err = errors.Errorf("%v; roll back: %v", err, rbErr)
			}
			if wrongRule {
				return nil, &RuleError{User: r.User, Err: err}
			}
			return nil, err
		}
		changed = append(changed, r.User)
	}

	var replaced []string
	for _, r := range current {
		account := r.Account()
		wantedFilter, keep := want[account]
		if keep && wantedFilter == r.Filter {
			continue
		}
		if !IsOperatorFilter(r.Filter) {
			replaced = append(replaced, account+" -> "+r.Filter)
		}
		if keep {
			continue
		}
		if err := n.AuditRemoveUser(ctx, account); err != nil {
			return replaced, errors.Wrapf(err, "remove rule for %s", account)
		}
	}
	return replaced, nil
}

func rollback(ctx context.Context, n Node, accounts []string, have map[string]string) error {
	for _, account := range accounts {
		previous, existed := have[account]
		if !existed {
			if err := n.AuditRemoveUser(ctx, account); err != nil {
				return errors.Wrapf(err, "remove rule for %s", account)
			}
			continue
		}
		if err := n.AuditSetUser(ctx, account, previous); err != nil {
			return errors.Wrapf(err, "restore rule for %s", account)
		}
	}
	return nil
}

func removeUnusedFiltersElsewhere(ctx context.Context, c Cluster, first Node, pods []Pod, wanted []Rule) error {
	unused, err := unusedFilters(ctx, first, wanted)
	if err != nil || len(unused) == 0 {
		return err
	}
	var refused []string
	for _, p := range pods[1:] {
		err = onPod(ctx, c, p.Name, func(n Node) error { return removeFilters(ctx, n, unused) })
		if err == nil {
			return nil
		}
		refused = append(refused, fmt.Sprintf("%s: %v", p.Name, err))
	}
	if len(refused) > 0 {
		logf.FromContext(ctx).Info("removing unused audit filters on the first pod", "pod", pods[0].Name, "filters", unused, "refused", refused)
	}
	return removeFilters(ctx, first, unused)
}

func removeUnusedFilters(ctx context.Context, n Node, wanted []Rule) error {
	unused, err := unusedFilters(ctx, n, wanted)
	if err != nil {
		return err
	}
	return removeFilters(ctx, n, unused)
}

func unusedFilters(ctx context.Context, n Node, wanted []Rule) ([]string, error) {
	used := make(map[string]bool, len(wanted))
	for _, r := range wanted {
		used[r.Filter] = true
	}
	filters, err := n.AuditFilters(ctx)
	if err != nil {
		return nil, errors.Wrap(err, "read audit filters")
	}
	var unused []string
	for _, name := range slices.Sorted(maps.Keys(filters)) {
		if IsOperatorFilter(name) && !used[name] {
			unused = append(unused, name)
		}
	}
	return unused, nil
}

func removeFilters(ctx context.Context, n Node, names []string) error {
	for _, name := range names {
		if err := n.AuditRemoveFilter(ctx, name); err != nil {
			return errors.Wrapf(err, "remove filter %s", name)
		}
	}
	return nil
}

func probe(ctx context.Context, c Cluster, pod string, wantID uint64) (reason string, stale bool) {
	id, err := sessionFilterID(ctx, c, pod)
	if err != nil {
		return fmt.Sprintf("read session filter: %v", err), false
	}
	if id == wantID {
		return "", false
	}
	if err := onPod(ctx, c, pod, func(n Node) error { return n.AuditFlush(ctx) }); err != nil {
		return fmt.Sprintf("flush: %v", err), true
	}
	id, err = sessionFilterID(ctx, c, pod)
	if err != nil {
		return fmt.Sprintf("read session filter: %v", err), false
	}
	if id != wantID {
		return fmt.Sprintf("session filter id is %d, want %d", id, wantID), true
	}
	logf.FromContext(ctx).Info("audit rules reloaded", "pod", pod)
	return "", false
}

func sessionFilterID(ctx context.Context, c Cluster, pod string) (uint64, error) {
	var id uint64
	err := onPod(ctx, c, pod, func(n Node) error {
		var err error
		id, err = n.AuditSessionFilterID(ctx)
		return err
	})
	return id, err
}

func onPod(ctx context.Context, c Cluster, pod string, fn func(Node) error) error {
	n, err := c.Connect(ctx, pod)
	if err != nil {
		return err
	}
	defer n.Close()

	if err := requireActive(ctx, n); err != nil {
		return err
	}
	return fn(n)
}

func requireActive(ctx context.Context, n Node) error {
	installed, err := n.AuditInstalled(ctx)
	if err != nil {
		return err
	}
	if !installed {
		return errors.New("audit_log_filter is not active")
	}
	return nil
}

func probeFilter(wanted []Rule, account string) string {
	for _, r := range wanted {
		if r.User == account {
			return r.Filter
		}
	}
	for _, r := range wanted {
		if r.User == DefaultUser {
			return r.Filter
		}
	}
	return ""
}

func sameRules(current []queries.AuditRule, wanted []Rule) bool {
	if len(current) != len(wanted) {
		return false
	}
	have := assignments(current)
	for _, r := range wanted {
		if have[r.User] != r.Filter {
			return false
		}
	}
	return true
}

func allRecorded(pods []Pod, recorded map[string]PodState, hash string) bool {
	for _, p := range pods {
		if recorded[p.Name].RulesHash != hash {
			return false
		}
	}
	return true
}

func podState(hash string, p Pod) PodState {
	return PodState{RulesHash: hash, StartedAt: &p.StartedAt}
}

func entryOf(r Rule) string {
	if r.User == DefaultUser {
		return "filter"
	}
	return fmt.Sprintf("userFilters[%s]", r.User)
}
