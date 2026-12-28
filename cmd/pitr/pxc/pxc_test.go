package pxc

import (
	"database/sql"
	stderrors "errors"
	"fmt"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHostSyncedPrimary(t *testing.T) {
	t.Parallel()

	const state = ":wsrep_ready:ON:wsrep_connected:ON:wsrep_local_state_comment:Synced:wsrep_cluster_status:Primary"

	tests := []struct {
		name  string
		nodes []string
		host  string
		want  bool
	}{
		{
			name:  "synced and primary",
			nodes: []string{"pxc-0" + state},
			host:  "pxc-0",
			want:  true,
		},
		{
			name:  "donor",
			nodes: []string{"pxc-0:wsrep_ready:ON:wsrep_connected:ON:wsrep_local_state_comment:Donor/Desynced:wsrep_cluster_status:Primary"},
			host:  "pxc-0",
			want:  false,
		},
		{
			name:  "non-primary component",
			nodes: []string{"pxc-0:wsrep_ready:ON:wsrep_connected:ON:wsrep_local_state_comment:Synced:wsrep_cluster_status:Non-Primary"},
			host:  "pxc-0",
			want:  false,
		},
		{
			name:  "not ready",
			nodes: []string{"pxc-0:wsrep_ready:OFF:wsrep_connected:ON:wsrep_local_state_comment:Synced:wsrep_cluster_status:Primary"},
			host:  "pxc-0",
			want:  false,
		},
		{
			name:  "the state of another host does not count",
			nodes: []string{"pxc-0:wsrep_ready:ON:wsrep_connected:ON:wsrep_local_state_comment:Donor/Desynced:wsrep_cluster_status:Primary", "pxc-1" + state},
			host:  "pxc-0",
			want:  false,
		},
		{
			name:  "host that is not listed is not healthy",
			nodes: []string{"pxc-1" + state, "pxc-2" + state},
			host:  "pxc-0",
			want:  false,
		},
		{
			name:  "host name must match exactly, not as a prefix",
			nodes: []string{"pxc-10" + state},
			host:  "pxc-1",
			want:  false,
		},
		{
			name: "no nodes",
			host: "pxc-0",
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, hostSyncedPrimary(tt.nodes, tt.host))
		})
	}
}

func TestGetBinLogFirstTimestampCreatesMissingUDFs(t *testing.T) {
	const (
		query      = "SELECT get_first_record_timestamp_by_binlog(?) DIV 1000000"
		installQ   = "SET SESSION wsrep_on = OFF; INSTALL COMPONENT 'file://component_binlog_utils_udf'; SET SESSION wsrep_on = ON;"
		missingMsg = "FUNCTION mysql.get_first_record_timestamp_by_binlog does not exist"
		deniedMsg  = "execute command denied to user 'xtrabackup'@'%' for routine 'mysql.get_first_record_timestamp_by_binlog'"
		createErr  = "Error 1044 (42000): Access denied for user 'xtrabackup'@'%' to database 'mysql'"
		otherErr   = "Error 1142 (42000): SELECT command denied to user 'xtrabackup'@'%'"
	)
	missing := &mysql.MySQLError{Number: 1305, Message: missingMsg}
	denied := &mysql.MySQLError{Number: 1370, Message: deniedMsg}

	tests := map[string]struct {
		setup      func(mock sqlmock.Sqlmock)
		want       string
		wantErrMsg []string
	}{
		"udfs exist": {
			setup: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery(query).WillReturnRows(sqlmock.NewRows([]string{"ts"}).AddRow("1797353218"))
			},
			want: "1797353218",
		},
		"8.4 component missing is installed and query retried": {
			setup: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery(query).WillReturnError(missing)
				mock.ExpectQuery("select @@VERSION").WillReturnRows(sqlmock.NewRows([]string{"v"}).AddRow("8.4.11-12.1"))
				mock.ExpectQuery("SELECT component_urn FROM mysql.component").WillReturnError(sql.ErrNoRows)
				mock.ExpectExec(installQ).WillReturnResult(sqlmock.NewResult(0, 0))
				mock.ExpectQuery(query).WillReturnRows(sqlmock.NewRows([]string{"ts"}).AddRow("1797353218"))
			},
			want: "1797353218",
		},
		"udf missing without EXECUTE on mysql.* is installed and query retried": {
			setup: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery(query).WillReturnError(denied)
				mock.ExpectQuery("select @@VERSION").WillReturnRows(sqlmock.NewRows([]string{"v"}).AddRow("8.4.11-12.1"))
				mock.ExpectQuery("SELECT component_urn FROM mysql.component").WillReturnError(sql.ErrNoRows)
				mock.ExpectExec(installQ).WillReturnResult(sqlmock.NewResult(0, 0))
				mock.ExpectQuery(query).WillReturnRows(sqlmock.NewRows([]string{"ts"}).AddRow("1797353218"))
			},
			want: "1797353218",
		},
		"8.0 function create failure is returned": {
			setup: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery(query).WillReturnError(missing)
				mock.ExpectQuery("select @@VERSION").WillReturnRows(sqlmock.NewRows([]string{"v"}).AddRow("8.0.46-38.1"))
				mock.ExpectQuery("SELECT 1 FROM mysql.func").WillReturnError(sql.ErrNoRows)
				mock.ExpectExec("CREATE FUNCTION IF NOT EXISTS").WillReturnError(stderrors.New(createErr))
			},
			wantErrMsg: []string{missingMsg, createErr},
		},
		"other errors do not create udfs": {
			setup: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery(query).WillReturnError(stderrors.New(otherErr))
			},
			wantErrMsg: []string{otherErr},
		},
		"error text alone does not create udfs": {
			setup: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery(query).WillReturnError(stderrors.New("Error 1305 (42000): " + missingMsg))
			},
			wantErrMsg: []string{missingMsg},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherFunc(
				func(expected, actual string) error {
					if strings.Contains(actual, expected) {
						return nil
					}
					return fmt.Errorf("query %q does not contain %q", actual, expected)
				})))
			require.NoError(t, err)
			t.Cleanup(func() { _ = db.Close() })
			tc.setup(mock)

			p := &PXC{db: db, host: "cluster1-pxc-0"}
			got, err := p.GetBinLogFirstTimestamp(t.Context(), "binlog.000001")

			require.NoError(t, mock.ExpectationsWereMet())
			if tc.wantErrMsg != nil {
				for _, msg := range tc.wantErrMsg {
					require.ErrorContains(t, err, msg)
				}
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestGetBinLogFirstTimestampInstallsUDFsAsInstaller(t *testing.T) {
	const (
		query     = "SELECT get_first_record_timestamp_by_binlog(?) DIV 1000000"
		deniedMsg = "execute command denied to user 'xtrabackup'@'%' for routine 'mysql.get_first_record_timestamp_by_binlog'"
		installQ  = "SET SESSION wsrep_on = OFF; INSTALL COMPONENT 'file://component_binlog_utils_udf'; SET SESSION wsrep_on = ON;"
		createErr = "Error 1044 (42000): Access denied for user 'operator'@'%' to database 'mysql'"
		connErr   = "dial tcp: connection refused"
	)
	missing := &mysql.MySQLError{Number: 1370, Message: deniedMsg}

	tests := map[string]struct {
		version    string
		setupConn  func(mock sqlmock.Sqlmock)
		setupInst  func(mock sqlmock.Sqlmock)
		connectErr error
		want       string
		wantErrMsg []string
	}{
		"8.4 component is installed by the installer and the query retried on the original connection": {
			setupConn: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery(query).WillReturnError(missing)
				mock.ExpectQuery(query).WillReturnRows(sqlmock.NewRows([]string{"ts"}).AddRow("1797353218"))
			},
			setupInst: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery("select @@VERSION").WillReturnRows(sqlmock.NewRows([]string{"v"}).AddRow("8.4.11-12.1"))
				mock.ExpectQuery("SELECT component_urn FROM mysql.component").WillReturnError(sql.ErrNoRows)
				mock.ExpectExec(installQ).WillReturnResult(sqlmock.NewResult(0, 0))
			},
			want: "1797353218",
		},
		"8.0 functions are created by the installer and the query retried on the original connection": {
			setupConn: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery(query).WillReturnError(missing)
				mock.ExpectQuery(query).WillReturnRows(sqlmock.NewRows([]string{"ts"}).AddRow("1797353218"))
			},
			setupInst: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery("select @@VERSION").WillReturnRows(sqlmock.NewRows([]string{"v"}).AddRow("8.0.46-38.1"))
				for range collectorFunctions() {
					mock.ExpectQuery("SELECT 1 FROM mysql.func").WillReturnError(sql.ErrNoRows)
					mock.ExpectExec("CREATE FUNCTION IF NOT EXISTS").WillReturnResult(sqlmock.NewResult(0, 0))
				}
			},
			want: "1797353218",
		},
		"installer error is returned": {
			setupConn: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery(query).WillReturnError(missing)
			},
			setupInst: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery("select @@VERSION").WillReturnRows(sqlmock.NewRows([]string{"v"}).AddRow("8.0.46-38.1"))
				mock.ExpectQuery("SELECT 1 FROM mysql.func").WillReturnError(sql.ErrNoRows)
				mock.ExpectExec("CREATE FUNCTION IF NOT EXISTS").WillReturnError(stderrors.New(createErr))
			},
			wantErrMsg: []string{deniedMsg, createErr},
		},
		"installer connection error is returned": {
			setupConn: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery(query).WillReturnError(missing)
			},
			setupInst:  func(sqlmock.Sqlmock) {},
			connectErr: stderrors.New(connErr),
			wantErrMsg: []string{deniedMsg, connErr, "connect to cluster1-pxc-0 as operator"},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			connDB, connMock := newContainsMock(t)
			instDB, instMock := newContainsMock(t)
			tc.setupConn(connMock)
			tc.setupInst(instMock)

			var gotHost, gotUser, gotPass string
			p := &PXC{
				db:      connDB,
				host:    "cluster1-pxc-0",
				udfUser: "operator",
				udfPass: "operator-pass",
				connect: func(host, user, pass string) (*PXC, error) {
					gotHost, gotUser, gotPass = host, user, pass
					if tc.connectErr != nil {
						return nil, tc.connectErr
					}
					return &PXC{db: instDB, host: host}, nil
				},
			}
			got, err := p.GetBinLogFirstTimestamp(t.Context(), "binlog.000001")

			require.NoError(t, connMock.ExpectationsWereMet())
			require.NoError(t, instMock.ExpectationsWereMet())
			assert.Equal(t, "cluster1-pxc-0", gotHost)
			assert.Equal(t, "operator", gotUser)
			assert.Equal(t, "operator-pass", gotPass)
			if tc.wantErrMsg != nil {
				for _, msg := range tc.wantErrMsg {
					require.ErrorContains(t, err, msg)
				}
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func newContainsMock(t *testing.T) (*sql.DB, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherFunc(
		func(expected, actual string) error {
			if strings.Contains(actual, expected) {
				return nil
			}
			return fmt.Errorf("query %q does not contain %q", actual, expected)
		})))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db, mock
}
