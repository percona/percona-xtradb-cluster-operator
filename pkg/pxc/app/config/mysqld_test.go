package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseMySQLd(t *testing.T) {
	tests := map[string]struct {
		parts      []string
		want       MySQLdConfig
		wantErrMsg string
	}{
		"no parts": {
			want: MySQLdConfig{},
		},
		"blank parts are skipped": {
			parts: []string{"", "  \n"},
			want:  MySQLdConfig{},
		},
		"part without a section header is mysqld": {
			parts: []string{"\n# tuned\nmax_connections=100"},
			want:  MySQLdConfig{"max_connections": "100"},
		},
		"only the mysqld section is read": {
			parts: []string{"[client]\nuser=root\n[mysqld]\nmax_connections = 100"},
			want:  MySQLdConfig{"max_connections": "100"},
		},
		"hyphens are normalized": {
			parts: []string{"[mysqld]\nwsrep-provider-options=gcache.size=1G"},
			want:  MySQLdConfig{"wsrep_provider_options": "gcache.size=1G"},
		},
		"semicolons are part of the value": {
			parts: []string{"[mysqld]\nwsrep_provider_options=gcache.size=1G;gcs.fc_limit=72;\nskip_log_bin=x ;y"},
			want:  MySQLdConfig{"wsrep_provider_options": "gcache.size=1G;gcs.fc_limit=72;", "skip_log_bin": "x ;y"},
		},
		"hash starts a comment": {
			parts: []string{"[mysqld]\nmax_connections=100 # tuned\nsync_binlog=1#tuned"},
			want:  MySQLdConfig{"max_connections": "100", "sync_binlog": "1"},
		},
		"quotes keep semicolons and hashes": {
			parts: []string{"[mysqld]\nwsrep_provider_options=\"gcache.size=1G; # kept\" # dropped\ninit_connect='SET a=1;'"},
			want:  MySQLdConfig{"wsrep_provider_options": "gcache.size=1G; # kept", "init_connect": "SET a=1;"},
		},
		"other option groups": {
			parts: []string{"[mysqld]\nmax_connections=100\n[sst]\nxbstream-opts=--decompress\n[mysqld-8.4]\nsync_binlog=1\n[client]\nuser=root"},
			want: MySQLdConfig{
				"max_connections": "100",
				OtherGroupsKey:    `{"mysqld-8.4/sync_binlog":"1","sst/xbstream_opts":"--decompress"}`,
			},
		},
		"server group is read as mysqld": {
			parts: []string{"[mysqld]\nmax_connections=100\n[server]\ninnodb_buffer_pool_size=128M"},
			want:  MySQLdConfig{"max_connections": "100", "innodb_buffer_pool_size": "128M"},
		},
		"later server group wins over mysqld": {
			parts: []string{"[mysqld]\nmax_connections=100", "[server]\nmax-connections=200"},
			want:  MySQLdConfig{"max_connections": "200"},
		},
		// expected values are what my_print_defaults prints for the same lines
		"escaped quotes inside quotes": {
			parts: []string{`init_connect="SET @msg=\"hello\""`},
			want:  MySQLdConfig{"init_connect": `SET @msg="hello"`},
		},
		"escape sequences": {
			parts: []string{"sql_a=a\\\\b\nsql_b=\"x\\by\"\nsql_c=a\\sb\nsql_d=a\\qb"},
			want:  MySQLdConfig{"sql_a": `a\b`, "sql_b": "x\by", "sql_c": "a b", "sql_d": `a\qb`},
		},
		"escaped quote keeps the hash quoted": {
			parts: []string{`init_connect='it\'s # kept' # dropped`},
			want:  MySQLdConfig{"init_connect": "it's # kept"},
		},
		"later part wins": {
			parts: []string{"[mysqld]\nmax_connections=100\nsync_binlog=1", "[mysqld]\nmax_connections=200"},
			want:  MySQLdConfig{"max_connections": "200", "sync_binlog": "1"},
		},
		"later loose alias replaces the option": {
			parts: []string{"[mysqld]\nmax_connections=100", "[mysqld]\nloose_max_connections=200"},
			want:  MySQLdConfig{"loose_max_connections": "200"},
		},
		"later option replaces the loose alias": {
			parts: []string{"[mysqld]\nloose-max-connections=100", "[mysqld]\nmax_connections=200"},
			want:  MySQLdConfig{"max_connections": "200"},
		},
		"boolean keys are on": {
			parts: []string{"[mysqld]\nskip-name-resolve"},
			want:  MySQLdConfig{"skip_name_resolve": "true"},
		},
		"include directives are skipped": {
			parts: []string{"[mysqld]\n!includedir /etc/mysql/conf.d/\nmax_connections=100"},
			want:  MySQLdConfig{"max_connections": "100"},
		},
		"malformed section": {
			parts:      []string{"[mysqld\nmax_connections=100"},
			wantErrMsg: "load configuration",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := ParseMySQLd(tc.parts...)
			if tc.wantErrMsg != "" {
				require.ErrorContains(t, err, tc.wantErrMsg)
				assert.Nil(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestMySQLdConfigJSON(t *testing.T) {
	conf := MySQLdConfig{"max_connections": "100", "wsrep_provider_options": "gcache.size=1G;gcs.fc_limit=16"}

	data, err := conf.JSON()
	require.NoError(t, err)

	got, err := ParseMySQLdJSON(data)
	require.NoError(t, err)
	assert.Equal(t, conf, got)

	_, err = ParseMySQLdJSON("not json")
	require.ErrorContains(t, err, "unmarshal configuration")
}

func TestMySQLdConfigString(t *testing.T) {
	assert.Equal(t, "\na=1\nb=2", MySQLdConfig{"b": "2", "a": "1"}.String())
	assert.Empty(t, MySQLdConfig{}.String())
}

func TestMySQLdConfigDiff(t *testing.T) {
	tests := map[string]struct {
		current     MySQLdConfig
		prev        MySQLdConfig
		wantChanged []string
		wantRemoved []string
	}{
		"identical": {
			current: MySQLdConfig{"a": "1"},
			prev:    MySQLdConfig{"a": "1"},
		},
		"added, changed and removed": {
			current:     MySQLdConfig{"a": "2", "b": "1", "c": "1"},
			prev:        MySQLdConfig{"a": "1", "c": "1", "d": "1"},
			wantChanged: []string{"a", "b"},
			wantRemoved: []string{"d"},
		},
		"everything is new against an empty record": {
			current:     MySQLdConfig{"b": "1", "a": "1"},
			prev:        MySQLdConfig{},
			wantChanged: []string{"a", "b"},
		},
		"other option groups added": {
			current:     MySQLdConfig{"a": "1", OtherGroupsKey: `{"sst/a":"1"}`},
			prev:        MySQLdConfig{"a": "1"},
			wantRemoved: []string{OtherGroupsKey},
		},
		"other option groups changed": {
			current:     MySQLdConfig{OtherGroupsKey: `{"sst/a":"2"}`},
			prev:        MySQLdConfig{OtherGroupsKey: `{"sst/a":"1"}`},
			wantRemoved: []string{OtherGroupsKey},
		},
		"other option groups dropped": {
			current:     MySQLdConfig{},
			prev:        MySQLdConfig{OtherGroupsKey: `{"sst/a":"1"}`},
			wantRemoved: []string{OtherGroupsKey},
		},
		"provider option changed in place": {
			current:     MySQLdConfig{"wsrep_provider_options": "gcs.fc_limit=72;gcache.size=1G;"},
			prev:        MySQLdConfig{"wsrep_provider_options": "gcs.fc_limit=100;gcache.size=1G;"},
			wantChanged: []string{"wsrep_provider_options"},
		},
		"provider option added": {
			current:     MySQLdConfig{"wsrep_provider_options": "gcs.fc_limit=72;pc.weight=10"},
			prev:        MySQLdConfig{"wsrep_provider_options": "gcs.fc_limit=72"},
			wantChanged: []string{"wsrep_provider_options"},
		},
		"provider options dropped": {
			current:     MySQLdConfig{"wsrep_provider_options": "pc.weight=10"},
			prev:        MySQLdConfig{"wsrep_provider_options": "gcs.fc_limit=72; gcache.size=1G;pc.weight=10"},
			wantChanged: []string{"wsrep_provider_options"},
			wantRemoved: []string{"wsrep_provider_options/gcache.size", "wsrep_provider_options/gcs.fc_limit"},
		},
		"loose provider options dropped": {
			current:     MySQLdConfig{"loose_wsrep_provider_options": "pc.weight=10"},
			prev:        MySQLdConfig{"loose_wsrep_provider_options": "gcs.fc_limit=72;pc.weight=10"},
			wantChanged: []string{"loose_wsrep_provider_options"},
			wantRemoved: []string{"loose_wsrep_provider_options/gcs.fc_limit"},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			changed, removed := tc.current.Diff(tc.prev)
			assert.Equal(t, tc.wantChanged, changed)
			assert.Equal(t, tc.wantRemoved, removed)
		})
	}
}

func TestOptionNames(t *testing.T) {
	tests := map[string]struct {
		option         string
		wantNormalized string
		wantLoose      bool
		wantVariable   string
	}{
		"dashes and spaces": {
			option:         " wsrep-provider-options ",
			wantNormalized: "wsrep_provider_options",
			wantVariable:   "wsrep_provider_options",
		},
		"loose prefix": {
			option:         "loose_audit_log_file",
			wantNormalized: "loose_audit_log_file",
			wantLoose:      true,
			wantVariable:   "audit_log_file",
		},
		"loose- prefix": {
			option:         "loose-audit-log-file",
			wantNormalized: "loose_audit_log_file",
			wantLoose:      true,
			wantVariable:   "audit_log_file",
		},
		"plain option": {
			option:         "audit_log_file",
			wantNormalized: "audit_log_file",
			wantVariable:   "audit_log_file",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			normalized := NormalizeOptionName(tc.option)
			assert.Equal(t, tc.wantNormalized, normalized)
			assert.Equal(t, tc.wantLoose, IsLooseOption(normalized))
			assert.Equal(t, tc.wantVariable, VariableName(normalized))
			assert.Equal(t, tc.wantLoose, IsLooseOption(tc.option), "raw option")
			assert.Equal(t, tc.wantVariable, VariableName(tc.option), "raw option")
		})
	}
}

func TestMySQLdConfigSets(t *testing.T) {
	tests := map[string]struct {
		conf   string
		option string
		want   bool
	}{
		"mysqld group":             {conf: "[mysqld]\nmax_connections=250", option: "max_connections", want: true},
		"server group":             {conf: "[server]\nmax-connections=250", option: "max_connections", want: true},
		"no group":                 {conf: "max_connections=250", option: "max_connections", want: true},
		"loose prefix":             {conf: "[mysqld]\nloose-sync-binlog=0", option: "sync_binlog", want: true},
		"asked with loose- prefix": {conf: "[mysqld]\nsync_binlog=0", option: "loose-sync-binlog", want: true},
		"versioned loose- option":  {conf: "[mysqld-8.4]\nloose-sync-binlog=0", option: "sync_binlog", want: true},
		"dashed option name":       {conf: "[mysqld]\nwsrep_provider_options=pc.weight=10", option: "wsrep-provider-options", want: true},
		"versioned mysqld group":   {conf: "[mysqld-8.4]\ninnodb_buffer_pool_size=128M", option: "innodb_buffer_pool_size", want: true},
		"versioned loose option":   {conf: "[mysqld-8.4]\nloose_sync_binlog=0", option: "sync_binlog", want: true},
		"other option":             {conf: "[mysqld]\nlog_error_verbosity=3", option: "max_connections"},
		"sst group":                {conf: "[sst]\nmax_connections=250", option: "max_connections"},
		"xtrabackup group":         {conf: "[xtrabackup]\ninnodb_buffer_pool_size=128M", option: "innodb_buffer_pool_size"},
		"empty configuration":      {option: "max_connections"},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			conf, err := ParseMySQLd(tc.conf)
			require.NoError(t, err)
			assert.Equal(t, tc.want, conf.Sets(tc.option))
		})
	}
}

func TestCanonicalValue(t *testing.T) {
	tests := map[string]struct {
		value string
		want  string
	}{
		"integer":         {value: "134217728", want: "134217728"},
		"float":           {value: " 0.5 ", want: "0.5"},
		"byte suffix":     {value: "128M", want: "134217728"},
		"lower suffix":    {value: "1g", want: "1073741824"},
		"true":            {value: "true", want: "ON"},
		"on":              {value: "On", want: "ON"},
		"false":           {value: "FALSE", want: "OFF"},
		"off":             {value: "off", want: "OFF"},
		"yes stays":       {value: "yes", want: "yes"},
		"string":          {value: "O_DIRECT", want: "O_DIRECT"},
		"bare suffix":     {value: "G", want: "G"},
		"not a quantity":  {value: "1x", want: "1x"},
		"provider string": {value: "gcache.size=1G;gcs.fc_limit=16", want: "gcache.size=1G;gcs.fc_limit=16"},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, CanonicalValue(tc.value))
		})
	}
}

func TestValueMatches(t *testing.T) {
	tests := map[string]struct {
		name       string
		current    string
		configured string
		want       bool
	}{
		"same number": {
			name: "innodb_purge_threads", current: "4", configured: "4", want: true,
		},
		"different number": {
			name: "innodb_purge_threads", current: "4", configured: "8",
		},
		"byte suffix against bytes": {
			name: "innodb_buffer_pool_chunk_size", current: "134217728", configured: "128M", want: true,
		},
		"numeric bool": {
			name: "innodb_numa_interleave", current: "OFF", configured: "0", want: true,
		},
		"word bool": {
			name: "innodb_adaptive_hash_index", current: "OFF", configured: "False", want: true,
		},
		"bool mismatch": {
			name: "innodb_numa_interleave", current: "ON", configured: "0",
		},
		"string": {
			name: "innodb_flush_method", current: "O_DIRECT", configured: "O_DIRECT", want: true,
		},
		"loose name": {
			name: "loose_innodb_flush_method", current: "fsync", configured: "O_DIRECT",
		},
		"provider options held among others": {
			name:       "wsrep_provider_options",
			current:    "base_port = 4567; gcache.recover = yes; gcache.size = 171533074; gcs.fc_limit = 73; pc.recovery = true",
			configured: "gcache.recover=yes;gcache.size=171533074;gcs.fc_limit=73;pc.recovery=1;",
			want:       true,
		},
		"provider options with suffix": {
			name:       "wsrep-provider-options",
			current:    "gcache.size = 134217728",
			configured: `"gcache.size=128M"`,
			want:       true,
		},
		"provider option differs": {
			name:       "wsrep_provider_options",
			current:    "gcache.size = 128M; gcs.fc_limit = 16",
			configured: "gcache.size=128M;gcs.fc_limit=73",
		},
		"provider option missing": {
			name:       "wsrep_provider_options",
			current:    "gcache.size = 128M",
			configured: "gcache.size=128M;evs.send_window=589",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, ValueMatches(tc.name, tc.current, tc.configured))
		})
	}
}
