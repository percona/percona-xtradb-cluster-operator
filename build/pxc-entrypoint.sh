#!/bin/bash
set -eo pipefail
shopt -s nullglob
set -o xtrace

trap "exit" SIGTERM

SST_RETRY_COUNTER_FILE=/var/lib/mysql/sst_retry_count
SST_RETRY_LIMIT_REACHED_FILE=/var/lib/mysql/sst_retry_limit_reached

# if command starts with an option, prepend mysqld
if [ "${1:0:1}" = '-' ]; then
	set -- mysqld "$@"
fi
CFG=/etc/mysql/node.cnf

# skip setup if they want an option that stops mysqld
wantHelp=
for arg; do
	case "$arg" in
		-'?' | --help | --print-defaults | -V | --version)
			wantHelp=1
			break
			;;
	esac
done

# usage: file_env VAR [DEFAULT]
#    ie: file_env 'XYZ_DB_PASSWORD' 'example'
# (will allow for "$XYZ_DB_PASSWORD_FILE" to fill in the value of
#  "$XYZ_DB_PASSWORD" from a file, especially for Docker's secrets feature)
file_env() {
	{ set +x; } 2>/dev/null
	local var="$1"
	local fileVar="${var}_FILE"
	local def="${2:-}"
	if [ "${!var:-}" ] && [ "${!fileVar:-}" ]; then
		echo >&2 "error: both $var and $fileVar are set (but are exclusive)"
		exit 1
	fi
	local val="$def"
	if [ "${!var:-}" ]; then
		val="${!var}"
	elif [ "${!fileVar:-}" ]; then
		val="$(<"${!fileVar}")"
	elif [ "${3:-}" ] && [ -f "/etc/mysql/mysql-users-secret/$3" ]; then
		val="$(</etc/mysql/mysql-users-secret/"$3")"
	fi
	export "$var"="$val"
	unset "$fileVar"
}

# usage: process_init_file FILENAME MYSQLCOMMAND...
#    ie: process_init_file foo.sh mysql -uroot
# (process a single initializer file, based on its extension. we define this
# function here, so that initializer scripts (*.sh) can use the same logic,
# potentially recursively, or override the logic used in subsequent calls)
process_init_file() {
	local f="$1"
	shift
	local mysql=("$@")

	case "$f" in
		*.sh)
			echo "$0: running $f"
			# shellcheck disable=SC1090
			. "$f"
			;;
		*.sql)
			echo "$0: running $f"
			"${mysql[@]}" <"$f"
			echo
			;;
		*.sql.gz)
			echo "$0: running $f"
			gunzip -c "$f" | "${mysql[@]}"
			echo
			;;
		*) echo "$0: ignoring $f" ;;
	esac
	echo
}

_check_config() {
	toRun=("$@" --verbose --help --wsrep-provider='none')
	if ! errors="$("${toRun[@]}" 2>&1 >/dev/null)"; then
		cat >&2 <<-EOM

			ERROR: mysqld failed while attempting to check config
			command was: "${toRun[*]}"

			$errors
		EOM
		exit 1
	fi
}

_do_major_upgrade_84() {
	start_temp_mysqld "$@"

	drop_legacy_binlog_udf
	install_component "file://component_binlog_utils_udf"

	echo "Installing file://component_audit_log_filter"
	(
		echo "SET @@SESSION.SQL_LOG_BIN=0;"
		cat /usr/share/percona-xtradb-cluster/audit_log_filter_linux_install.sql
	) | "${mysql[@]}" mysql

	echo "Refreshing grants"

	file_env 'MYSQL_ROOT_HOST' '%'

	# New grants are added in 8.4, so users with ALL need to refresh so the newly added grants are recorded.
	"${mysql[@]}" <<-EOSQL
		SET @@SESSION.SQL_LOG_BIN=0;
		GRANT ALL ON *.* TO 'root'@'localhost' WITH GRANT OPTION ;
		GRANT ALL ON *.* TO 'operator'@'${MYSQL_ROOT_HOST}' WITH GRANT OPTION ;
		FLUSH PRIVILEGES ;
	EOSQL

	stop_temp_mysqld

}

# Fetch value from server config
# We use mysqld --verbose --help instead of my_print_defaults because the
# latter only show values present in config files, and not server defaults
_get_config() {
	local conf="$1"
	shift
	"$@" --verbose --help --wsrep-provider='none' --log-bin-index="$(mktemp -u)" 2>/dev/null \
		| awk '$1 == "'"$conf"'" && /^[^ \t]/ { sub(/^[^ \t]+[ \t]+/, ""); print; exit }'
	# match "datadir      /some/path with/spaces in/it here" but not "--xyz=abc\n     datadir (xyz)"
}

# Fetch value from customized configs, needed for non-mysqld options like sst
_get_cnf_config() {
	local group=$1
	local var=${2//_/-}
	local reval=""

	reval=$(
		my_print_defaults "${group}" \
			| awk -F= '{st=index($0,"="); cur=$0; if ($1 ~ /_/) { gsub(/_/,"-",$1);} if (st != 0) { print $1"="substr(cur,st+1) } else { print cur }}' \
			| grep -- "--$var=" \
			| cut -d= -f2- \
			| tail -1
	)

	if [[ -z $reval ]]; then
		reval=$3
	fi
	echo "$reval"
}

# _get_tmpdir return temporary dir similar to 'initialize_tmpdir' function
# and $JOINER_SST_DIR selection logic inside 'wsrep_sst_xtrabackup-v2.sh'
_get_tmpdir() {
	local defaul_value="$1"
	local tmpdir_path=""

	tmpdir_path=$(_get_cnf_config sst tmpdir "")
	if [[ -z ${tmpdir_path} ]]; then
		tmpdir_path=$(_get_cnf_config xtrabackup tmpdir "")
	fi
	if [[ -z ${tmpdir_path} ]]; then
		tmpdir_path=$(_get_cnf_config mysqld tmpdir "")
	fi
	if [[ -z ${tmpdir_path} ]]; then
		tmpdir_path="$defaul_value"
	fi
	echo "$tmpdir_path"
}

clear_sst_retry_state() {
	rm -f "${SST_RETRY_COUNTER_FILE}" "${SST_RETRY_LIMIT_REACHED_FILE}"
}

pause_after_sst_retry_limit() {
	local limit=$1
	local attempts=$2

	touch "${SST_RETRY_LIMIT_REACHED_FILE}"
	cat >&2 <<-EOM
		SST retry limit reached.
		The node attempted SST ${attempts} times and the configured limit is ${limit}.
		The pod will stay running but unready until ${SST_RETRY_LIMIT_REACHED_FILE} is removed.
		For manual recovery, remove both ${SST_RETRY_LIMIT_REACHED_FILE} and ${SST_RETRY_COUNTER_FILE}.
	EOM

	while [[ -f ${SST_RETRY_LIMIT_REACHED_FILE} ]]; do
		sleep 60 || exit 0
	done
}

handle_sst_retry_limit() {
	local datadir=$1
	local limit=${PXC_SST_RETRY_COUNT:-}
	local attempts=0
	local grastate_loc="${datadir}/grastate.dat"

	if [[ -z ${limit} ]]; then
		clear_sst_retry_state
		return
	fi

	if [[ -z ${CLUSTER_JOIN} ]]; then
		clear_sst_retry_state
		return
	fi

	if [[ -d "${datadir}/mysql" && (-s ${grastate_loc} || -f "${datadir}/gvwstate.dat") ]]; then
		clear_sst_retry_state
		return
	fi

	if [[ -f ${SST_RETRY_LIMIT_REACHED_FILE} ]]; then
		if [[ -f ${SST_RETRY_COUNTER_FILE} ]]; then
			attempts=$(cat "${SST_RETRY_COUNTER_FILE}" 2>/dev/null || echo 0)
		fi
		pause_after_sst_retry_limit "${limit}" "${attempts}"
		if [[ ! -f ${SST_RETRY_COUNTER_FILE} ]]; then
			attempts=0
		fi
	fi

	if [[ -f ${SST_RETRY_COUNTER_FILE} ]]; then
		attempts=$(cat "${SST_RETRY_COUNTER_FILE}" 2>/dev/null || echo 0)
	fi

	if ((attempts >= limit)); then
		pause_after_sst_retry_limit "${limit}" "${attempts}"
	fi

	attempts=$((attempts + 1))
	echo "${attempts}" >"${SST_RETRY_COUNTER_FILE}"
}

function join {
	local IFS="$1"
	shift
	joined=$(tr "$IFS" '\n' <<<"$*" | sort -u | tr '\n' "$IFS")
	echo "${joined%?}"
}

escape_special() {
	{ set +x; } 2>/dev/null
	echo "$1" \
		| sed 's/\\/\\\\/g' \
		| sed 's/'\''/'\\\\\''/g' \
		| sed 's/"/\\\"/g'
}

start_temp_mysqld() {
	SOCKET="$(_get_config 'socket' "$@")"
	"$@" --skip-networking --socket="${SOCKET}" --wsrep-provider='none' &
	pid="$!"

	mysql=(mysql --protocol=socket -uroot -hlocalhost --socket="${SOCKET}" --password="")
	{ set +x; } 2>/dev/null
	if [ -n "$MYSQL_ROOT_PASSWORD" ]; then
		mysql+=(-p"${MYSQL_ROOT_PASSWORD}")
	fi
	# Keep tracing disabled while callers use the credential-bearing mysql array.

	for i in {120..0}; do
		if echo 'SELECT 1' | "${mysql[@]}" &>/dev/null; then
			return 0
		fi
		echo >&2 "Temporary MySQL instance is starting..."
		sleep 1
	done

	echo >&2 'Failed to start temporary MySQL instance.'
	exit 1
}

stop_temp_mysqld() {
	if ! kill -s TERM "$pid" || ! wait "$pid"; then
		echo >&2 'Failed to stop temporary MySQL instance.'
		exit 1
	fi
	set -x
}

install_component() {
	local component="$1"
	local installed

	installed=$(echo "SELECT COUNT(1) FROM mysql.component WHERE component_urn = '$(escape_special "${component}")';" | "${mysql[@]}" -N)

	if [ "${installed}" -eq 0 ]; then
		echo "Installing ${component}"
		(
			echo "SET @@SESSION.SQL_LOG_BIN=0;"
			echo "INSTALL COMPONENT '$(escape_special "${component}")';"
		) | "${mysql[@]}"
	fi
}

# PXC 8.0 registers the binlog helper functions with CREATE FUNCTION ... SONAME, which
# leaves three rows in mysql.func. 8.4 ships them as a component instead, so the stale
# rows have to go before the component is installed, or both registrations end up live
# at once and the PITR collector fails to resolve the functions.
drop_legacy_binlog_udf() {
	echo "Removing legacy binlog_utils_udf functions from mysql.func"
	"${mysql[@]}" <<-EOSQL
		SET @@SESSION.SQL_LOG_BIN=0;
		DELETE FROM mysql.func WHERE dl = 'binlog_utils_udf.so';
	EOSQL
}

MYSQL_VERSION=$(mysqld -V | awk '{print $3}' | awk -F'.' '{print $1"."$2}')
MYSQL_PATCH_VERSION=$(mysqld -V | awk '{print $3}' | awk -F'.' '{print $3}' | awk -F'-' '{print $1}')

vault_secret="/etc/mysql/vault-keyring-secret/keyring_vault.conf"
if [ -f "$vault_secret" ]; then
	if [[ $MYSQL_VERSION =~ ^(5\.7|8\.0)$ ]]; then
		sed -i "/\[mysqld\]/a early-plugin-load=keyring_vault.so" $CFG
		sed -i "/\[mysqld\]/a keyring_vault_config=$vault_secret" $CFG
	fi
fi

if [ "$MYSQL_VERSION" == '8.0' ]; then
	sed -i '/\[mysqld\]/a plugin_load="binlog_utils_udf=binlog_utils_udf.so"' $CFG
fi

if [[ $MYSQL_VERSION =~ ^(8\.0|8\.4)$ ]]; then
	sed -i "/\[mysqld\]/a gtid-mode=ON" $CFG
	sed -i "/\[mysqld\]/a enforce-gtid-consistency" $CFG
	sed -i "/\[mysqld\]/a innodb_buffer_pool_in_core_file=OFF" $CFG
fi

if [ "$MYSQL_VERSION" == '8.4' ]; then
	sed -i '/\[mysqld\]/a innodb_numa_interleave=OFF' $CFG
fi

sed -i "/\[mysqld\]/a wsrep_notify_cmd=/var/lib/mysql/wsrep_cmd_notify_handler.sh" $CFG

# add sst.cpat to exclude pxc-entrypoint, pxc-configure-pxc from SST cleanup
grep -q "^progress=" $CFG && sed -i "s|^progress=.*|progress=1|" $CFG
grep -q "^\[sst\]" "$CFG" || printf '[sst]\n' >>"$CFG"
grep -q "^cpat=" "$CFG" || sed '/^\[sst\]/a cpat=.*\\.pem$\\|.*init\\.ok$\\|.*galera\\.cache$\\|.*wsrep_recovery_verbose\\.log$\\|.*readiness-check\\.sh$\\|.*liveness-check\\.sh$\\|.*get-pxc-state$\\|.*sst_in_progress$\\|.*sleep-forever$\\|.*sst_retry_count$\\|.*sst_retry_limit_reached$\\|.*pmm-prerun\\.sh$\\|.*sst-xb-tmpdir$\\|.*\\.sst$\\|.*gvwstate\\.dat$\\|.*grastate\\.dat$\\|.*\\.err$\\|.*\\.log$\\|.*RPM_UPGRADE_MARKER$\\|.*RPM_UPGRADE_HISTORY$\\|.*pxc-entrypoint\\.sh$\\|.*unsafe-bootstrap\\.sh$\\|.*pxc-configure-pxc\\.sh\\|.*peer-list$\\|.*auth_plugin$\\|.*version_info$\\|.*mysql-state-monitor$\\|.*mysql-state-monitor\\.log$\\|.*notify\\.sock$\\|.*mysql\\.state$\\|.*wsrep_cmd_notify_handler\\.sh$\\|.*core\\..*\\|.*mysqld\\.my$\\|.*component_keyring_vault\\.cnf$\\|.*vault\\.cnf$\\|.*flb_audit\\.db.*' "$CFG" 1<>"$CFG"

if [[ $MYSQL_VERSION == '8.0' && $MYSQL_PATCH_VERSION -ge 26 ]] || [[ $MYSQL_VERSION == '8.4' ]]; then
	grep -q "^skip_replica_start=ON" "$CFG" || sed -i "/\[mysqld\]/a skip_replica_start=ON" $CFG
else
	grep -q "^skip_slave_start=ON" "$CFG" || sed -i "/\[mysqld\]/a skip_slave_start=ON" $CFG
fi

auth_plugin=${DEFAULT_AUTHENTICATION_PLUGIN}
if [[ -f /var/lib/mysql/auth_plugin ]]; then
	prev_auth_plugin=$(cat /var/lib/mysql/auth_plugin)
	if [[ ${prev_auth_plugin} != "mysql_native_password" && ${auth_plugin} == "mysql_native_password" ]]; then
		set +o xtrace
		echo "FATAL: It's forbidden to switch from ${prev_auth_plugin} to ${auth_plugin}."
		echo "If ProxySQL is enabled operator uses mysql_native_password since it doesn't work with caching_sha2_password."
		echo "Using caching_sha2_password will break frontend connections in ProxySQL."
		echo "You can remove /var/lib/mysql/auth_plugin to force the switch."
		echo "Please check K8SPXC-1183 for more information."
		exit 1
	fi
fi

if [[ -z ${auth_plugin} ]]; then
	auth_plugin="mysql_native_password"
elif [[ $MYSQL_VERSION == '5.7' ]]; then
	auth_plugin="mysql_native_password"
fi

echo "${auth_plugin}" >/var/lib/mysql/auth_plugin

sed -i "/default_authentication_plugin/d" $CFG
if [[ $MYSQL_VERSION == '8.0' && $MYSQL_PATCH_VERSION -ge 27 ]] || [[ $MYSQL_VERSION == "8.4" ]]; then
	sed -i "/\[mysqld\]/a authentication_policy=${auth_plugin},," $CFG
else
	sed -i "/\[mysqld\]/a default_authentication_plugin=${auth_plugin}" $CFG
fi

file_env 'XTRABACKUP_PASSWORD' 'xtrabackup' 'xtrabackup'

NODE_NAME=$(hostname -f)
NODE_PORT=3306
# Is running in Kubernetes/OpenShift, so find all other pods belonging to the cluster
if [ -n "$PXC_SERVICE" ]; then
	echo "Percona XtraDB Cluster: Finding peers"
	/var/lib/mysql/peer-list -on-start="/var/lib/mysql/pxc-configure-pxc.sh" -service="${PXC_SERVICE}" -protocol="${PEER_LIST_SRV_PROTOCOL}"
	CLUSTER_JOIN="$(grep '^wsrep_cluster_address=' "$CFG" | cut -d '=' -f 2 | sed -e 's^.*gcomm://^^')"
	echo "Cluster address set to: $CLUSTER_JOIN"
elif [ -n "$DISCOVERY_SERVICE" ]; then
	echo 'Registering in the discovery service'
	NODE_IP=$(hostname -I | awk ' { print $1 } ')

	if [ "${DISCOVERY_SERVICE:0:4}" != "http" ]; then
		DISCOVERY_SERVICE="http://${DISCOVERY_SERVICE}"
	fi
	curl "$DISCOVERY_SERVICE/v2/keys/pxc-cluster/queue/$CLUSTER_NAME" -XPOST -d value="$NODE_IP" -d ttl=60

	#get list of IP from queue
	i=$(curl "$DISCOVERY_SERVICE/v2/keys/pxc-cluster/queue/$CLUSTER_NAME" | jq -r '.node.nodes[].value')

	# this remove my ip from the list
	i1=()
	for item in "${i[@]}"; do
		i1+=("${item//$NODE_IP/}")
	done

	# Register the current IP in the discovery service
	# key set to expire in 30 sec. There is a cronjob that should update them regularly
	curl "$DISCOVERY_SERVICE/v2/keys/pxc-cluster/$CLUSTER_NAME/$NODE_IP/ipaddr" -XPUT -d value="$NODE_IP" -d ttl=30
	curl "$DISCOVERY_SERVICE/v2/keys/pxc-cluster/$CLUSTER_NAME/$NODE_IP/hostname" -XPUT -d value="$HOSTNAME" -d ttl=30
	curl "$DISCOVERY_SERVICE/v2/keys/pxc-cluster/$CLUSTER_NAME/$NODE_IP" -XPUT -d ttl=30 -d dir=true -d prevExist=true

	i=$(curl "$DISCOVERY_SERVICE/v2/keys/pxc-cluster/$CLUSTER_NAME/?quorum=true" | jq -r '.node.nodes[]?.key' | awk -F'/' '{print $(NF)}')
	# this remove my ip from the list
	i2=()
	for item in "${i[@]}"; do
		i2+=("${item//$NODE_IP/}")
	done
	CLUSTER_JOIN=$(join , "${i1[@]}" "${i2[@]}")

	sed -r "s|^[#]?wsrep_node_address=.*$|wsrep_node_address=${NODE_IP}|" "${CFG}" 1<>"${CFG}"
	sed -r "s|^[#]?wsrep_cluster_name=.*$|wsrep_cluster_name=${CLUSTER_NAME}|" "${CFG}" 1<>"${CFG}"
	sed -r "s|^[#]?wsrep_cluster_address=.*$|wsrep_cluster_address=gcomm://${CLUSTER_JOIN}|" "${CFG}" 1<>"${CFG}"
	sed -r "s|^[#]?wsrep_node_incoming_address=.*$|wsrep_node_incoming_address=${NODE_NAME}:${NODE_PORT}|" "${CFG}" 1<>"${CFG}"
	{ set +x; } 2>/dev/null
	sed -r "s|^[#]?wsrep_sst_auth=.*$|wsrep_sst_auth='xtrabackup:${XTRABACKUP_PASSWORD}'|" "${CFG}" 1<>"${CFG}"

else
	: checking incoming cluster parameters
	NODE_IP=$(hostname -I | awk ' { print $1 } ')
	sed -r "s|^[#]?wsrep_node_address=.*$|wsrep_node_address=${NODE_IP}|" "${CFG}" 1<>"${CFG}"
	sed -r "s|^[#]?wsrep_node_incoming_address=.*$|wsrep_node_incoming_address=${NODE_NAME}:${NODE_PORT}|" "${CFG}" 1<>"${CFG}"
	{ set +x; } 2>/dev/null
	sed -r "s|^[#]?wsrep_sst_auth=.*$|wsrep_sst_auth='xtrabackup:${XTRABACKUP_PASSWORD}'|" "${CFG}" 1<>"${CFG}"
	set -x

	if [[ -n ${CLUSTER_JOIN} ]]; then
		sed -r "s|^[#]?wsrep_cluster_address=.*$|wsrep_cluster_address=gcomm://${CLUSTER_JOIN}|" "${CFG}" 1<>"${CFG}"
	fi

	if [[ -n ${CLUSTER_NAME} ]]; then
		sed -r "s|^[#]?wsrep_cluster_name=.*$|wsrep_cluster_name=${CLUSTER_NAME}|" "${CFG}" 1<>"${CFG}"
	fi

fi

WSREP_CLUSTER_NAME=$(grep wsrep_cluster_name ${CFG} | cut -d '=' -f 2 | tr -d ' ')
if [[ -z ${WSREP_CLUSTER_NAME} || ${WSREP_CLUSTER_NAME} == 'noname' ]]; then
	echo "Cluster name is invalid, please check DNS"
	exit 1
fi

if [[ -n ${MYSQL_NOTIFY_SOCKET} && ${MYSQL_VERSION} =~ ^(8\.0|8\.4)$ ]]; then
	export NOTIFY_SOCKET=${MYSQL_NOTIFY_SOCKET}
	nohup /var/lib/mysql/mysql-state-monitor >/var/lib/mysql/mysql-state-monitor.log 2>&1 </dev/null &
fi

# if we have CLUSTER_JOIN - then we do not need to perform datadir initialize
# the data will be copied from another node
if [ -z "$CLUSTER_JOIN" ] && [ "$1" = 'mysqld' ] && [ -z "$wantHelp" ]; then
	# still need to check config, container may have started with --user
	_check_config "$@"

	# Get config
	DATADIR="$(_get_config 'datadir' "$@")"
	TMPDIR=$(_get_tmpdir "$DATADIR/sst-xb-tmpdir")

	rm -rfv "$TMPDIR"

	if [ ! -d "$DATADIR/mysql" ]; then
		file_env 'MYSQL_ROOT_PASSWORD' '' 'root'
		{ set +x; } 2>/dev/null
		if [ -z "$MYSQL_ROOT_PASSWORD" ] && [ -z "$MYSQL_ALLOW_EMPTY_PASSWORD" ] && [ -z "$MYSQL_RANDOM_ROOT_PASSWORD" ]; then
			echo >&2 'error: database is uninitialized and password option is not specified '
			echo >&2 '  You need to specify one of MYSQL_ROOT_PASSWORD, MYSQL_ALLOW_EMPTY_PASSWORD and MYSQL_RANDOM_ROOT_PASSWORD'
			exit 1
		fi
		set -x

		mkdir -p "$DATADIR"
		cpat="$(_get_cnf_config sst cpat)"
		find "$DATADIR" -mindepth 1 -regex "$cpat" -prune -o -exec rm -rfv {} \+ 1>/dev/null

		echo 'Initializing database'
		# we initialize database into $TMPDIR because "--initialize-insecure" option does not work if directory is not empty
		# in some cases storage driver creates unremovable artifacts (see K8SPXC-286), so $DATADIR cleanup is not possible
		if [[ $MYSQL_VERSION == "8.4" ]]; then
			"$@" --initialize-insecure --datadir="$TMPDIR"
		else
			"$@" --initialize-insecure --skip-ssl --datadir="$TMPDIR"
		fi
		mv "$TMPDIR"/* "$DATADIR/"
		rm -rfv "$TMPDIR"
		echo 'Database initialized'

		echo "${auth_plugin}" >/var/lib/mysql/auth_plugin

		SOCKET="$(_get_config 'socket' "$@")"
		"$@" --skip-networking --socket="${SOCKET}" &
		pid="$!"

		mysql=(mysql --protocol=socket -uroot -hlocalhost --socket="${SOCKET}" --password="")
		wsrep_local_state_select="SELECT variable_value FROM performance_schema.global_status WHERE variable_name='wsrep_local_state_comment'"

		for i in {120..0}; do
			wsrep_local_state=$(echo "$wsrep_local_state_select" | "${mysql[@]}" -s 2>/dev/null) || true
			if [ "$wsrep_local_state" = 'Synced' ]; then
				break
			fi
			echo >&2 "MySQL init process in progress..."
			sleep 1
		done
		if [ "$i" = 0 ]; then
			echo >&2 'MySQL init process failed.'
			exit 1
		fi

		if [ -z "$MYSQL_INITDB_SKIP_TZINFO" ]; then
			(
				echo "set wsrep_on=0;"
				echo "SET @@SESSION.SQL_LOG_BIN = off;"
				# sed is for https://bugs.mysql.com/bug.php?id=20545
				mysql_tzinfo_to_sql /usr/share/zoneinfo | sed 's/Local time zone must be set--see zic manual page/FCTY/'
				echo "set wsrep_on=1;"
			) | "${mysql[@]}" mysql
		fi

		{ set +x; } 2>/dev/null
		if [ -n "$MYSQL_RANDOM_ROOT_PASSWORD" ]; then
			MYSQL_ROOT_PASSWORD="$(pwmake 128)"
			echo "GENERATED ROOT PASSWORD: $MYSQL_ROOT_PASSWORD"
		fi

		rootCreate=
		# default root to listen for connections from anywhere
		file_env 'MYSQL_ROOT_HOST' '%'
		if [ -n "$MYSQL_ROOT_HOST" ] && [ "$MYSQL_ROOT_HOST" != 'localhost' ]; then
			# no, we don't care if read finds a terminating character in this heredoc
			# https://unix.stackexchange.com/questions/265149/why-is-set-o-errexit-breaking-this-read-heredoc-expression/265151#265151
			read -r -d '' rootCreate <<-EOSQL || true
				CREATE USER 'root'@'${MYSQL_ROOT_HOST}' IDENTIFIED BY '$(escape_special "${MYSQL_ROOT_PASSWORD}")' PASSWORD EXPIRE NEVER;
				GRANT ALL ON *.* TO 'root'@'${MYSQL_ROOT_HOST}' WITH GRANT OPTION ;
			EOSQL
		fi

		file_env 'MONITOR_HOST' 'localhost'
		file_env 'MONITOR_PASSWORD' 'monitor' 'monitor'
		file_env 'REPLICATION_PASSWORD' 'replication' 'replication'
		if [[ $MYSQL_VERSION =~ ^(8\.0|8\.4)$ ]]; then
			read -r -d '' monitorConnectGrant <<-EOSQL || true
				GRANT SERVICE_CONNECTION_ADMIN ON *.* TO 'monitor'@'${MONITOR_HOST}';
			EOSQL
		fi

		if [[ $MYSQL_VERSION =~ ^(8\.0|8\.4)$ ]]; then
			read -r -d '' monitorAuditAdminGrant <<-EOSQL || true
				GRANT AUDIT_ADMIN ON *.* TO 'monitor'@'${MONITOR_HOST}';
			EOSQL
		fi

		# SYSTEM_USER since 8.0.16
		# https://dev.mysql.com/doc/refman/8.0/en/privileges-provided.html#priv_system-user
		if [[ $MYSQL_VERSION == "8.0" ]] && ((MYSQL_PATCH_VERSION >= 16)) || [[ $MYSQL_VERSION == "8.4" ]]; then
			read -r -d '' systemUserGrant <<-EOSQL || true
				GRANT SYSTEM_USER ON *.* TO 'monitor'@'${MONITOR_HOST}';
			EOSQL
		fi

		xtrabackupGrants="GRANT ALL ON *.* TO 'xtrabackup'@'%' WITH GRANT OPTION ;"
		if [[ ${XTRABACKUP_REDUCED_GRANTS:-} == "true" ]]; then
			read -r -d '' xtrabackupGrants <<-EOSQL || true
				GRANT RELOAD, PROCESS, LOCK TABLES, REPLICATION CLIENT, REPLICATION SLAVE ON *.* TO 'xtrabackup'@'%';
				/*!80000 GRANT BACKUP_ADMIN, SERVICE_CONNECTION_ADMIN, SYSTEM_VARIABLES_ADMIN ON *.* TO 'xtrabackup'@'%' */;
				/*!80000 GRANT SELECT, INSERT, DELETE ON mysql.component TO 'xtrabackup'@'%' */;
				/*!80000 GRANT SELECT, INSERT, DELETE ON mysql.func TO 'xtrabackup'@'%' */;
				/*!80000 GRANT EXECUTE ON mysql.* TO 'xtrabackup'@'%' */;
				/*!80000 GRANT SELECT ON performance_schema.log_status TO 'xtrabackup'@'%' */;
				/*!80024 GRANT SELECT ON performance_schema.keyring_component_status TO 'xtrabackup'@'%' */;
				/*!80000 GRANT SELECT ON performance_schema.replication_group_members TO 'xtrabackup'@'%' */;
			EOSQL
		fi

		"${mysql[@]}" <<-EOSQL
			-- What's done in this file shouldn't be replicated
			--  or products like mysql-fabric won't work
			SET @@SESSION.SQL_LOG_BIN=0;

			DELETE FROM mysql.user WHERE user NOT IN ('mysql.sys', 'mysqlxsys', 'root', 'mysql.infoschema', 'mysql.pxc.internal.session', 'mysql.pxc.sst.role', 'mysql.session') OR host NOT IN ('localhost') ;
			ALTER USER 'root'@'localhost' IDENTIFIED BY '$(escape_special "${MYSQL_ROOT_PASSWORD}")' ;
			GRANT ALL ON *.* TO 'root'@'localhost' WITH GRANT OPTION ;
			${rootCreate}
			/*!80016 REVOKE SYSTEM_USER ON *.* FROM root */;

			CREATE USER 'operator'@'${MYSQL_ROOT_HOST}' IDENTIFIED BY '$(escape_special "${OPERATOR_ADMIN_PASSWORD}")' PASSWORD EXPIRE NEVER;
			GRANT ALL ON *.* TO 'operator'@'${MYSQL_ROOT_HOST}' WITH GRANT OPTION ;

			CREATE USER 'xtrabackup'@'%' IDENTIFIED BY '$(escape_special "${XTRABACKUP_PASSWORD}")' PASSWORD EXPIRE NEVER;
			${xtrabackupGrants}

			CREATE USER 'monitor'@'${MONITOR_HOST}' IDENTIFIED BY '$(escape_special "${MONITOR_PASSWORD}")' WITH MAX_USER_CONNECTIONS 100 PASSWORD EXPIRE NEVER;
			GRANT SELECT, PROCESS, SUPER, REPLICATION CLIENT, RELOAD ON *.* TO 'monitor'@'${MONITOR_HOST}';
			GRANT SELECT ON performance_schema.* TO 'monitor'@'${MONITOR_HOST}';
			${monitorConnectGrant}
			${monitorAuditAdminGrant}

			${systemUserGrant}

			CREATE USER 'replication'@'%' IDENTIFIED BY '$(escape_special "${REPLICATION_PASSWORD}")' PASSWORD EXPIRE NEVER;
			GRANT REPLICATION SLAVE ON *.* to 'replication'@'%';
			DROP DATABASE IF EXISTS test;
			FLUSH PRIVILEGES ;
		EOSQL

		{ set +x; } 2>/dev/null
		if [ -n "$MYSQL_ROOT_PASSWORD" ]; then
			mysql+=(-p"${MYSQL_ROOT_PASSWORD}")
		fi
		set -x

		file_env 'MYSQL_DATABASE'
		if [ "$MYSQL_DATABASE" ]; then
			echo "CREATE DATABASE IF NOT EXISTS \`$MYSQL_DATABASE\` ;" | "${mysql[@]}"
			mysql+=("$MYSQL_DATABASE")
		fi

		file_env 'MYSQL_USER'
		file_env 'MYSQL_PASSWORD'
		{ set +x; } 2>/dev/null
		if [ "$MYSQL_USER" ] && [ "$MYSQL_PASSWORD" ]; then
			echo "CREATE USER '$MYSQL_USER'@'%' IDENTIFIED BY '$MYSQL_PASSWORD' ;" | "${mysql[@]}"

			if [ "$MYSQL_DATABASE" ]; then
				echo "GRANT ALL ON \`$MYSQL_DATABASE\`.* TO '$MYSQL_USER'@'%' ;" | "${mysql[@]}"
			fi

			echo 'FLUSH PRIVILEGES ;' | "${mysql[@]}"
		fi
		set -x

		if [[ $MYSQL_VERSION == "8.0" ]]; then
			"${mysql[@]}" <<-EOSQL
				CREATE FUNCTION IF NOT EXISTS get_last_record_timestamp_by_binlog RETURNS INTEGER SONAME 'binlog_utils_udf.so';
				CREATE FUNCTION IF NOT EXISTS get_gtid_set_by_binlog RETURNS STRING SONAME 'binlog_utils_udf.so';
				CREATE FUNCTION IF NOT EXISTS get_first_record_timestamp_by_binlog RETURNS INTEGER SONAME 'binlog_utils_udf.so';
			EOSQL
		fi

		if [[ $MYSQL_VERSION == "8.4" ]]; then
			echo "Installing file://component_binlog_utils_udf"
			"${mysql[@]}" <<-EOSQL
				INSTALL COMPONENT 'file://component_binlog_utils_udf';
			EOSQL

			echo "Installing file://component_audit_log_filter"
			"${mysql[@]}" mysql </usr/share/percona-xtradb-cluster/audit_log_filter_linux_install.sql
		fi

		echo
		ls /docker-entrypoint-initdb.d/ >/dev/null
		for f in /docker-entrypoint-initdb.d/*; do
			process_init_file "$f" "${mysql[@]}"
		done

		{ set +x; } 2>/dev/null
		if [ -n "$MYSQL_ONETIME_PASSWORD" ]; then
			"${mysql[@]}" <<-EOSQL
				ALTER USER 'root'@'%' PASSWORD EXPIRE;
			EOSQL
		fi
		set -x
		if ! kill -s TERM "$pid" || ! wait "$pid"; then
			echo >&2 'MySQL init process failed.'
			exit 1
		fi

		echo
		echo 'MySQL init process done. Ready for start up.'
		echo
	fi

	# exit when MYSQL_INIT_ONLY environment variable is set to avoid starting mysqld
	if [ -n "$MYSQL_INIT_ONLY" ]; then
		echo 'Initialization complete, now exiting!'
		exit 0
	fi
fi

# if vault secret file exists we assume we need to turn on encryption
if [ -f "$vault_secret" ]; then
	if [[ $MYSQL_VERSION == '8.4' ]]; then
		echo -n '{ "components": "file://component_keyring_vault" }' >/var/lib/mysql/mysqld.my
		cp ${vault_secret} /var/lib/mysql/component_keyring_vault.cnf
	fi

	if [[ $MYSQL_VERSION =~ ^(8\.0|8\.4)$ ]]; then
		sed -i "/\[mysqld\]/a default_table_encryption=ON" $CFG
		sed -i "/\[mysqld\]/a table_encryption_privilege_check=ON" $CFG
		sed -i "/\[mysqld\]/a innodb_undo_log_encrypt=ON" $CFG
		sed -i "/\[mysqld\]/a innodb_redo_log_encrypt=ON" $CFG
		sed -i "/\[mysqld\]/a binlog_encryption=ON" $CFG
		sed -i "/\[mysqld\]/a binlog_rotate_encryption_master_key_at_startup=ON" $CFG
		sed -i "/\[mysqld\]/a innodb_temp_tablespace_encrypt=ON" $CFG
		sed -i "/\[mysqld\]/a innodb_encrypt_online_alter_logs=ON" $CFG
		sed -i "/\[mysqld\]/a encrypt_tmp_files=ON" $CFG
	fi

	if [[ $MYSQL_VERSION == '8.0' ]]; then
		# this variable causes mysqld to crash in 8.4
		sed -i "/\[mysqld\]/a innodb_parallel_dblwr_encrypt=ON" $CFG
	fi
else
	if [[ -f /var/lib/mysql/mysqld.my ]]; then
		rm /var/lib/mysql/mysqld.my
	fi

	if [[ -f /var/lib/mysql/component_keyring_vault.cnf ]]; then
		rm /var/lib/mysql/component_keyring_vault.cnf
	fi
fi

if [ "$1" = 'mysqld' ] && [ -z "$wantHelp" ]; then
	# still need to check config, container may have started with --user
	_check_config "$@"

	DATADIR=$(_get_config 'datadir' "$@")
	SST_DIR=$(_get_cnf_config sst tmpdir "${DATADIR}/sst-xb-tmpdir")
	SST_P_FILE=$(_get_cnf_config sst progress "${DATADIR}/sst_in_progress")
	rm -rvf "${SST_DIR}" "${SST_P_FILE}"
	handle_sst_retry_limit "${DATADIR}"

	"$@" --version | sed 's/-ps//' | awk '{print $3}' | tee /tmp/version_info

	pxc_version_file=''
	pxc_version=''
	if [ -f "$DATADIR/version_info" ]; then
		pxc_version_file="$DATADIR/version_info"
		pxc_version=$(awk '{print $3}' <"$pxc_version_file")
	elif [ -f "$DATADIR/xtrabackup_info" ]; then
		pxc_version_file="$DATADIR/xtrabackup_info"
		pxc_version=$(grep 'server_version' "$pxc_version_file" | awk '{print $3}' | tr -d '\n')
	fi

	prev_major=''
	if [ -n "$pxc_version" ]; then
		prev_major=$(echo "$pxc_version" | awk -F'.' '{print $1"."$2}')
	fi

	if [[ -f $pxc_version_file && -n $pxc_version && $MYSQL_VERSION == '5.7' ]] && [[ $(cat /tmp/version_info) != "$pxc_version" ]]; then
		start_temp_mysqld "$@"

		mysql_upgrade --force "${mysql[@]:1}"

		stop_temp_mysqld
	fi

	# A major upgrade (e.g. 8.0 -> 8.4) leaves the data directory carrying state that only
	# the first-time init path knows how to set up: the binlog helper functions that moved
	# from a plugin to a component, and the audit log component. Re-run those steps once,
	# on the first boot that sees the new major version. The work happens on a temporary
	# instance started with wsrep disabled, so nothing replicates and a node still running
	# the old major version cannot be evicted by a TOI it has no component file for.
	if [ -n "$prev_major" ] && [ "$prev_major" != "$MYSQL_VERSION" ]; then
		echo "Major version change detected: ${prev_major} -> ${MYSQL_VERSION}"

		if [ "$MYSQL_VERSION" == '8.4' ]; then
			_do_major_upgrade_84 "$@"
		fi
	fi
	"$@" --version | sed 's/-ps//' >"$DATADIR/version_info"
	grep -v wsrep_sst_auth "$CFG"
fi

POD_NAMESPACE="${POD_NAMESPACE:-$(cat /var/run/secrets/kubernetes.io/serviceaccount/namespace 2>/dev/null || printf '%s' '<namespace>')}"

wsrep_start_position_opt=""
if [ "$1" = 'mysqld' ] && [ -z "$wantHelp" ]; then
	DATADIR="$(_get_config 'datadir' "$@")"
	grastate_loc="${DATADIR}/grastate.dat"
	wsrep_verbose_logfile="$DATADIR/wsrep_recovery_verbose.log"
	if [ -f "$wsrep_verbose_logfile" ]; then
		tee -a "$DATADIR/wsrep_recovery_verbose_history.log" <"$wsrep_verbose_logfile"
		rm -f "$wsrep_verbose_logfile"
	fi

	if [ -s "$grastate_loc" ] && [ -d "$DATADIR/mysql" ]; then
		uuid=$(grep 'uuid:' "$grastate_loc" | cut -d: -f2 | tr -d ' ' || :)
		seqno=$(grep 'seqno:' "$grastate_loc" | cut -d: -f2 | tr -d ' ' || :)
		safe_to_bootstrap=$(grep 'safe_to_bootstrap:' "$grastate_loc" | cut -d: -f2 | tr -d ' ' || :)

		# If sequence number is not equal to -1, wsrep-recover co-ordinates aren't used.
		# lp:1112724
		# So, directly pass whatever is obtained from grastate.dat
		if [ -n "$seqno" ] && [ "$seqno" -ne -1 ]; then
			echo "Skipping wsrep-recover for $uuid:$seqno pair"
			echo "Assigning $uuid:$seqno to wsrep_start_position"
			wsrep_start_position_opt="--wsrep_start_position=$uuid:$seqno"
		fi
	fi

	if [ -z "$wsrep_start_position_opt" ] && [ -d "$DATADIR/mysql" ]; then
		"$@" --wsrep_recover --loose-audit-log-filter-disable=ON --log-error-verbosity=3 --log_error="$wsrep_verbose_logfile"

		echo >&2 "WSREP: Print recovery logs: "
		tee -a "$DATADIR/wsrep_recovery_verbose_history.log" <"$wsrep_verbose_logfile"
		if grep ' Recovered position:' "$wsrep_verbose_logfile"; then
			start_pos="$(
				grep ' Recovered position:' "$wsrep_verbose_logfile" \
					| sed 's/.*\ Recovered\ position://' \
					| sed 's/^[ \t]*//'
			)"
			wsrep_start_position_opt="--wsrep_start_position=$start_pos"
			uuid=$(echo "$start_pos" | awk -F':' '{print $1}' || :)
			seqno=$(echo "$start_pos" | awk -F':' '{print $NF}' || :)
		else
			# The server prints "..skipping position recovery.." if started without wsrep.
			if grep 'skipping position recovery' "$wsrep_verbose_logfile"; then
				echo "WSREP: Position recovery skipped"
			else
				echo >&2 "WSREP: Failed to recover position: "
				exit 1
			fi
		fi
		rm "$wsrep_verbose_logfile"
	fi
	if [ -n "$PXC_SERVICE" ]; then
		function get_primary() {
			/var/lib/mysql/peer-list -on-start=/var/lib/mysql/get-pxc-state -service="$PXC_SERVICE" -protocol="$PEER_LIST_SRV_PROTOCOL" 2>&1 \
				| grep wsrep_ready:ON:wsrep_connected:ON:wsrep_local_state_comment:Synced:wsrep_cluster_status:Primary \
				| sort \
				| tail -1 \
				|| true
		}
		function node_recovery() {
			set -o xtrace
			echo "Recovery is in progress, please wait...."
			sed -i 's/wsrep_cluster_address=.*/wsrep_cluster_address=gcomm:\/\//g' /etc/mysql/node.cnf
			rm -f /tmp/recovery-case
			if [ -s "$grastate_loc" ]; then
				sed -i 's/safe_to_bootstrap: 0/safe_to_bootstrap: 1/g' "$grastate_loc"
			fi
			echo "Recovery was finished."
			# shellcheck disable=SC2086
			exec "$@" $wsrep_start_position_opt
		}
		function is_manual_recovery() {
			set +o xtrace
			recovery_file='/var/lib/mysql/sleep-forever'
			if [ -f "${recovery_file}" ]; then
				echo "The $recovery_file file is detected, node is going to infinity loop"
				echo "If you want to exit from infinity loop you need to remove $recovery_file file"
				for (( ; ; )); do
					if [ ! -f "${recovery_file}" ]; then
						exit 0
					fi
					sleep 3
				done
			fi
			set -o xtrace
		}

		is_primary_exists=$(get_primary)
		is_manual_recovery
		if [[ -z $is_primary_exists && -f $grastate_loc && $safe_to_bootstrap != 1 ]] \
			|| [[ -z $is_primary_exists && -f "${DATADIR}/gvwstate.dat" ]] \
			|| [[ -z $is_primary_exists && -f $grastate_loc && $safe_to_bootstrap == 1 && -n ${CLUSTER_JOIN} ]]; then
			trap '{ node_recovery "$@" ; }' USR1
			touch /tmp/recovery-case
			if [[ -z ${uuid} ]]; then
				uuid="00000000-0000-0000-0000-000000000000"
			fi
			if [[ -z ${seqno} ]]; then
				seqno="-1"
			fi

			set +o xtrace
			sleep 3

			echo "#####################################################FULL_PXC_CLUSTER_CRASH:$NODE_NAME#####################################################"
			echo 'You have the situation of a full PXC cluster crash. In order to restore your PXC cluster, please check the log'
			echo 'from all pods/nodes to find the node with the most recent data (the one with the highest sequence number (seqno).'
			echo "Cluster UUID: $uuid"
			echo "It is $NODE_NAME node with sequence number (seqno): $seqno"
			echo 'Cluster will recover automatically from the crash now.'
			echo 'If you have set spec.pxc.autoRecovery to false, run the following command to recover manually from this node:'
			echo "kubectl -n $POD_NAMESPACE exec $(hostname) -c pxc -- sh -c 'kill -s USR1 1'"
			#DO NOT CHANGE THE LINE BELOW. OUR AUTO-RECOVERY IS USING IT TO DETECT SEQNO OF CURRENT NODE. See K8SPXC-564
			echo "#####################################################LAST_LINE:$NODE_NAME:$uuid:$seqno:#####################################################"

			for (( ; ; )); do
				is_primary_exists=$(get_primary)
				if [ -n "$is_primary_exists" ]; then
					rm -f /tmp/recovery-case
					exit 0
				fi
			done
			set -o xtrace
		fi
	fi
fi

# shellcheck disable=SC1091
test -e /opt/percona/hookscript/hook.sh && source /opt/percona/hookscript/hook.sh

init_opt=""
if [[ -f /etc/mysql/init-file/init.sql ]]; then
	init_opt="--init-file=/etc/mysql/init-file/init.sql"
	echo "Using init-file: /etc/mysql/init-file/init.sql"
fi

# shellcheck disable=SC2086
exec "$@" ${wsrep_start_position_opt} ${init_opt}
