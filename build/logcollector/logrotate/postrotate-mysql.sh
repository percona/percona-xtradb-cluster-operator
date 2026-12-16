#!/bin/bash

set -o errexit

PXC_SERVER_PORT='33062'
MONITOR_USER='monitor'
TIMEOUT=10
NODE_IP=$(hostname -I | awk ' { print $1 } ')
AUDIT_FLAG_FILE=/etc/percona-audit/managed

MYSQL_CMDLINE="/usr/bin/timeout $TIMEOUT /usr/bin/mysql -nN -u$MONITOR_USER -h$NODE_IP -P$PXC_SERVER_PORT"

export MYSQL_PWD=${MONITOR_PASSWORD}

$MYSQL_CMDLINE -e 'FLUSH NO_WRITE_TO_BINLOG ERROR LOGS;'

if [ "$(cat "$AUDIT_FLAG_FILE" 2>/dev/null)" = "true" ]; then
	exit 0
fi

audit_component_loaded=$($MYSQL_CMDLINE -e "SELECT COUNT(*) FROM mysql.component WHERE component_urn = 'file://component_audit_log_filter';" 2>/dev/null || echo 0)
audit_log_filter_plugin_loaded=$($MYSQL_CMDLINE -e "SELECT COUNT(*) FROM information_schema.plugins WHERE plugin_name = 'audit_log_filter' AND plugin_status = 'ACTIVE';")
audit_log_plugin_loaded=$($MYSQL_CMDLINE -e "SELECT COUNT(*) FROM information_schema.plugins WHERE plugin_name = 'audit_log' AND plugin_status = 'ACTIVE';")
if [ "$audit_component_loaded" -gt 0 ] || [ "$audit_log_filter_plugin_loaded" -gt 0 ]; then
	answer=$($MYSQL_CMDLINE -e 'SELECT audit_log_rotate();')
	if [[ $answer == ERROR* ]]; then
		echo "$answer" >&2
		exit 1
	fi
elif [ "$audit_log_plugin_loaded" -gt 0 ]; then
	$MYSQL_CMDLINE -e 'SET GLOBAL audit_log_flush=1;'
fi
