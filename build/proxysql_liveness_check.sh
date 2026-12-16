#!/bin/bash

# ProxySQL liveness check.
#
# Liveness only needs to know that the ProxySQL admin interface responds.
# An authentication error (MySQL error 1045) proves that it does, so it is
# treated as "alive". This matters during proxyadmin password rotation: the
# operator changes the password in ProxySQL before kubelet refreshes the
# mounted secret file, and the pod must not be killed in that window.

PROXYSQL_ADMIN_PORT=${PROXYSQL_ADMIN_PORT:-6032}
ADMIN_USER="${PROXY_ADMIN_USER:-admin}"
TIMEOUT=${LIVENESS_CHECK_TIMEOUT:-10}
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

# The mounted secret file is the source of truth. PROXY_ADMIN_PASSWORD is
# fixed at container start and is tried as a fallback.
file_pass=$(cat /etc/mysql/mysql-users-secret/proxyadmin 2>/dev/null || :)
passwords=("${file_pass:-$PROXY_ADMIN_PASSWORD}")
if [[ -n $file_pass && -n $PROXY_ADMIN_PASSWORD && $file_pass != "$PROXY_ADMIN_PASSWORD" ]]; then
	passwords+=("$PROXY_ADMIN_PASSWORD")
fi

for pass in "${passwords[@]}"; do
	if run_admin_query "$pass" 'select 1;'; then
		STATUS=$(sed -n -e '2p' <<<"$QUERY_OUT" | tr -d '[:space:]')
		if [[ ${STATUS} == "1" ]]; then
			exit 0
		fi
		exit 1
	fi

	if [[ $QUERY_ERR != *"$MYSQL_ACCESS_DENIED_ERROR"* ]]; then
		# connection refused, timeout or any other non-auth error
		echo "$QUERY_ERR" >&2
		exit 1
	fi
done

echo "ProxySQL admin interface rejected credentials (${MYSQL_ACCESS_DENIED_ERROR}), treating as alive" >&2
exit 0
