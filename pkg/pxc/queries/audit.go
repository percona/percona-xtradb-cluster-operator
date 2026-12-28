package queries

import (
	"context"
	"database/sql"
	"strings"

	"github.com/go-sql-driver/mysql"
	"github.com/pkg/errors"
)

const erCantInitializeUDF = 1123

type AuditRule struct {
	User   string
	Host   string
	Filter string
}

func (r AuditRule) Account() string {
	if r.User == "%" && r.Host == "%" {
		return "%"
	}
	return r.User + "@" + r.Host
}

type AuditRefusedError struct {
	Call   string
	Answer string
}

func (e *AuditRefusedError) Error() string {
	return e.Call + ": " + e.Answer
}

func (p *Database) AuditInstalled(ctx context.Context) (bool, error) {
	var n int
	err := p.db.QueryRowContext(ctx,
		`SELECT
			(SELECT COUNT(*) FROM information_schema.plugins WHERE plugin_name = 'audit_log_filter' AND plugin_status = 'ACTIVE') +
			(SELECT COUNT(*) FROM mysql.component WHERE component_urn = 'file://component_audit_log_filter')`,
	).Scan(&n)
	if err != nil {
		return false, errors.Wrap(err, "check audit_log_filter")
	}
	return n > 0, nil
}

func (p *Database) AuditTablesExist(ctx context.Context) (bool, error) {
	var n int
	err := p.db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = 'mysql' AND table_name IN ('audit_log_filter', 'audit_log_user')",
	).Scan(&n)
	if err != nil {
		return false, errors.Wrap(err, "check audit tables")
	}
	return n > 0, nil
}

func (p *Database) LegacyAuditPluginActive(ctx context.Context) (bool, error) {
	var n int
	err := p.db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM information_schema.plugins WHERE plugin_name = 'audit_log' AND plugin_status = 'ACTIVE'",
	).Scan(&n)
	if err != nil {
		return false, errors.Wrap(err, "check audit_log plugin")
	}
	return n > 0, nil
}

type rowsQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func (p *Database) AuditFilters(ctx context.Context) (map[string]uint64, error) {
	return auditFilters(ctx, p.db)
}

func (p *Database) AuditRules(ctx context.Context) ([]AuditRule, error) {
	return auditRules(ctx, p.db)
}

func (p *Database) AuditTablesSynced(ctx context.Context) (map[string]uint64, []AuditRule, error) {
	conn, err := p.db.Conn(ctx)
	if err != nil {
		return nil, nil, errors.Wrap(err, "get connection")
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, "SET SESSION wsrep_sync_wait=1"); err != nil {
		return nil, nil, errors.Wrap(err, "set wsrep_sync_wait")
	}
	filters, err := auditFilters(ctx, conn)
	if err != nil {
		return nil, nil, err
	}
	rules, err := auditRules(ctx, conn)
	if err != nil {
		return nil, nil, err
	}
	return filters, rules, nil
}

func auditFilters(ctx context.Context, q rowsQuerier) (map[string]uint64, error) {
	rows, err := q.QueryContext(ctx, "SELECT name, filter_id FROM mysql.audit_log_filter")
	if err != nil {
		return nil, errors.Wrap(err, "select audit filters")
	}
	defer rows.Close()

	filters := make(map[string]uint64)
	for rows.Next() {
		var name string
		var id uint64
		if err := rows.Scan(&name, &id); err != nil {
			return nil, errors.Wrap(err, "scan audit filter")
		}
		filters[name] = id
	}
	return filters, errors.Wrap(rows.Err(), "read audit filters")
}

func auditRules(ctx context.Context, q rowsQuerier) ([]AuditRule, error) {
	rows, err := q.QueryContext(ctx, "SELECT username, userhost, filtername FROM mysql.audit_log_user ORDER BY username, userhost")
	if err != nil {
		return nil, errors.Wrap(err, "select audit rules")
	}
	defer rows.Close()

	var rules []AuditRule
	for rows.Next() {
		var r AuditRule
		if err := rows.Scan(&r.User, &r.Host, &r.Filter); err != nil {
			return nil, errors.Wrap(err, "scan audit rule")
		}
		rules = append(rules, r)
	}
	return rules, errors.Wrap(rows.Err(), "read audit rules")
}

func (p *Database) AuditSetFilter(ctx context.Context, name, definition string) error {
	return auditCall(p.db.QueryRowContext(ctx, "SELECT audit_log_filter_set_filter(?, ?)", name, definition), "audit_log_filter_set_filter("+name+")")
}

func (p *Database) AuditRemoveFilter(ctx context.Context, name string) error {
	conn, err := p.db.Conn(ctx)
	if err != nil {
		return errors.Wrap(err, "get connection")
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, "SET SESSION wsrep_sync_wait=1"); err != nil {
		return errors.Wrap(err, "set wsrep_sync_wait")
	}
	return auditCall(conn.QueryRowContext(ctx, "SELECT audit_log_filter_remove_filter(?)", name), "audit_log_filter_remove_filter("+name+")")
}

func (p *Database) AuditSetUser(ctx context.Context, account, filter string) error {
	return auditCall(p.db.QueryRowContext(ctx, "SELECT audit_log_filter_set_user(?, ?)", account, filter), "audit_log_filter_set_user("+account+", "+filter+")")
}

func (p *Database) AuditRemoveUser(ctx context.Context, account string) error {
	return auditCall(p.db.QueryRowContext(ctx, "SELECT audit_log_filter_remove_user(?)", account), "audit_log_filter_remove_user("+account+")")
}

func (p *Database) AuditFlush(ctx context.Context) error {
	conn, err := p.db.Conn(ctx)
	if err != nil {
		return errors.Wrap(err, "get connection")
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, "SET SESSION wsrep_sync_wait=1"); err != nil {
		return errors.Wrap(err, "set wsrep_sync_wait")
	}
	return auditCall(conn.QueryRowContext(ctx, "SELECT audit_log_filter_flush()"), "audit_log_filter_flush()")
}

func (p *Database) AuditRotate(ctx context.Context) error {
	var answer sql.NullString
	if err := p.db.QueryRowContext(ctx, "SELECT audit_log_rotate()").Scan(&answer); err != nil {
		return errors.Wrap(err, "audit_log_rotate()")
	}
	if strings.HasPrefix(answer.String, "ERROR") {
		return errors.Errorf("audit_log_rotate(): %s", answer.String)
	}
	return nil
}

func (p *Database) AuditSessionFilterID(ctx context.Context) (uint64, error) {
	version, err := p.Version()
	if err != nil {
		return 0, errors.Wrap(err, "select version")
	}

	query := "SELECT audit_log_session_filter_id()"
	if strings.HasPrefix(version, "8.0.") {
		query = "SELECT @@session.audit_log_filter_filter_id"
	}

	var id sql.NullInt64
	if err := p.db.QueryRowContext(ctx, query).Scan(&id); err != nil {
		return 0, errors.Wrap(err, "select session audit filter id")
	}
	if !id.Valid || id.Int64 < 0 {
		return 0, nil
	}
	return uint64(id.Int64), nil
}

func auditCall(row *sql.Row, call string) error {
	var answer sql.NullString
	err := row.Scan(&answer)
	return auditCallResult(call, answer.String, err)
}

func auditCallResult(call, answer string, err error) error {
	var myErr *mysql.MySQLError
	if errors.As(err, &myErr) && myErr.Number == erCantInitializeUDF && strings.Contains(myErr.Message, "Wrong argument") {
		return &AuditRefusedError{Call: call, Answer: myErr.Message}
	}
	if err != nil {
		return errors.Wrap(err, call)
	}
	if answer == "OK" {
		return nil
	}
	if strings.HasPrefix(answer, "ERROR: Incorrect rule definition") {
		return &AuditRefusedError{Call: call, Answer: answer}
	}
	return errors.Errorf("%s: %s", call, answer)
}
