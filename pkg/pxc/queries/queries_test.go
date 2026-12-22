package queries

import (
	"errors"
	"testing"

	"github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGlobalVariableRejectsInvalidNames(t *testing.T) {
	var db Database

	for name, variable := range map[string]string{
		"injection":     "max_connections=1; DROP DATABASE mysql",
		"hyphen":        "max-connections",
		"empty":         "",
		"leading digit": "1max",
		"double dot":    "a..b",
		"two dots":      "a.b.c",
		"leading dot":   ".max_size",
		"trailing dot":  "audit_log_filter.",
		"dot injection": "a.b; DROP DATABASE mysql",
	} {
		t.Run(name, func(t *testing.T) {
			require.ErrorIs(t, db.SetGlobalVariable(variable, "1"), ErrInvalidVariableName)

			value, err := db.GlobalVariable(variable)
			require.ErrorIs(t, err, ErrInvalidVariableName)
			assert.Empty(t, value)
		})
	}
}

func TestVariableNameRegexAcceptsValidNames(t *testing.T) {
	for _, name := range []string{
		"max_connections",
		"_x",
		"wsrep_provider_options",
		"audit_log_filter.max_size",
		"validate_password.length",
	} {
		assert.True(t, variableNameRegex.MatchString(name), name)
	}
}

func TestSetGlobalQuery(t *testing.T) {
	tests := map[string]struct {
		value     string
		wantQuery string
		wantArgs  []any
	}{
		"integer":         {value: "134217728", wantQuery: "SET GLOBAL v = 134217728"},
		"negative float":  {value: "-0.5", wantQuery: "SET GLOBAL v = -0.5"},
		"on":              {value: "ON", wantQuery: "SET GLOBAL v = ON"},
		"off":             {value: "OFF", wantQuery: "SET GLOBAL v = OFF"},
		"string":          {value: "O_DIRECT", wantQuery: "SET GLOBAL v = ?", wantArgs: []any{"O_DIRECT"}},
		"lower case on":   {value: "on", wantQuery: "SET GLOBAL v = ?", wantArgs: []any{"on"}},
		"not a number":    {value: "NaN", wantQuery: "SET GLOBAL v = ?", wantArgs: []any{"NaN"}},
		"exponent":        {value: "1e5", wantQuery: "SET GLOBAL v = ?", wantArgs: []any{"1e5"}},
		"quote":           {value: "it's", wantQuery: "SET GLOBAL v = ?", wantArgs: []any{"it's"}},
		"backslash":       {value: `a\b`, wantQuery: "SET GLOBAL v = ?", wantArgs: []any{`a\b`}},
		"injection":       {value: "1; DROP DATABASE mysql", wantQuery: "SET GLOBAL v = ?", wantArgs: []any{"1; DROP DATABASE mysql"}},
		"provider string": {value: "gcache.size=1G;gcs.fc_limit=16", wantQuery: "SET GLOBAL v = ?", wantArgs: []any{"gcache.size=1G;gcs.fc_limit=16"}},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			query, args := setGlobalQuery("v", tc.value)
			assert.Equal(t, tc.wantQuery, query)
			assert.Equal(t, tc.wantArgs, args)
		})
	}
}

func TestSetVariableError(t *testing.T) {
	errDriver := errors.New("driver: bad connection")

	tests := map[string]struct {
		err     error
		wantErr error
	}{
		"unknown variable":    {err: &mysql.MySQLError{Number: 1193}, wantErr: ErrUnknownVariable},
		"read-only variable":  {err: &mysql.MySQLError{Number: 1238}, wantErr: ErrReadOnlyVariable},
		"incorrect arguments": {err: &mysql.MySQLError{Number: 1210}, wantErr: ErrIncorrectArguments},
		"other mysql error":   {err: &mysql.MySQLError{Number: 1232}, wantErr: ErrValueRejected},
		"not a mysql error":   {err: errDriver},
		"no error":            {},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got := setVariableError(tc.err)
			if tc.err == nil {
				assert.NoError(t, got)
				return
			}
			require.ErrorIs(t, got, tc.err)
			for _, sentinel := range []error{ErrUnknownVariable, ErrReadOnlyVariable, ErrIncorrectArguments, ErrValueRejected} {
				assert.Equal(t, sentinel == tc.wantErr, errors.Is(got, sentinel), "sentinel %v", sentinel)
			}
		})
	}
}
