#!/bin/bash

# ProxySQL readiness check.
#
# The pod is ready when ProxySQL has at least one ONLINE reader/writer.
#
# During proxyadmin password rotation the operator changes the password in
# ProxySQL before kubelet refreshes the mounted secret file, so for a short
# time the probe can't log in (MySQL error 1045). Failing in that window would
# make every ProxySQL pod unready at the same time. Instead, on an auth error
# the probe reuses its last known result if it is recent enough
# (READINESS_STATE_MAX_AGE seconds). A stale or missing result fails the probe,
# so a permanently wrong password is still reported.

PROXYSQL_ADMIN_PORT=${PROXYSQL_ADMIN_PORT:-6032}
ADMIN_USER="${PROXY_ADMIN_USER:-admin}"
TIMEOUT=${READINESS_CHECK_TIMEOUT:-10}
STATE_FILE=${READINESS_STATE_FILE:-/tmp/proxysql-readiness.last}
STATE_MAX_AGE=${READINESS_STATE_MAX_AGE:-300}
MYSQL_ACCESS_DENIED_ERROR='ERROR 1045'

ERR_FILE=$(mktemp)
trap 'rm -f "$ERR_FILE"' EXIT

# run_admin_query runs a query against the admin interface.
# Stdout is stored in QUERY_OUT, stderr in QUERY_ERR.
# Returns the mysql client exit code.
run_admin_query() {
	local pass=$1
	local query=$2
	local rc

	QUERY_OUT=$(MYSQL_PWD="$pass" /usr/bin/timeout "$TIMEOUT" /usr/bin/mysql -nNE -u"$ADMIN_USER" \
		-h127.0.0.1 -P"$PROXYSQL_ADMIN_PORT" -e "$query" 2>"$ERR_FILE")
	rc=$?
	QUERY_ERR=$(cat "$ERR_FILE")

	return $rc
}

# save_state_and_exit stores the probe result (0 - ready, 1 - not ready)
# with a timestamp and exits with it.
save_state_and_exit() {
	local result=$1
	local tmp_state="${STATE_FILE}.tmp"

	if echo "$(date +%s) ${result}" >"$tmp_state" 2>/dev/null; then
		mv -f "$tmp_state" "$STATE_FILE" 2>/dev/null || rm -f "$tmp_state"
	fi

	exit "$result"
}

# exit_with_last_state exits with the last stored result if it is recent
# enough, otherwise fails.
exit_with_last_state() {
	local ts result now

	if read -r ts result <"$STATE_FILE" 2>/dev/null && [[ $ts =~ ^[0-9]+$ && $result =~ ^[01]$ ]]; then
		now=$(date +%s)
		if ((now - ts <= STATE_MAX_AGE)); then
			echo "ProxySQL admin interface rejected credentials (${MYSQL_ACCESS_DENIED_ERROR}), using last result from $((now - ts))s ago: ${result}" >&2
			exit "$result"
		fi
	fi

	echo "ProxySQL admin interface rejected credentials (${MYSQL_ACCESS_DENIED_ERROR}) and there is no recent result" >&2
	exit 1
}

# The mounted secret file is the source of truth. PROXY_ADMIN_PASSWORD is
# fixed at container start and is tried as a fallback.
file_pass=$(cat /etc/mysql/mysql-users-secret/proxyadmin 2>/dev/null || :)
passwords=("${file_pass:-$PROXY_ADMIN_PASSWORD}")
if [[ -n $file_pass && -n $PROXY_ADMIN_PASSWORD && $file_pass != "$PROXY_ADMIN_PASSWORD" ]]; then
	passwords+=("$PROXY_ADMIN_PASSWORD")
fi

#   Hostgroups (see build/proxysql-admin.cnf):
#     10 = READER_HOSTGROUP_ID,
#     11 = WRITER_HOSTGROUP_ID
# checking if there are any readers/writers alive
QUERY="SELECT COUNT(*) FROM runtime_mysql_servers WHERE hostgroup_id IN (10, 11) AND status='ONLINE';"

for pass in "${passwords[@]}"; do
	if run_admin_query "$pass" "$QUERY"; then
		STATUS=$(sed -n -e '2p' <<<"$QUERY_OUT" | tr -d '[:space:]')
		if [[ ${STATUS} =~ ^[0-9]+$ ]] && ((STATUS >= 1)); then
			save_state_and_exit 0
		fi
		save_state_and_exit 1
	fi

	if [[ $QUERY_ERR != *"$MYSQL_ACCESS_DENIED_ERROR"* ]]; then
		# connection refused, timeout or any other non-auth error
		echo "$QUERY_ERR" >&2
		save_state_and_exit 1
	fi
done

exit_with_last_state
