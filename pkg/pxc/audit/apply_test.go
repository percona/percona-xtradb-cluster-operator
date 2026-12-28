package audit

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/queries"
)

type fakeCluster struct {
	names         []string
	started       map[string]metav1.Time
	account       string
	filters       map[string]uint64
	nextID        uint64
	rules         map[string]string
	mem           map[string]map[string]string
	unreachable   map[string]bool
	notActive     map[string]bool
	noTables      bool
	failFilter    map[string]bool
	failUser      map[string]bool
	setFilterErr  error
	setUserErr    map[string]error
	failRemove    map[string]bool
	failSession   map[string]bool
	failRotate    map[string]bool
	own           map[string]*fakeTables
	filtersReads  int
	failFiltersAt int
	syncedReads   int
	failSyncedAt  int
	log           []string
	reads         []string
}

func newFake(pods ...string) *fakeCluster {
	f := &fakeCluster{
		names:       pods,
		started:     make(map[string]metav1.Time),
		account:     "operator@%",
		filters:     make(map[string]uint64),
		rules:       make(map[string]string),
		mem:         make(map[string]map[string]string),
		unreachable: make(map[string]bool),
		notActive:   make(map[string]bool),
		failFilter:  make(map[string]bool),
		failUser:    make(map[string]bool),
		setUserErr:  make(map[string]error),
		failRemove:  make(map[string]bool),
		failSession: make(map[string]bool),
		failRotate:  make(map[string]bool),
		own:         make(map[string]*fakeTables),
	}
	for i, p := range pods {
		f.started[p] = metav1.NewTime(time.Date(2026, 11, 17, 10, i, 0, 0, time.UTC))
		f.mem[p] = make(map[string]string)
	}
	return f
}

func (f *fakeCluster) pods() []Pod {
	pods := make([]Pod, 0, len(f.names))
	for _, n := range f.names {
		pods = append(pods, Pod{Name: n, StartedAt: f.started[n]})
	}
	return pods
}

func (f *fakeCluster) addFilter(name string) {
	f.nextID++
	f.filters[name] = f.nextID
}

func (f *fakeCluster) assign(account, filter string) {
	if _, ok := f.filters[filter]; !ok {
		f.addFilter(filter)
	}
	f.rules[account] = filter
}

func (f *fakeCluster) ownTables(pod string, rules map[string]string, filters ...string) {
	t := &fakeTables{filters: make(map[string]uint64), rules: rules}
	for _, filter := range rules {
		filters = append(filters, filter)
	}
	for _, filter := range filters {
		if _, ok := t.filters[filter]; !ok {
			f.nextID++
			t.filters[filter] = f.nextID
		}
	}
	f.own[pod] = t
}

func (f *fakeCluster) syncAll() {
	for _, p := range f.names {
		f.mem[p] = copyRules(f.rules)
	}
}

func (f *fakeCluster) recordAll(wanted []Rule) map[string]PodState {
	rec := make(map[string]PodState)
	for _, p := range f.names {
		rec[p] = PodState{RulesHash: RulesHash(wanted), StartedAt: new(f.started[p])}
	}
	return rec
}

func (f *fakeCluster) writes() []string {
	return f.log
}

func (f *fakeCluster) Connect(_ context.Context, pod string) (Node, error) {
	if f.unreachable[pod] {
		return nil, errors.Errorf("%s unreachable", pod)
	}
	return &fakeNode{f: f, pod: pod}, nil
}

type fakeTables struct {
	filters map[string]uint64
	rules   map[string]string
}

type fakeNode struct {
	f   *fakeCluster
	pod string
}

func (n *fakeNode) write(call string) {
	n.f.log = append(n.f.log, n.pod+":"+call)
}

func (n *fakeNode) Version() (string, error) { return "8.0.46-37.1", nil }

func (n *fakeNode) AuditInstalled(context.Context) (bool, error) {
	return !n.f.notActive[n.pod], nil
}

func (n *fakeNode) AuditTablesExist(context.Context) (bool, error) {
	return !n.f.noTables, nil
}

func (n *fakeNode) LegacyAuditPluginActive(context.Context) (bool, error) { return false, nil }

func (n *fakeNode) AuditFilters(ctx context.Context) (map[string]uint64, error) {
	n.f.reads = append(n.f.reads, n.pod+":filters")
	if n.f.noTables {
		return nil, errors.New("Table 'mysql.audit_log_filter' doesn't exist")
	}
	if n.pod == n.f.names[0] {
		n.f.filtersReads++
		if n.f.filtersReads == n.f.failFiltersAt {
			return nil, errors.New("Lost connection to MySQL server during query")
		}
	}
	return n.filters(), nil
}

func (n *fakeNode) filters() map[string]uint64 {
	filters := n.f.filters
	if t := n.f.own[n.pod]; t != nil {
		filters = t.filters
	}
	out := make(map[string]uint64, len(filters))
	for k, v := range filters {
		out[k] = v
	}
	return out
}

func (n *fakeNode) AuditRules(context.Context) ([]queries.AuditRule, error) {
	n.f.reads = append(n.f.reads, n.pod+":rules")
	if n.f.noTables {
		return nil, errors.New("Table 'mysql.audit_log_user' doesn't exist")
	}
	return n.rules(), nil
}

func (n *fakeNode) AuditTablesSynced(context.Context) (map[string]uint64, []queries.AuditRule, error) {
	n.f.reads = append(n.f.reads, n.pod+":synced_tables")
	if n.pod == n.f.names[0] {
		n.f.syncedReads++
		if n.f.syncedReads == n.f.failSyncedAt {
			return nil, nil, errors.New("Lost connection to MySQL server during query")
		}
	}
	return n.filters(), n.rules(), nil
}

func (n *fakeNode) rules() []queries.AuditRule {
	rules := n.f.rules
	if t := n.f.own[n.pod]; t != nil {
		rules = t.rules
	}
	accounts := make([]string, 0, len(rules))
	for a := range rules {
		accounts = append(accounts, a)
	}
	sort.Strings(accounts)
	var out []queries.AuditRule
	for _, a := range accounts {
		user, host := "%", "%"
		if a != "%" {
			user, host, _ = strings.Cut(a, "@")
		}
		out = append(out, queries.AuditRule{User: user, Host: host, Filter: rules[a]})
	}
	return out
}

func (n *fakeNode) AuditSetFilter(_ context.Context, name, _ string) error {
	n.write(fmt.Sprintf("set_filter(%s)", name))
	if n.f.setFilterErr != nil {
		return n.f.setFilterErr
	}
	if n.f.failFilter[name] {
		return &queries.AuditRefusedError{Call: "audit_log_filter_set_filter(" + name + ")", Answer: "ERROR: JSON parsing error."}
	}
	n.f.addFilter(name)
	return nil
}

func (n *fakeNode) AuditRemoveFilter(_ context.Context, name string) error {
	n.write(fmt.Sprintf("remove_filter(%s)", name))
	delete(n.f.filters, name)
	return nil
}

func (n *fakeNode) AuditSetUser(_ context.Context, account, filter string) error {
	n.write(fmt.Sprintf("set_user(%s,%s)", account, filter))
	if err := n.f.setUserErr[account]; err != nil {
		return err
	}
	if n.f.failUser[account] {
		return &queries.AuditRefusedError{Call: "audit_log_filter_set_user(" + account + ", " + filter + ")", Answer: "ERROR: Wrong argument format."}
	}
	n.f.rules[account] = filter
	n.f.mem[n.pod][account] = filter
	return nil
}

func (n *fakeNode) AuditRemoveUser(_ context.Context, account string) error {
	n.write(fmt.Sprintf("remove_user(%s)", account))
	if n.f.failRemove[account] {
		return errors.New("ERROR: Failed to remove user from users table")
	}
	delete(n.f.rules, account)
	delete(n.f.mem[n.pod], account)
	return nil
}

func (n *fakeNode) AuditFlush(context.Context) error {
	n.write("flush")
	n.f.mem[n.pod] = copyRules(n.f.rules)
	return nil
}

func (n *fakeNode) AuditRotate(context.Context) error {
	if n.f.failRotate[n.pod] {
		return errors.New("i/o timeout")
	}
	n.write("rotate")
	return nil
}

func (n *fakeNode) AuditSessionFilterID(context.Context) (uint64, error) {
	if n.f.failSession[n.pod] {
		return 0, errors.New("i/o timeout")
	}
	mem := n.f.mem[n.pod]
	filter, ok := mem[n.f.account]
	if !ok {
		filter, ok = mem["%"]
	}
	if !ok {
		return 0, nil
	}
	return n.f.filters[filter], nil
}

func (n *fakeNode) Close() error { return nil }

func copyRules(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func noopBeforeAssign(context.Context) error {
	return nil
}

func defaultRules(t *testing.T) []Rule {
	t.Helper()
	rules, err := WantedRules(&api.AuditLogSpec{Enabled: true})
	require.NoError(t, err)
	return rules
}

func specRules(t *testing.T, spec *api.AuditLogSpec) []Rule {
	t.Helper()
	spec.Enabled = true
	rules, err := WantedRules(spec)
	require.NoError(t, err)
	return rules
}

func enabledFake(t *testing.T, wanted []Rule) (*fakeCluster, map[string]PodState) {
	t.Helper()
	f := newFake("p0", "p1", "p2")
	for _, r := range wanted {
		f.assign(r.User, r.Filter)
	}
	f.syncAll()
	return f, f.recordAll(wanted)
}

const defaultName = "percona_operator_audit_default_v1"

func TestApply_FreshEnable(t *testing.T) {
	ctx := t.Context()
	f := newFake("p0", "p1", "p2")
	res, err := Apply(ctx, f, Input{Pods: f.pods(), Wanted: defaultRules(t), Rotate: true, Account: "operator@%", BeforeAssign: noopBeforeAssign})
	require.NoError(t, err)
	assert.Equal(t, []string{
		"p0:set_filter(" + defaultName + ")",
		"p0:rotate", "p1:rotate", "p2:rotate",
		"p0:set_user(%," + defaultName + ")",
		"p1:flush", "p2:flush",
	}, f.writes())
	assert.EqualValues(t, 3, res.Ready)
	for _, p := range f.names {
		assert.Equal(t, RulesHash(defaultRules(t)), res.Pods[p].RulesHash, p)
		assert.Equal(t, f.started[p], *res.Pods[p].StartedAt, p)
	}
	assert.Empty(t, res.Replaced)
}

func TestApply_ReplacesHandMadeDefault(t *testing.T) {
	ctx := t.Context()
	f := newFake("p0", "p1", "p2")
	f.assign("%", "log_all")
	f.syncAll()

	res, err := Apply(ctx, f, Input{Pods: f.pods(), Wanted: defaultRules(t), Rotate: true, Account: "operator@%", BeforeAssign: noopBeforeAssign})
	require.NoError(t, err)
	assert.Equal(t, []string{"% -> log_all"}, res.Replaced)
	assert.NotContains(t, f.writes(), "p0:remove_filter(log_all)")
	assert.Contains(t, f.filters, "log_all")
	assert.Equal(t, map[string]string{"%": defaultName}, f.rules)
	assert.EqualValues(t, 3, res.Ready)
}

func TestApply_RemovesHandMadeAccountRule(t *testing.T) {
	ctx := t.Context()
	f := newFake("p0", "p1", "p2")
	f.assign("app@%", "mine")
	f.syncAll()

	res, err := Apply(ctx, f, Input{Pods: f.pods(), Wanted: defaultRules(t), Rotate: true, Account: "operator@%", BeforeAssign: noopBeforeAssign})
	require.NoError(t, err)
	assert.Equal(t, []string{
		"p0:set_filter(" + defaultName + ")",
		"p0:rotate", "p1:rotate", "p2:rotate",
		"p0:set_user(%," + defaultName + ")",
		"p0:remove_user(app@%)",
		"p1:flush", "p2:flush",
	}, f.writes())
	assert.Equal(t, []string{"app@% -> mine"}, res.Replaced)
	assert.Contains(t, f.filters, "mine")
}

func TestApply_NothingToDoWritesNothing(t *testing.T) {
	ctx := t.Context()
	wanted := defaultRules(t)
	f, rec := enabledFake(t, wanted)

	res, err := Apply(ctx, f, Input{Pods: f.pods(), Wanted: wanted, Recorded: rec, Account: "operator@%", BeforeAssign: noopBeforeAssign})
	require.NoError(t, err)
	assert.Empty(t, f.writes())
	assert.EqualValues(t, 3, res.Ready)
}

func TestApply_ReturnedPodGetsOneFlush(t *testing.T) {
	ctx := t.Context()
	wanted := defaultRules(t)
	f, rec := enabledFake(t, wanted)
	delete(rec, "p2")

	res, err := Apply(ctx, f, Input{Pods: f.pods(), Wanted: wanted, Recorded: rec, Account: "operator@%", BeforeAssign: noopBeforeAssign})
	require.NoError(t, err)
	assert.Equal(t, []string{"p2:flush"}, f.writes())
	assert.EqualValues(t, 3, res.Ready)
}

func TestApply_RestartedPodWithRecordIsNotFlushed(t *testing.T) {
	ctx := t.Context()
	wanted := defaultRules(t)
	f, rec := enabledFake(t, wanted)
	f.started["p1"] = metav1.NewTime(time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC))

	res, err := Apply(ctx, f, Input{Pods: f.pods(), Wanted: wanted, Recorded: rec, Account: "operator@%", BeforeAssign: noopBeforeAssign})
	require.NoError(t, err)
	assert.Empty(t, f.writes())
	assert.Equal(t, f.started["p1"], *res.Pods["p1"].StartedAt)
	assert.EqualValues(t, 3, res.Ready)
}

func TestApply_PodThatIsNotReadyKeepsItsRecord(t *testing.T) {
	ctx := t.Context()
	wanted := defaultRules(t)
	f, rec := enabledFake(t, wanted)
	absent := rec["p2"]
	f.names = []string{"p0", "p1"}

	res, err := Apply(ctx, f, Input{Pods: f.pods(), Wanted: wanted, Recorded: rec, Account: "operator@%", BeforeAssign: noopBeforeAssign})
	require.NoError(t, err)
	assert.Empty(t, f.writes())
	assert.EqualValues(t, 2, res.Ready)
	assert.Equal(t, absent, res.Pods["p2"])
}

func TestApply_PodThatIsNotReadyLosesItsRecordWhenTheRulesAreWritten(t *testing.T) {
	ctx := t.Context()
	wanted := defaultRules(t)
	f, rec := enabledFake(t, wanted)
	f.names = []string{"p0", "p1"}
	f.assign("%", "log_all")

	res, err := Apply(ctx, f, Input{Pods: f.pods(), Wanted: wanted, Recorded: rec, Account: "operator@%", BeforeAssign: noopBeforeAssign})
	require.NoError(t, err)
	assert.Equal(t, []string{"p0:set_user(%," + defaultName + ")", "p1:flush"}, f.writes())
	assert.EqualValues(t, 2, res.Ready)
	assert.NotContains(t, res.Pods, "p2")
}

func TestApply_ChangedDefinition(t *testing.T) {
	ctx := t.Context()
	old := specRules(t, &api.AuditLogSpec{Filter: `{"filter":{"log":true}}`})
	f, rec := enabledFake(t, old)
	wanted := specRules(t, &api.AuditLogSpec{Filter: `{"filter":{"log":false}}`})

	res, err := Apply(ctx, f, Input{Pods: f.pods(), Wanted: wanted, Recorded: rec, Account: "operator@%", BeforeAssign: noopBeforeAssign})
	require.NoError(t, err)
	assert.Equal(t, []string{
		"p0:set_filter(" + wanted[0].Filter + ")",
		"p0:set_user(%," + wanted[0].Filter + ")",
		"p1:flush", "p2:flush",
		"p1:remove_filter(" + old[0].Filter + ")",
	}, f.writes())
	assert.Empty(t, res.Replaced)
	assert.EqualValues(t, 3, res.Ready)
}

func TestApply_OldFilterIsRemovedOnAnotherPod(t *testing.T) {
	tests := []struct {
		name    string
		pods    []string
		broken  []string
		remover string
	}{
		{name: "three ready pods", pods: []string{"p0", "p1", "p2"}, remover: "p1"},
		{name: "the second pod cannot take the call", pods: []string{"p0", "p1", "p2"}, broken: []string{"p1"}, remover: "p2"},
		{name: "one ready pod", pods: []string{"p0"}, remover: "p0"},
		{name: "no other pod can take the call", pods: []string{"p0", "p1", "p2"}, broken: []string{"p1", "p2"}, remover: "p0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			old := specRules(t, &api.AuditLogSpec{Filter: `{"filter":{"log":true}}`})
			wanted := specRules(t, &api.AuditLogSpec{Filter: `{"filter":{"log":false}}`})
			f := newFake(tt.pods...)
			for _, r := range old {
				f.assign(r.User, r.Filter)
			}
			f.syncAll()
			for _, p := range tt.broken {
				f.notActive[p] = true
			}

			_, err := Apply(t.Context(), f, Input{Pods: f.pods(), Wanted: wanted, Recorded: f.recordAll(old), Account: "operator@%", BeforeAssign: noopBeforeAssign})

			require.NoError(t, err)
			var removals []string
			for _, w := range f.writes() {
				if strings.Contains(w, "remove_filter") {
					removals = append(removals, w)
				}
			}
			assert.Equal(t, []string{tt.remover + ":remove_filter(" + old[0].Filter + ")"}, removals)
			assert.NotContains(t, f.filters, old[0].Filter)
		})
	}
}

func TestApply_RefusedDefinitionChangesNothing(t *testing.T) {
	ctx := t.Context()
	f := newFake("p0", "p1", "p2")
	wanted := defaultRules(t)
	f.failFilter[defaultName] = true

	_, err := Apply(ctx, f, Input{Pods: f.pods(), Wanted: wanted, Rotate: true, Account: "operator@%", BeforeAssign: noopBeforeAssign})
	var defErr *DefinitionError
	require.True(t, errors.As(err, &defErr))
	assert.Equal(t, "filter", defErr.Entry)
	assert.Contains(t, defErr.Error(), "JSON parsing error")
	assert.Equal(t, []string{"p0:set_filter(" + defaultName + ")"}, f.writes())
}

func TestApply_RefusedUserKeepsPreviousRules(t *testing.T) {
	ctx := t.Context()
	wanted := defaultRules(t)
	f, rec := enabledFake(t, wanted)
	f.assign("app@%", "mine")
	f.syncAll()
	newWanted := specRules(t, &api.AuditLogSpec{UserFilters: []api.AuditLogUserFilter{{User: "bad@localhost", Filter: `{"filter":{"log":true}}`}}})
	f.failUser["bad@localhost"] = true

	_, err := Apply(ctx, f, Input{Pods: f.pods(), Wanted: newWanted, Recorded: rec, Account: "operator@%", BeforeAssign: noopBeforeAssign})
	var ruleErr *RuleError
	require.True(t, errors.As(err, &ruleErr))
	assert.Equal(t, "bad@localhost", ruleErr.User)
	assert.Contains(t, ruleErr.Error(), "Wrong argument format")
	for _, w := range f.writes() {
		assert.NotContains(t, w, "remove_user")
		assert.NotContains(t, w, "flush")
	}
	assert.Equal(t, map[string]string{"%": defaultName, "app@%": "mine"}, f.rules)
}

func TestApply_TablesThatDifferBetweenPodsAreNotWritten(t *testing.T) {
	const unused = "percona_operator_audit_0badc0de"
	tests := []struct {
		name   string
		setup  func(t *testing.T) (*fakeCluster, map[string]PodState)
		rotate bool
		want   []string
	}{
		{
			name: "a hand-made rule on the first pod only",
			setup: func(*testing.T) (*fakeCluster, map[string]PodState) {
				f := newFake("p0", "p1", "p2")
				f.assign("%", "log_all")
				f.ownTables("p1", nil)
				f.ownTables("p2", nil)
				return f, nil
			},
			rotate: true,
			want:   []string{"p1", "p2"},
		},
		{
			name: "a hand-made rule on another pod only",
			setup: func(*testing.T) (*fakeCluster, map[string]PodState) {
				f := newFake("p0", "p1", "p2")
				f.ownTables("p1", map[string]string{"%": "log_all"})
				return f, nil
			},
			rotate: true,
			want:   []string{"p1"},
		},
		{
			name: "the same filters and one more rule on a pod",
			setup: func(*testing.T) (*fakeCluster, map[string]PodState) {
				f := newFake("p0", "p1", "p2")
				f.assign("%", "log_all")
				f.ownTables("p2", map[string]string{"%": "log_all", "app@%": "log_all"})
				return f, nil
			},
			rotate: true,
			want:   []string{"p2"},
		},
		{
			name: "the same filters and rules with another filter id on a pod",
			setup: func(*testing.T) (*fakeCluster, map[string]PodState) {
				f := newFake("p0", "p1", "p2")
				f.assign("%", "log_all")
				f.ownTables("p2", map[string]string{"%": "log_all"})
				return f, nil
			},
			rotate: true,
			want:   []string{"p2"},
		},
		{
			name: "only an unused operator filter is left to remove",
			setup: func(t *testing.T) (*fakeCluster, map[string]PodState) {
				f, rec := enabledFake(t, defaultRules(t))
				f.addFilter(unused)
				f.ownTables("p2", map[string]string{"%": defaultName})
				return f, rec
			},
			want: []string{"p2"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, rec := tt.setup(t)
			before := func(context.Context) error {
				f.log = append(f.log, "before_assign")
				return nil
			}

			_, err := Apply(t.Context(), f, Input{Pods: f.pods(), Wanted: defaultRules(t), Recorded: rec, Rotate: tt.rotate, Account: "operator@%", BeforeAssign: before})

			var diff *TablesDifferError
			require.True(t, errors.As(err, &diff), "got %v", err)
			assert.Equal(t, "p0", diff.First)
			assert.Equal(t, tt.want, diff.Pods)
			assert.Empty(t, f.writes())
		})
	}
}

func TestApply_OtherPodsAreComparedWithACausalRead(t *testing.T) {
	f := newFake("p0", "p1", "p2")

	_, err := Apply(t.Context(), f, Input{Pods: f.pods(), Wanted: defaultRules(t), Rotate: true, Account: "operator@%", BeforeAssign: noopBeforeAssign})
	require.NoError(t, err)

	for _, p := range []string{"p1", "p2"} {
		assert.Contains(t, f.reads, p+":synced_tables")
		assert.NotContains(t, f.reads, p+":filters")
		assert.NotContains(t, f.reads, p+":rules")
	}
}

func TestApply_PodThatCannotBeReadPostponesEveryWrite(t *testing.T) {
	ctx := t.Context()
	old := specRules(t, &api.AuditLogSpec{Filter: `{"filter":{"log":true}}`})
	f, rec := enabledFake(t, old)
	wanted := specRules(t, &api.AuditLogSpec{Filter: `{"filter":{"log":false}}`})
	f.unreachable["p2"] = true

	_, err := Apply(ctx, f, Input{Pods: f.pods(), Wanted: wanted, Recorded: rec, Account: "operator@%", BeforeAssign: noopBeforeAssign})
	require.EqualError(t, err, "compare audit tables with p2: p2 unreachable")
	var diff *TablesDifferError
	assert.False(t, errors.As(err, &diff), "a pod that cannot be read is not reported as different")
	var readErr *ReadError
	assert.False(t, errors.As(err, &readErr), "the first pod was read")
	assert.Empty(t, f.writes())

	f.unreachable["p2"] = false
	res, err := Apply(ctx, f, Input{Pods: f.pods(), Wanted: wanted, Recorded: rec, Account: "operator@%", BeforeAssign: noopBeforeAssign})
	require.NoError(t, err)
	assert.Equal(t, []string{
		"p0:set_filter(" + wanted[0].Filter + ")",
		"p0:set_user(%," + wanted[0].Filter + ")",
		"p1:flush", "p2:flush",
		"p1:remove_filter(" + old[0].Filter + ")",
	}, f.writes())
	assert.EqualValues(t, 3, res.Ready)
}

func TestApply_UnreachablePodIsRetriedAlone(t *testing.T) {
	ctx := t.Context()
	wanted := defaultRules(t)
	f, rec := enabledFake(t, wanted)
	delete(rec, "p2")
	f.unreachable["p2"] = true

	res, err := Apply(ctx, f, Input{Pods: f.pods(), Wanted: wanted, Recorded: rec, Account: "operator@%", BeforeAssign: noopBeforeAssign})
	require.NoError(t, err)
	assert.EqualValues(t, 2, res.Ready)
	assert.NotContains(t, res.Pods, "p2")

	f.unreachable["p2"] = false
	f.log = nil
	res, err = Apply(ctx, f, Input{Pods: f.pods(), Wanted: wanted, Recorded: res.Pods, Account: "operator@%", BeforeAssign: noopBeforeAssign})
	require.NoError(t, err)
	assert.Equal(t, []string{"p2:flush"}, f.writes())
	assert.EqualValues(t, 3, res.Ready)
}

func TestApply_EnableStopsBeforeFlagWhenPodNotRotated(t *testing.T) {
	ctx := t.Context()
	f := newFake("p0", "p1", "p2")
	wanted := defaultRules(t)
	f.failRotate["p2"] = true
	before := func(context.Context) error {
		f.log = append(f.log, "before_assign")
		return nil
	}

	_, err := Apply(ctx, f, Input{Pods: f.pods(), Wanted: wanted, Rotate: true, Account: "operator@%", BeforeAssign: before})
	require.ErrorContains(t, err, "audit file not rotated on p2")
	assert.Equal(t, []string{
		"p0:set_filter(" + defaultName + ")",
		"p0:rotate", "p1:rotate",
	}, f.writes())
	assert.Empty(t, f.rules)

	f.failRotate["p2"] = false
	f.log = nil
	res, err := Apply(ctx, f, Input{Pods: f.pods(), Wanted: wanted, Rotate: true, Account: "operator@%", BeforeAssign: before})
	require.NoError(t, err)
	assert.Equal(t, []string{
		"p0:rotate", "p1:rotate", "p2:rotate",
		"before_assign",
		"p0:set_user(%," + defaultName + ")",
		"p1:flush", "p2:flush",
	}, f.writes())
	assert.EqualValues(t, 3, res.Ready)
}

func TestApply_FailedRotationReportsThePodsThatWereRotated(t *testing.T) {
	ctx := t.Context()
	f := newFake("p0", "p1", "p2")
	f.failRotate["p1"] = true

	res, err := Apply(ctx, f, Input{Pods: f.pods(), Wanted: defaultRules(t), Rotate: true, Account: "operator@%", BeforeAssign: noopBeforeAssign})
	require.ErrorContains(t, err, "audit file not rotated on p1")
	assert.Equal(t, []string{"p0", "p2"}, res.Rotated)
}

func TestApply_PodRotatedInAnEarlierPassIsNotRotatedAgain(t *testing.T) {
	ctx := t.Context()
	f := newFake("p0", "p1", "p2")
	rec := map[string]PodState{"p0": {Rotated: true}, "p2": {Rotated: true}}

	res, err := Apply(ctx, f, Input{Pods: f.pods(), Wanted: defaultRules(t), Recorded: rec, Rotate: true, Account: "operator@%", BeforeAssign: noopBeforeAssign})
	require.NoError(t, err)
	assert.Equal(t, []string{
		"p0:set_filter(" + defaultName + ")",
		"p1:rotate",
		"p0:set_user(%," + defaultName + ")",
		"p1:flush", "p2:flush",
	}, f.writes())
	assert.Equal(t, []string{"p1"}, res.Rotated)
	assert.EqualValues(t, 3, res.Ready)
	for _, p := range f.names {
		assert.False(t, res.Pods[p].Rotated, p)
	}
}

func TestApply_TablesRightButPodsNotFlushed(t *testing.T) {
	ctx := t.Context()
	wanted := defaultRules(t)
	f, rec := enabledFake(t, wanted)
	f.mem["p1"] = map[string]string{}
	f.mem["p2"] = map[string]string{}
	rec["p1"] = PodState{RulesHash: "old", StartedAt: rec["p1"].StartedAt}
	rec["p2"] = PodState{RulesHash: "old", StartedAt: rec["p2"].StartedAt}

	res, err := Apply(ctx, f, Input{Pods: f.pods(), Wanted: wanted, Recorded: rec, Account: "operator@%", BeforeAssign: noopBeforeAssign})
	require.NoError(t, err)
	assert.Equal(t, []string{"p1:flush", "p2:flush"}, f.writes())
	assert.EqualValues(t, 3, res.Ready)
}

func TestApply_DriftIsPutBack(t *testing.T) {
	ctx := t.Context()
	wanted := defaultRules(t)
	f, rec := enabledFake(t, wanted)
	f.assign("%", "log_all")
	f.mem["p1"]["%"] = "log_all"

	res, err := Apply(ctx, f, Input{Pods: f.pods(), Wanted: wanted, Recorded: rec, Account: "operator@%", BeforeAssign: noopBeforeAssign})
	require.NoError(t, err)
	assert.Equal(t, []string{
		"p0:set_user(%," + defaultName + ")",
		"p1:flush", "p2:flush",
	}, f.writes())
	assert.Equal(t, []string{"% -> log_all"}, res.Replaced)
	assert.EqualValues(t, 3, res.Ready)
}

func TestApply_ProbeMismatchFlushesOnce(t *testing.T) {
	ctx := t.Context()
	wanted := defaultRules(t)
	f, rec := enabledFake(t, wanted)
	f.mem["p1"] = map[string]string{}

	res, err := Apply(ctx, f, Input{Pods: f.pods(), Wanted: wanted, Recorded: rec, Account: "operator@%", BeforeAssign: noopBeforeAssign})
	require.NoError(t, err)
	assert.Equal(t, []string{"p1:flush"}, f.writes())
	assert.EqualValues(t, 3, res.Ready)
}

func TestApply_ProbeReadErrorDoesNotFlush(t *testing.T) {
	ctx := t.Context()
	wanted := defaultRules(t)
	f, rec := enabledFake(t, wanted)
	f.failSession["p1"] = true

	res, err := Apply(ctx, f, Input{Pods: f.pods(), Wanted: wanted, Recorded: rec, Account: "operator@%", BeforeAssign: noopBeforeAssign})
	require.NoError(t, err)
	assert.Empty(t, f.writes())
	assert.EqualValues(t, 2, res.Ready)
	require.Len(t, res.Pending, 1)
	assert.Contains(t, res.Pending[0], "p1: read session filter")
}

func TestApply_PodWhoseSessionFilterCouldNotBeReadKeepsItsRecord(t *testing.T) {
	ctx := t.Context()
	wanted := defaultRules(t)
	f, rec := enabledFake(t, wanted)
	f.failSession["p1"] = true

	res, err := Apply(ctx, f, Input{Pods: f.pods(), Wanted: wanted, Recorded: rec, Account: "operator@%", BeforeAssign: noopBeforeAssign})
	require.NoError(t, err)
	assert.EqualValues(t, 2, res.Ready)
	assert.Equal(t, RulesHash(wanted), res.Pods["p1"].RulesHash)

	f.failSession["p1"] = false
	res, err = Apply(ctx, f, Input{Pods: f.pods(), Wanted: wanted, Recorded: res.Pods, Account: "operator@%", BeforeAssign: noopBeforeAssign})
	require.NoError(t, err)
	assert.Empty(t, f.writes())
	assert.EqualValues(t, 3, res.Ready)
}

func TestApply_ProbeUsesOperatorAccountRule(t *testing.T) {
	ctx := t.Context()
	f := newFake("p0", "p1", "p2")
	wanted := specRules(t, &api.AuditLogSpec{UserFilters: []api.AuditLogUserFilter{{User: "operator@%", Filter: `{"filter":{"log":false}}`}}})

	res, err := Apply(ctx, f, Input{Pods: f.pods(), Wanted: wanted, Rotate: true, Account: "operator@%", BeforeAssign: noopBeforeAssign})
	require.NoError(t, err)
	assert.EqualValues(t, 3, res.Ready)
	flushes := 0
	for _, w := range f.writes() {
		if strings.HasSuffix(w, ":flush") {
			flushes++
		}
	}
	assert.Equal(t, 2, flushes)
}

func TestApply_BeforeAssignRunsAfterRotationBeforeAssign(t *testing.T) {
	ctx := t.Context()
	f := newFake("p0", "p1", "p2")
	before := func(context.Context) error {
		f.log = append(f.log, "before_assign")
		return nil
	}

	_, err := Apply(ctx, f, Input{Pods: f.pods(), Wanted: defaultRules(t), Rotate: true, Account: "operator@%", BeforeAssign: before})
	require.NoError(t, err)
	assert.Equal(t, []string{
		"p0:set_filter(" + defaultName + ")",
		"p0:rotate", "p1:rotate", "p2:rotate",
		"before_assign",
		"p0:set_user(%," + defaultName + ")",
		"p1:flush", "p2:flush",
	}, f.writes())
}

func TestApply_BeforeAssignErrorStopsBeforeAssign(t *testing.T) {
	ctx := t.Context()
	f := newFake("p0", "p1", "p2")
	before := func(context.Context) error { return errors.New("flag not written") }

	res, err := Apply(ctx, f, Input{Pods: f.pods(), Wanted: defaultRules(t), Rotate: true, Account: "operator@%", BeforeAssign: before})
	require.EqualError(t, err, "before assign: flag not written")
	for _, w := range f.writes() {
		assert.NotContains(t, w, "set_user")
	}
	assert.Equal(t, f.names, res.Rotated)
}

func TestApply_RotateWithNothingElseToDo(t *testing.T) {
	ctx := t.Context()
	wanted := defaultRules(t)
	f, rec := enabledFake(t, wanted)
	called := false
	before := func(context.Context) error {
		called = true
		return nil
	}

	res, err := Apply(ctx, f, Input{Pods: f.pods(), Wanted: wanted, Recorded: rec, Rotate: true, Account: "operator@%", BeforeAssign: before})
	require.NoError(t, err)
	assert.Equal(t, []string{"p0:rotate", "p1:rotate", "p2:rotate"}, f.writes())
	assert.True(t, called)
	assert.EqualValues(t, 3, res.Ready)
}

func TestRemove_OnlyOperatorRows(t *testing.T) {
	ctx := t.Context()
	wanted := defaultRules(t)
	f, _ := enabledFake(t, wanted)
	f.assign("app@%", "mine")
	f.syncAll()

	foreign, err := Remove(ctx, f, f.pods())
	require.NoError(t, err)
	assert.Equal(t, []string{"app@% -> mine"}, foreign)
	assert.Equal(t, []string{
		"p0:remove_user(%)",
		"p0:flush", "p1:flush", "p2:flush",
		"p0:remove_filter(" + defaultName + ")",
	}, f.writes())
	assert.Equal(t, map[string]string{"app@%": "mine"}, f.rules)
	assert.Contains(t, f.filters, "mine")
}

func TestRemove_KeepsTheFiltersWhileAPodIsNotFlushed(t *testing.T) {
	ctx := t.Context()
	f, _ := enabledFake(t, defaultRules(t))
	f.unreachable["p2"] = true

	_, err := Remove(ctx, f, f.pods())
	require.EqualError(t, err, "flush p2: p2 unreachable")
	assert.Contains(t, f.filters, defaultName)

	f.unreachable["p2"] = false
	f.log = nil
	_, err = Remove(ctx, f, f.pods())
	require.NoError(t, err)
	assert.Equal(t, []string{
		"p0:flush", "p1:flush", "p2:flush",
		"p0:remove_filter(" + defaultName + ")",
	}, f.writes())
}

func TestRemove_RefusesWhileThePluginIsNotActive(t *testing.T) {
	ctx := t.Context()
	f, _ := enabledFake(t, defaultRules(t))
	f.notActive["p0"] = true

	_, err := Remove(ctx, f, f.pods())
	require.EqualError(t, err, "p0: audit_log_filter is not active")
	assert.Empty(t, f.writes())
	assert.Contains(t, f.rules, "%")
	assert.Contains(t, f.filters, defaultName)
}

func TestOperatorRowsPresent(t *testing.T) {
	ctx := t.Context()
	tests := []struct {
		name  string
		setup func(f *fakeCluster)
		want  bool
	}{
		{"nothing", func(*fakeCluster) {}, false},
		{"foreign rule only", func(f *fakeCluster) { f.assign("app@%", "mine") }, false},
		{"operator rule", func(f *fakeCluster) { f.assign("%", defaultName) }, true},
		{"unassigned operator filter", func(f *fakeCluster) { f.addFilter(defaultName) }, true},
		{"operator rule, plugin not active", func(f *fakeCluster) {
			f.assign("%", defaultName)
			f.notActive["p0"] = true
		}, true},
		{"no audit tables", func(f *fakeCluster) { f.noTables = true }, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFake("p0")
			tt.setup(f)
			n, err := f.Connect(ctx, "p0")
			require.NoError(t, err)
			got, err := OperatorRowsPresent(ctx, n)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestApply_RefusedUserRollsBackEarlierAssignments(t *testing.T) {
	ctx := t.Context()
	old := specRules(t, &api.AuditLogSpec{Filter: `{"filter":{"log":true}}`})
	f, rec := enabledFake(t, old)
	wanted := specRules(t, &api.AuditLogSpec{
		Filter:      `{"filter":{"log":false}}`,
		UserFilters: []api.AuditLogUserFilter{{User: "bad@localhost", Filter: `{"filter":{"log":true}}`}},
	})
	f.failUser["bad@localhost"] = true

	_, err := Apply(ctx, f, Input{Pods: f.pods(), Wanted: wanted, Recorded: rec, Account: "operator@%", BeforeAssign: noopBeforeAssign})
	var ruleErr *RuleError
	require.True(t, errors.As(err, &ruleErr))
	assert.Equal(t, "bad@localhost", ruleErr.User)

	before := map[string]string{"%": old[0].Filter}
	assert.Equal(t, before, f.rules)
	for _, p := range []string{"p0", "p1", "p2"} {
		assert.Equal(t, before, f.mem[p], p)
	}
}

func TestApply_RefusedUserWithAFailedRollbackIsStillARuleError(t *testing.T) {
	ctx := t.Context()
	f := newFake("p0", "p1", "p2")
	wanted := specRules(t, &api.AuditLogSpec{UserFilters: []api.AuditLogUserFilter{{User: "bad@localhost", Filter: `{"filter":{"log":true}}`}}})
	f.failUser["bad@localhost"] = true
	f.failRemove["%"] = true

	_, err := Apply(ctx, f, Input{Pods: f.pods(), Wanted: wanted, Rotate: true, Account: "operator@%", BeforeAssign: noopBeforeAssign})
	var ruleErr *RuleError
	require.True(t, errors.As(err, &ruleErr))
	assert.Equal(t, "bad@localhost", ruleErr.User)
	assert.Contains(t, err.Error(), "roll back")
}

func TestApply_RefusedUserOnFirstEnableLeavesNoRule(t *testing.T) {
	ctx := t.Context()
	f := newFake("p0", "p1", "p2")
	wanted := specRules(t, &api.AuditLogSpec{
		UserFilters: []api.AuditLogUserFilter{{User: "bad@localhost", Filter: `{"filter":{"log":true}}`}},
	})
	f.failUser["bad@localhost"] = true

	_, err := Apply(ctx, f, Input{Pods: f.pods(), Wanted: wanted, Rotate: true, Account: "operator@%", BeforeAssign: noopBeforeAssign})
	var ruleErr *RuleError
	require.True(t, errors.As(err, &ruleErr))
	assert.Empty(t, f.rules)
	assert.Empty(t, f.mem["p0"])
}

func TestApply_FilterCallThatFailedWithoutAnAnswerIsNotADefinitionError(t *testing.T) {
	ctx := t.Context()
	f := newFake("p0", "p1", "p2")
	f.setFilterErr = errors.New("invalid connection")

	_, err := Apply(ctx, f, Input{Pods: f.pods(), Wanted: defaultRules(t), Rotate: true, Account: "operator@%", BeforeAssign: noopBeforeAssign})
	require.ErrorContains(t, err, "invalid connection")
	var defErr *DefinitionError
	assert.False(t, errors.As(err, &defErr))
}

func TestApply_UserCallThatFailedWithoutAnAnswerIsNotARuleError(t *testing.T) {
	ctx := t.Context()
	old := specRules(t, &api.AuditLogSpec{Filter: `{"filter":{"log":true}}`})
	f, rec := enabledFake(t, old)
	wanted := specRules(t, &api.AuditLogSpec{
		Filter:      `{"filter":{"log":false}}`,
		UserFilters: []api.AuditLogUserFilter{{User: "app@localhost", Filter: `{"filter":{"log":true}}`}},
	})
	f.setUserErr["app@localhost"] = errors.New("invalid connection")

	_, err := Apply(ctx, f, Input{Pods: f.pods(), Wanted: wanted, Recorded: rec, Account: "operator@%", BeforeAssign: noopBeforeAssign})
	require.ErrorContains(t, err, "invalid connection")
	var ruleErr *RuleError
	assert.False(t, errors.As(err, &ruleErr))
	assert.Equal(t, map[string]string{"%": old[0].Filter}, f.rules)
}

func TestApply_UserCallThatFailedWithoutAnAnswerAndAFailedRollbackIsNotARuleError(t *testing.T) {
	ctx := t.Context()
	f := newFake("p0", "p1", "p2")
	wanted := specRules(t, &api.AuditLogSpec{UserFilters: []api.AuditLogUserFilter{{User: "app@localhost", Filter: `{"filter":{"log":true}}`}}})
	f.setUserErr["app@localhost"] = errors.New("invalid connection")
	f.failRemove["%"] = true

	_, err := Apply(ctx, f, Input{Pods: f.pods(), Wanted: wanted, Rotate: true, Account: "operator@%", BeforeAssign: noopBeforeAssign})
	require.ErrorContains(t, err, "invalid connection")
	assert.Contains(t, err.Error(), "roll back")
	var ruleErr *RuleError
	assert.False(t, errors.As(err, &ruleErr))
}

func TestApply_ReplacedIsReturnedWhenRemovalFails(t *testing.T) {
	ctx := t.Context()
	f := newFake("p0", "p1", "p2")
	f.assign("%", "mine")
	f.assign("app@%", "mine_app")
	f.syncAll()
	f.failRemove["app@%"] = true

	res, err := Apply(ctx, f, Input{Pods: f.pods(), Wanted: defaultRules(t), Account: "operator@%", BeforeAssign: noopBeforeAssign})
	require.ErrorContains(t, err, "remove rule for app@%")
	assert.Contains(t, res.Replaced, "% -> mine")
}

func TestApply_ReplacedIsReturnedWhenReadAfterAssignFails(t *testing.T) {
	ctx := t.Context()
	f := newFake("p0", "p1", "p2")
	f.assign("%", "mine")
	f.syncAll()
	f.failFiltersAt = 1

	res, err := Apply(ctx, f, Input{Pods: f.pods(), Wanted: defaultRules(t), Account: "operator@%", BeforeAssign: noopBeforeAssign})
	require.ErrorContains(t, err, "read audit filters")
	var readErr *ReadError
	assert.False(t, errors.As(err, &readErr), "the rules were already written")
	assert.Equal(t, defaultName, f.rules["%"])
	assert.Equal(t, []string{"% -> mine"}, res.Replaced)
}

func TestApply_FailedReadInAPassThatWritesNothingIsAReadError(t *testing.T) {
	tests := []struct {
		name    string
		fail    func(f *fakeCluster)
		message string
	}{
		{
			name:    "first pod cannot be reached",
			fail:    func(f *fakeCluster) { f.unreachable["p0"] = true },
			message: "p0 unreachable",
		},
		{
			name:    "tables cannot be read",
			fail:    func(f *fakeCluster) { f.failSyncedAt = 1 },
			message: "read audit tables: Lost connection to MySQL server during query",
		},
		{
			name:    "filters cannot be read before the unused ones are removed",
			fail:    func(f *fakeCluster) { f.failFiltersAt = 1 },
			message: "read audit filters: Lost connection to MySQL server during query",
		},
		{
			name:    "filters cannot be read before the pods are checked",
			fail:    func(f *fakeCluster) { f.failFiltersAt = 2 },
			message: "read audit filters: Lost connection to MySQL server during query",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wanted := defaultRules(t)
			f, rec := enabledFake(t, wanted)
			tt.fail(f)

			_, err := Apply(t.Context(), f, Input{Pods: f.pods(), Wanted: wanted, Recorded: rec, Account: "operator@%", BeforeAssign: noopBeforeAssign})

			var readErr *ReadError
			require.ErrorAs(t, err, &readErr)
			assert.EqualError(t, err, tt.message)
			assert.Empty(t, f.writes())
		})
	}
}

func TestApply_PendingNamesThePodAndTheReason(t *testing.T) {
	ctx := t.Context()
	wanted := defaultRules(t)
	f, rec := enabledFake(t, wanted)
	delete(rec, "p2")
	f.unreachable["p2"] = true

	res, err := Apply(ctx, f, Input{Pods: f.pods(), Wanted: wanted, Recorded: rec, Account: "operator@%", BeforeAssign: noopBeforeAssign})
	require.NoError(t, err)
	require.Len(t, res.Pending, 1)
	assert.Contains(t, res.Pending[0], "p2")
	assert.Contains(t, res.Pending[0], "unreachable")
}

func TestApply_NotRotatedNamesTheReason(t *testing.T) {
	ctx := t.Context()
	f := newFake("p0", "p1", "p2")
	f.failRotate["p2"] = true

	_, err := Apply(ctx, f, Input{Pods: f.pods(), Wanted: defaultRules(t), Rotate: true, Account: "operator@%", BeforeAssign: noopBeforeAssign})
	require.ErrorContains(t, err, "audit file not rotated on p2")
	assert.ErrorContains(t, err, "i/o timeout")
}

func TestApply_EnableMakesNoAuditCallOnPodWhereAuditIsNotActive(t *testing.T) {
	ctx := t.Context()
	f := newFake("p0", "p1", "p2")
	f.notActive["p1"] = true
	before := func(context.Context) error {
		f.log = append(f.log, "before_assign")
		return nil
	}

	_, err := Apply(ctx, f, Input{Pods: f.pods(), Wanted: defaultRules(t), Rotate: true, Account: "operator@%", BeforeAssign: before})
	require.ErrorContains(t, err, "audit file not rotated on p1 (audit_log_filter is not active)")
	assert.Equal(t, []string{
		"p0:set_filter(" + defaultName + ")",
		"p0:rotate", "p2:rotate",
	}, f.writes())
	assert.Empty(t, f.rules)
}

func TestApply_FlushSkipsPodWhereAuditIsNotActive(t *testing.T) {
	ctx := t.Context()
	old := specRules(t, &api.AuditLogSpec{Filter: `{"filter":{"log":true}}`})
	f, rec := enabledFake(t, old)
	wanted := specRules(t, &api.AuditLogSpec{Filter: `{"filter":{"log":false}}`})
	f.notActive["p2"] = true

	res, err := Apply(ctx, f, Input{Pods: f.pods(), Wanted: wanted, Recorded: rec, Account: "operator@%", BeforeAssign: noopBeforeAssign})
	require.NoError(t, err)
	assert.EqualValues(t, 2, res.Ready)
	assert.Equal(t, []string{"p2: flush: audit_log_filter is not active"}, res.Pending)
	for _, w := range f.writes() {
		assert.NotContains(t, w, "p2:")
	}
}
