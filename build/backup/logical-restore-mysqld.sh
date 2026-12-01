#!/bin/bash

# Runs the standalone mysqld of a logical restore job, on the data directory of
# the cluster's first PXC pod, while the cluster is stopped. The job's mysqlsh
# container loads the dump into it through 127.0.0.1:3306.
#
# Before it starts mysqld, the script:
# 1. removes the Galera state files, so that the cluster bootstraps from this
#    data directory under a new Galera UUID, and no node can join it by IST;
# 2. sets up the Vault keyring and the encryption options when the cluster
#    uses Vault, as the PXC entrypoint does.
#
# mysqld replaces the script (exec), so it gets the SIGTERM that stops the
# container and shuts down cleanly.

set -o errexit
set -o xtrace

DATADIR=/var/lib/mysql
VAULT_SECRET=/etc/mysql/vault-keyring-secret/keyring_vault.conf
SSL_DIR=/etc/mysql/ssl
SSL_INTERNAL_DIR=/etc/mysql/ssl-internal

# Tables without a primary key are refused by sql_require_primary_key, as PXC
# strict mode would refuse them: mysqlsh fails the load's dry run, before
# anything is dropped. Tables of other storage engines (MyISAM and similar) are
# restored as they were, as the running cluster allows creating them.

fail() {
	echo "ERROR: $1" >&2
	echo 'ERROR: mysqld of the logical restore was not started' >&2
	exit 1
}

check_datadir() {
	if [[ ! -d ${DATADIR} ]]; then
		fail "${DATADIR} does not exist, the data volume of the first PXC pod is not mounted"
	fi
	if [[ ! -f ${DATADIR}/mysql.ibd ]]; then
		fail "${DATADIR} has no MySQL data (mysql.ibd is missing), there is nothing to restore into"
	fi
}

check_server_id() {
	if [[ ! ${SERVER_ID} =~ ^[0-9]+$ ]]; then
		fail "SERVER_ID must be the server_id of the first PXC pod, got '${SERVER_ID}'"
	fi
}

remove_galera_state() {
	rm -fv "${DATADIR}/grastate.dat" "${DATADIR}/gvwstate.dat" "${DATADIR}/galera.cache"
}

# ssl_args adds to MYSQLD_ARGS the TLS files the PXC pods use: the internal
# certificate when there is one, otherwise the cluster's certificate, as
# pxc-configure-pxc.sh chooses them.
ssl_args() {
	local dir
	for dir in "${SSL_INTERNAL_DIR}" "${SSL_DIR}"; do
		if [[ -f ${dir}/ca.crt && -f ${dir}/tls.crt && -f ${dir}/tls.key ]]; then
			MYSQLD_ARGS+=("--ssl-ca=${dir}/ca.crt" "--ssl-cert=${dir}/tls.crt" "--ssl-key=${dir}/tls.key")
			return
		fi
	done
	echo 'No TLS certificate found, mysqld uses its own'
}

# vault_args sets up the Vault keyring and adds to MYSQLD_ARGS the encryption
# options that pxc-entrypoint.sh adds when the cluster has a Vault secret, so
# that the restored tables are encrypted as the cluster's own tables are.
vault_args() {
	if [[ ! -f ${VAULT_SECRET} ]]; then
		return
	fi

	case ${MYSQL_VERSION} in
		8.0)
			MYSQLD_ARGS+=(--early-plugin-load=keyring_vault.so "--keyring-vault-config=${VAULT_SECRET}")
			;;
		8.4)
			echo -n '{ "components": "file://component_keyring_vault" }' >"${DATADIR}/mysqld.my"
			cp "${VAULT_SECRET}" "${DATADIR}/component_keyring_vault.cnf"
			;;
	esac

	MYSQLD_ARGS+=(
		--default-table-encryption=ON
		--table-encryption-privilege-check=ON
		--innodb-undo-log-encrypt=ON
		--innodb-redo-log-encrypt=ON
		--binlog-encryption=ON
		--binlog-rotate-encryption-master-key-at-startup=ON
		--innodb-temp-tablespace-encrypt=ON
		--innodb-encrypt-online-alter-logs=ON
		--encrypt-tmp-files=ON
	)
	if [[ ${MYSQL_VERSION} == '8.0' ]]; then
		# pxc-entrypoint.sh sets it on 8.0 only: it makes 8.4 crash
		MYSQLD_ARGS+=(--innodb-parallel-dblwr-encrypt=ON)
	fi
}

MYSQL_VERSION=$(mysqld -V | awk '{print $3}' | awk -F'.' '{print $1"."$2}')
if [[ ! ${MYSQL_VERSION} =~ ^(8\.0|8\.4)$ ]]; then
	fail "Logical restores need PXC 8.0 or 8.4, the image has ${MYSQL_VERSION}"
fi

check_datadir
check_server_id

# - Galera is off; the job's mysqlsh container is the only client.
# - The PXC entrypoint is not run, so the options it adds for the cluster (GTID
#   mode, server_id, TLS, no replica start) are given here.
# - The load is not written to the binary log, as a physical restore is not.
# - PXC strict mode is off without Galera, so its primary key check is
#   enforced with sql_require_primary_key.
# - Restored events do not run during the restore.
MYSQLD_ARGS=(
	--wsrep-provider=none
	--bind-address=127.0.0.1
	--mysqlx=OFF
	--local-infile=ON
	--gtid-mode=ON
	--enforce-gtid-consistency=ON
	"--server-id=${SERVER_ID}"
	--skip-replica-start=ON
	--event-scheduler=OFF
	--disable-log-bin
	--sql-require-primary-key=ON
	--log-error-verbosity=3
)
ssl_args
vault_args

remove_galera_state

if ! mysqld --validate-config "${MYSQLD_ARGS[@]}"; then
	fail 'mysqld refused its configuration, see the errors above'
fi

exec mysqld "${MYSQLD_ARGS[@]}"
