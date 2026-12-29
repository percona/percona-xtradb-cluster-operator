package queries

import (
	"context"
	"database/sql/driver"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAuditCallResult(t *testing.T) {
	udfInit := func(message string) error {
		return &mysql.MySQLError{Number: 1123, Message: message}
	}
	tests := []struct {
		name    string
		answer  string
		err     error
		ok      bool
		refused bool
	}{
		{name: "done", answer: "OK", ok: true},
		{name: "definition is not accepted", answer: "ERROR: Incorrect rule definition", refused: true},
		{name: "definition is not accepted, with the reason 8.4 adds", answer: "ERROR: Incorrect rule definition: missing or invalid 'filter' object", refused: true},
		{name: "argument is not accepted", err: udfInit("Can't initialize function 'audit_log_filter_set_user'; Wrong argument: user name part of user_name is too long, max length is 32"), refused: true},
		{name: "row was not written", answer: "ERROR: Failed to insert rule"},
		{name: "rules were not reloaded after the write", answer: "ERROR: Could not reinitialize audit log filters"},
		{name: "function could not start", err: udfInit("Can't initialize function 'audit_log_filter_set_filter'; ERROR: Internal error")},
		{name: "connection is lost", err: driver.ErrBadConn},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := auditCallResult("audit_log_filter_set_filter(f)", tt.answer, tt.err)
			if tt.ok {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			var refused *AuditRefusedError
			assert.Equal(t, tt.refused, errors.As(err, &refused))
		})
	}
}

func TestAuditRemoveFilterWaitsForReplicatedRows(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	defer db.Close()
	db.SetMaxOpenConns(1)

	mock.ExpectExec("SET SESSION wsrep_sync_wait=1").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("SELECT audit_log_filter_remove_filter(?)").WithArgs("old").
		WillReturnRows(sqlmock.NewRows([]string{"answer"}).AddRow("OK"))

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	p := &Database{db: db}
	require.NoError(t, p.AuditRemoveFilter(ctx, "old"))
	require.NoError(t, mock.ExpectationsWereMet())
}
