#!/bin/bash

set -o errexit
set -o xtrace

function log() {
	set +o xtrace
	echo "[$(date +%Y-%m-%dT%H:%M:%S%z)]" "$*"
	set -o xtrace
}

function mysql_root_exec() {
	local server="$1"
	local query="$2"
	set +o xtrace
	MYSQL_PWD="${OPERATOR_PASSWORD:-operator}" timeout 600 mysql -h "${server}" -uoperator -s -NB -e "${query}"
	set -o xtrace
}

function wait_for_mysql() {
	local h="$1"
	log "Waiting for host $h to be online..."

	local retry=0
	until [[ "$(mysql_root_exec "$h" 'select 1')" == "1" ]]; do
		log "[retry ${retry}] MySQL is not up yet... sleeping..."
		sleep 1

		retry=$((retry + 1))
		if [[ $retry -ge 30 ]]; then
			log "${h} is not up after ${retry} attempts!"
			return 1
		fi
	done

	log "MySQL host ${h} is up and running."
}

function proxysql_admin_exec() {
	local server="$1"
	local query="$2"
	set +o xtrace
	MYSQL_PWD="${PROXY_ADMIN_PASSWORD:-admin}" timeout 600 mysql -h "${server}" -P6032 -u "${PROXY_ADMIN_USER:-admin}" -s -NB -e "${query}"
	set -o xtrace
}

function wait_for_proxy() {
	local h=127.0.0.1
	log "Waiting for host $h to be online..."

	local retry=0
	until [[ "$(proxysql_admin_exec "$h" 'select 1')" == "1" ]]; do
		log "[retry ${retry}] ProxySQL is not up yet... sleeping..."
		sleep 1

		retry=$((retry + 1))
		if [[ $retry -ge 30 ]]; then
			log "ProxySQL is not up after ${retry} attempts!"
			return 1
		fi
	done

	log "ProxySQL is up and running."
}

# sync_query_rules replaces the per-user rules created by --add-query-rule
# (CR version < 1.21.0) with two rules shared by all users.
function sync_query_rules() {
	# Read-only clusters with the scheduler never had query rules: the scheduler
	# runs them in loadbal mode, where --add-query-rule is ignored.
	if [[ ${PXC_READ_ONLY:-false} == "true" && ${SCHEDULER_ENABLED:-false} == "true" ]]; then
		return 0
	fi

	local tag="percona-operator:shared-read-write"
	local legacy="username IS NOT NULL AND COALESCE(comment, '') = '' AND active = 1 AND apply = 1
		AND ((destination_hostgroup = 11 AND match_digest = '^SELECT.*FOR UPDATE')
		  OR (destination_hostgroup = 10 AND match_digest IN ('^SELECT', '^SELECT ')))"

	if [[ "$(proxysql_admin_exec 127.0.0.1 "SELECT
		(SELECT COUNT(*) FROM mysql_query_rules WHERE ${legacy}),
		(SELECT COUNT(*) FROM mysql_query_rules WHERE comment = '${tag}');")" == $'0\t2' ]]; then
		return 0
	fi

	log "Replacing per-user query rules with shared rules"
	proxysql_admin_exec 127.0.0.1 "
		DELETE FROM mysql_query_rules WHERE comment = '${tag}' OR (${legacy});
		INSERT INTO mysql_query_rules (rule_id, active, match_digest, destination_hostgroup, apply, comment)
			SELECT COALESCE(MAX(rule_id), 0) + 1, 1, '^SELECT.*FOR UPDATE', 11, 1, '${tag}' FROM mysql_query_rules;
		INSERT INTO mysql_query_rules (rule_id, active, match_digest, destination_hostgroup, apply, comment)
			SELECT COALESCE(MAX(rule_id), 0) + 1, 1, '^SELECT ', 10, 1, '${tag}' FROM mysql_query_rules;
		LOAD MYSQL QUERY RULES TO RUNTIME;
		SAVE MYSQL QUERY RULES TO DISK;"
}

# scheduler_configured succeeds if ProxySQL has a percona-scheduler-admin
# scheduler entry, whether it is active or paused (active=0).
function scheduler_configured() {
	local rc=0
	percona-scheduler-admin --config-file="${PERCONA_SCHEDULER_CFG}" --is-enabled >/dev/null 2>&1 || rc=$?
	# --is-enabled exits with 0 if the entry is active, 1 if there is no entry,
	# and 2 if the entry exists but is paused.
	[[ ${rc} -eq 0 || ${rc} -eq 2 ]]
}

# proxysql_admin_configured succeeds if ProxySQL has a proxysql-admin
# mysql_galera_hostgroups entry, whether it is active or paused (active=0).
function proxysql_admin_configured() {
	local rc=0
	proxysql-admin --config-file=/etc/proxysql-admin.cnf --is-enabled >/dev/null 2>&1 || rc=$?
	# --is-enabled exits with 0 if the entry is active, 1 if there is no entry,
	# and 2 if the entry exists but is paused.
	[[ ${rc} -eq 0 || ${rc} -eq 2 ]]
}

# proxysql-admin and percona-scheduler-admin rebuild mysql_servers and
# mysql_users with separate DELETE and INSERT statements. Every invocation of
# these tools (e.g. the operator's periodic --syncusers) starts with
# SAVE MYSQL SERVERS/USERS FROM RUNTIME, which can restore the deleted rows
# before they are re-inserted and fail the INSERT with a UNIQUE constraint
# error. The commands are idempotent, so retrying them is safe.
function retry() {
	local max_attempts=5
	local attempt=1

	until "$@"; do
		if [[ ${attempt} -ge ${max_attempts} ]]; then
			log "Command failed after ${attempt} attempts: $1"
			return 1
		fi
		log "[attempt ${attempt}/${max_attempts}] $1 failed, retrying in 5 seconds..."
		sleep 5
		attempt=$((attempt + 1))
	done
}

function main() {
	log "Running $0"

	local service
	local pod_zero
	local update_weights
	local hosts
	local ADD_QUERY_RULE_ARG=""
	if [[ ${SHARED_QUERY_RULES:-false} != "true" ]]; then
		ADD_QUERY_RULE_ARG="--add-query-rule"
	fi

	sleep 15s # wait for evs.inactive_timeout

	while read -r host; do
		if [[ -z ${host} ]]; then
			log "No host provided via stdin."
			exit 0
		fi

		service=$(echo "$host" | cut -d . -f 2-)
		pod_name=$(echo "$host" | cut -d . -f -1)
		pod_zero="${pod_name%-*}-0"
		pod_id=$(echo "$pod_name" | awk -F'-' '{print $NF}')

		wait_for_mysql "${host}"

		hosts=$((hosts + 1))

		write_weight=1000
		read_weight=1000
		case ${pod_id} in
			0)
				write_weight=1000000
				read_weight=600
				;;
			*)
				write_weight=$((write_weight - pod_id))
				read_weight=$((read_weight - pod_id))
				;;
		esac

		update_weights="${update_weights} UPDATE mysql_servers SET weight=${read_weight} WHERE hostgroup_id IN (10, 8010) AND hostname LIKE \"${pod_name}%\";"
		if [[ -z ${PXC_READ_ONLY} || ${PXC_READ_ONLY} == "false" ]]; then
			update_weights="${update_weights} UPDATE mysql_servers SET weight=${write_weight} WHERE hostgroup_id IN (11, 8011) AND hostname LIKE \"${pod_name}%\";"
		fi
	done

	wait_for_proxy

	SSL_ARG=""
	if [ "$(proxysql_admin_exec "127.0.0.1" 'SELECT variable_value FROM global_variables WHERE variable_name="mysql-have_ssl"')" = "true" ]; then
		SSL_ARG="--use-ssl=yes"
		if [ "${SCHEDULER_ENABLED}" == "true" ]; then
			sed -i "s/^useSSL.*=.*$/useSSL=1/" "${PERCONA_SCHEDULER_CFG}"
		else
			SSL_ARG="--use-ssl=yes"
		fi
	fi

	if [ "${SCHEDULER_ENABLED}" == "true" ]; then
		if proxysql_admin_configured; then
			log "Cleaning setup from proxysql-admin..."
			proxysql-admin --config-file=/etc/proxysql-admin.cnf --disable

			log "Cleaning proxysql_servers..."
			proxysql_admin_exec "127.0.0.1" "DELETE FROM proxysql_servers; LOAD PROXYSQL SERVERS TO RUNTIME;"

			# A paused scheduler entry left over from an earlier scheduler mode
			# would stop --enable below from running, so remove it first.
			if scheduler_configured; then
				log "Cleaning leftover setup from percona-scheduler-admin..."
				percona-scheduler-admin --config-file="${PERCONA_SCHEDULER_CFG}" --disable
			fi
		fi

		if [ "$(proxysql_admin_exec "127.0.0.1" 'SELECT count(*) FROM runtime_scheduler')" -eq 0 ]; then
			retry percona-scheduler-admin --config-file="${PERCONA_SCHEDULER_CFG}" --enable --force
		fi

		# don't remove and re-add servers if not necessary
		if [[ "$(proxysql_admin_exec 127.0.0.1 'SELECT COUNT(DISTINCT(hostname)) FROM mysql_servers;')" != "${hosts}" ]]; then
			retry percona-scheduler-admin \
				--config-file="${PERCONA_SCHEDULER_CFG}" \
				--write-node="${pod_zero}.${service}:3306" \
				--update-cluster \
				--remove-all-servers \
				--force
			proxysql_admin_exec "127.0.0.1" "${update_weights}; LOAD MYSQL SERVERS TO RUNTIME;"
		fi

		# if PXC_READ_ONLY=false and there is no writer, we need to update the cluster
		if [[ ${PXC_READ_ONLY} == "false" && "$(proxysql_admin_exec 127.0.0.1 'SELECT COUNT(DISTINCT(hostname)) FROM mysql_servers WHERE hostgroup_id=11;')" == 0 ]]; then
			retry percona-scheduler-admin \
				--config-file="${PERCONA_SCHEDULER_CFG}" \
				--write-node="${pod_zero}.${service}:3306" \
				--update-cluster \
				--remove-all-servers \
				--force
			proxysql_admin_exec "127.0.0.1" "${update_weights}; LOAD MYSQL SERVERS TO RUNTIME;"
		fi

		# update weights if ProxySQL is restarted
		if [[ "$(proxysql_admin_exec 127.0.0.1 'SELECT COUNT(DISTINCT(hostname)) FROM mysql_servers WHERE weight=1000;')" -gt 0 ]]; then
			proxysql_admin_exec "127.0.0.1" "${update_weights}; LOAD MYSQL SERVERS TO RUNTIME;"
		fi

		retry percona-scheduler-admin \
			--config-file="${PERCONA_SCHEDULER_CFG}" \
			--sync-multi-cluster-users \
			$ADD_QUERY_RULE_ARG

		percona-scheduler-admin \
			--config-file="${PERCONA_SCHEDULER_CFG}" \
			--update-mysql-version
	else
		if scheduler_configured; then
			log "Cleaning setup from percona-scheduler-admin..."
			percona-scheduler-admin --config-file="${PERCONA_SCHEDULER_CFG}" --disable

			# A paused galera hostgroups entry left over from an earlier
			# proxysql-admin mode would stop --enable below from making it
			# active again, so remove it first.
			if proxysql_admin_configured; then
				log "Cleaning leftover setup from proxysql-admin..."
				proxysql-admin --config-file=/etc/proxysql-admin.cnf --disable
			fi
		fi

		retry proxysql-admin \
			--config-file=/etc/proxysql-admin.cnf \
			--cluster-hostname="${pod_zero}.${service}" \
			--enable \
			--update-cluster \
			--force \
			--remove-all-servers \
			--disable-updates \
			$SSL_ARG

		retry proxysql-admin \
			--config-file=/etc/proxysql-admin.cnf \
			--cluster-hostname="${pod_zero}.${service}" \
			--sync-multi-cluster-users \
			$ADD_QUERY_RULE_ARG \
			--disable-updates \
			--force

		proxysql-admin \
			--config-file=/etc/proxysql-admin.cnf \
			--cluster-hostname="${pod_zero}.${service}" \
			--update-mysql-version
	fi

	if [[ ${SHARED_QUERY_RULES:-false} == "true" ]]; then
		sync_query_rules
	fi

	log "All done!"
}

main
exit 0
