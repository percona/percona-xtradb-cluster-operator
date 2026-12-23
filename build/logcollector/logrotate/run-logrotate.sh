#!/bin/bash

set -o errexit

AUDIT_FLAG_FILE=/etc/percona-audit/managed
LOGROTATE_DIR=/opt/percona/logcollector/logrotate
DATA_DIR=/var/lib/mysql

PXC_SERVER_PORT='33062'
MONITOR_USER='monitor'
TIMEOUT=10

status_file="$1"
shift

if [ "$(cat "$AUDIT_FLAG_FILE" 2>/dev/null)" != "true" ]; then
	exec logrotate -s "$status_file" "$@"
fi

confs=("$@")
if [ "${confs[0]}" = "$LOGROTATE_DIR/logrotate-mysql.conf" ]; then
	confs[0]="$LOGROTATE_DIR/logrotate-mysql-managed.conf"
fi

for f in "$DATA_DIR"/audit_filter.log.*; do
	[ -f "$f" ] || continue
	n="${f##*.}"
	[[ $n =~ ^[0-9]+$ ]] || continue
	mv "$f" "$DATA_DIR/audit_filter.$(date -u -r "$f" +%Y%m%dT%H%M%S).log.$n"
done

rc=0
logrotate -s "$status_file" "${confs[@]}" || rc=$?

NODE_IP=$(hostname -I | awk ' { print $1 } ')
export MYSQL_PWD=${MONITOR_PASSWORD}
MYSQL_CMDLINE="/usr/bin/timeout $TIMEOUT /usr/bin/mysql -nN -u$MONITOR_USER -h$NODE_IP -P$PXC_SERVER_PORT"

audit_component_loaded=$($MYSQL_CMDLINE -e "SELECT COUNT(*) FROM mysql.component WHERE component_urn = 'file://component_audit_log_filter';" 2>/dev/null || echo 0)
audit_log_filter_plugin_loaded=$($MYSQL_CMDLINE -e "SELECT COUNT(*) FROM information_schema.plugins WHERE plugin_name = 'audit_log_filter' AND plugin_status = 'ACTIVE';") || rc=$?
if [ "$audit_component_loaded" -gt 0 ] || [ "${audit_log_filter_plugin_loaded:-0}" -gt 0 ]; then
	answer=$($MYSQL_CMDLINE -e 'SELECT audit_log_rotate();') || rc=$?
	if [[ $answer == ERROR* ]]; then
		echo "$answer" >&2
		rc=1
	fi
fi

exit $rc
