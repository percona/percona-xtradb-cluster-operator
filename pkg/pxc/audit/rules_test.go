package audit

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	api "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"
)

func TestWantedRules_Default(t *testing.T) {
	rules, err := WantedRules(&api.AuditLogSpec{Enabled: true})
	require.NoError(t, err)
	require.Len(t, rules, 1)
	assert.Equal(t, Rule{User: "%", Filter: "percona_operator_audit_default_v1", Definition: rules[0].Definition}, rules[0])
	assert.True(t, json.Valid([]byte(rules[0].Definition)))
}

func TestWantedRules_DefaultLogsConnectionsAndTableAndUserStatements(t *testing.T) {
	rules, err := WantedRules(&api.AuditLogSpec{Enabled: true})
	require.NoError(t, err)
	require.Len(t, rules, 1)

	assert.Contains(t, rules[0].Definition, `{"name":"connection"}`)
	for _, command := range []string{"create_table", "alter_table", "drop_table", "create_user"} {
		assert.Contains(t, rules[0].Definition, `{"name":"general_sql_command.str","value":"`+command+`"}`)
	}
}

func TestWantedRules_SpecFilterReplacesDefault(t *testing.T) {
	rules, err := WantedRules(&api.AuditLogSpec{Enabled: true, Filter: "{\"filter\": {\"log\": true}}\n"})
	require.NoError(t, err)
	require.Len(t, rules, 1)
	assert.Equal(t, Rule{User: "%", Filter: filterNameOfCompacted(`{"filter":{"log":true}}`), Definition: `{"filter":{"log":true}}`}, rules[0])
}

func TestWantedRules_SameDefinitionSameName(t *testing.T) {
	a, err := WantedRules(&api.AuditLogSpec{Enabled: true, Filter: `{"filter": {"log": true}}`})
	require.NoError(t, err)
	b, err := WantedRules(&api.AuditLogSpec{Enabled: true, Filter: "{\"filter\":\n  {\"log\":true}}"})
	require.NoError(t, err)
	assert.Equal(t, a[0].Filter, b[0].Filter)
	assert.Regexp(t, `^percona_operator_audit_[0-9a-f]{8}$`, a[0].Filter)
}

func TestWantedRules_UserFiltersSortedAfterDefault(t *testing.T) {
	rules, err := WantedRules(&api.AuditLogSpec{
		Enabled: true,
		UserFilters: []api.AuditLogUserFilter{
			{User: "b@%", Filter: `{"filter": {"log": true}}`},
			{User: "a@%", Filter: `{"filter": {"log": false}}`},
		},
	})
	require.NoError(t, err)
	require.Len(t, rules, 3)
	assert.Equal(t, []string{"%", "a@%", "b@%"}, []string{rules[0].User, rules[1].User, rules[2].User})
	assert.Equal(t, `{"filter":{"log":false}}`, rules[1].Definition)
	assert.Equal(t, filterNameOfCompacted(`{"filter":{"log":false}}`), rules[1].Filter)
}

func TestWantedRules_BrokenJSONNamesTheEntry(t *testing.T) {
	tests := []struct {
		name  string
		spec  *api.AuditLogSpec
		entry string
	}{
		{"default filter", &api.AuditLogSpec{Enabled: true, Filter: `{"filter":`}, "filter"},
		{"user filter", &api.AuditLogSpec{Enabled: true, UserFilters: []api.AuditLogUserFilter{{User: "app@%", Filter: `{"filter": {"log": tru}}`}}}, "userFilters[app@%]"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := WantedRules(tt.spec)
			var defErr *DefinitionError
			require.True(t, errors.As(err, &defErr))
			assert.Equal(t, tt.entry, defErr.Entry)
		})
	}
}

func TestWantedRules_AccountsThatDifferOnlyByCaseAreRefused(t *testing.T) {
	_, err := WantedRules(&api.AuditLogSpec{Enabled: true, UserFilters: []api.AuditLogUserFilter{
		{User: "App@%", Filter: `{"filter": {"log": true}}`},
		{User: "app@%", Filter: `{"filter": {"log": false}}`},
	}})
	var defErr *DefinitionError
	require.True(t, errors.As(err, &defErr))
	assert.Contains(t, err.Error(), "App@%")
	assert.Contains(t, err.Error(), "app@%")
}

func TestRulesHash_ChangesWithDefinitionAndUser(t *testing.T) {
	base := []Rule{{User: "%", Filter: "f1", Definition: `{"filter":{"log":true}}`}}
	otherDefinition := []Rule{{User: "%", Filter: "f1", Definition: `{"filter":{"log":false}}`}}
	otherUser := []Rule{{User: "app@%", Filter: "f1", Definition: `{"filter":{"log":true}}`}}
	sameAgain := []Rule{{User: "%", Filter: "f1", Definition: `{"filter":{"log":true}}`}}

	assert.Equal(t, RulesHash(base), RulesHash(sameAgain))
	assert.NotEqual(t, RulesHash(base), RulesHash(otherDefinition))
	assert.NotEqual(t, RulesHash(base), RulesHash(otherUser))
	assert.NotEqual(t, RulesHash(base), RulesHash(nil))
}

func TestIsOperatorFilter(t *testing.T) {
	assert.True(t, IsOperatorFilter(DefaultFilterName))
	assert.True(t, IsOperatorFilter(filterNameOfCompacted(`{"filter":{"log":true}}`)))
	assert.False(t, IsOperatorFilter("log_all"))
}
