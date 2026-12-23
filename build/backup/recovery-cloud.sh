#!/bin/bash

set -o errexit
set -o xtrace

LIB_PATH='/opt/percona/backup/lib/pxc'
# shellcheck source=build/backup/lib/pxc/check-version.sh
. ${LIB_PATH}/check-version.sh
# shellcheck source=build/backup/lib/pxc/vault.sh
. ${LIB_PATH}/vault.sh
# shellcheck source=build/backup/lib/pxc/aws.sh
. ${LIB_PATH}/aws.sh

# temporary fix for PXB-2784
XBCLOUD_ARGS="--curl-retriable-errors=7 $XBCLOUD_EXTRA_ARGS"

if [ -n "$VERIFY_TLS" ] && [[ $VERIFY_TLS == "false" ]]; then
	XBCLOUD_ARGS="--insecure ${XBCLOUD_ARGS}"
fi

if [ -n "$S3_BUCKET_URL" ]; then
	{ set +x; } 2>/dev/null
	s3_add_bucket_dest
	set -x
	# shellcheck disable=SC2086
	aws $AWS_S3_NO_VERIFY_SSL s3 ls "${S3_BUCKET_URL}"
elif [ -n "${BACKUP_PATH}" ]; then
	XBCLOUD_ARGS="${XBCLOUD_ARGS} --storage=azure"
fi

if [ -n "${AZURE_CONTAINER_NAME}" ]; then
	XBCLOUD_ARGS="${XBCLOUD_ARGS} --azure-container-name=${AZURE_CONTAINER_NAME}"
fi

# Extract --defaults-file from XB_EXTRA_ARGS if present and place it as the first argument
# This fixes the issue where --defaults-file must be the first argument for xtrabackup and innobackupex
DEFAULTS_FILE=""
REMAINING_XB_ARGS=""
if [[ $XB_EXTRA_ARGS =~ --defaults-file=([^[:space:]]+) ]]; then
	DEFAULTS_FILE="--defaults-file=${BASH_REMATCH[1]}"
	REMAINING_XB_ARGS=$(echo "$XB_EXTRA_ARGS" | sed 's/--defaults-file=[^[:space:]]*//g' | sed 's/^[[:space:]]*//' | sed 's/[[:space:]]*$//')
else
	REMAINING_XB_ARGS="$XB_EXTRA_ARGS"
fi

if [[ ${XTRABACKUP_ENABLED} == "true" ]]; then
	DEFAULTS_FILE=""
fi

if [[ -n $DEFAULTS_FILE ]]; then
	# --print-defaults can report a broken !include on stderr and still exit 0.
	if ! preflight=$(xtrabackup "$DEFAULTS_FILE" --print-defaults 2>&1 >/dev/null) \
		|| [[ $preflight == *'[ERROR]'* ]]; then
		echo "ERROR: preflight defaults file ${DEFAULTS_FILE#--defaults-file=}: $preflight" >&2
		exit 1
	fi
fi

rm -rf /datadir/*
tmp=$(mktemp --directory /datadir/pxc_sst_XXXX)

destination() {
	if [ -n "${S3_BUCKET_URL}" ]; then
		echo -n "s3://${S3_BUCKET_URL}"
	elif [ -n "${BACKUP_PATH}" ]; then
		echo -n "${BACKUP_PATH}"
	fi
}

incremental_destination() {
	local incr_path=$1
	if [ -n "${S3_BUCKET_URL}" ]; then
		echo -n "s3://${S3_BUCKET_URL%%/*}/${incr_path}"
	elif [ -n "${BACKUP_PATH}" ]; then
		echo -n "${incr_path}"
	fi
}

# fetch_object streams one object out of object storage into a directory.
fetch_object() {
	local src=$1
	local dest=$2

	# shellcheck disable=SC2086
	(
		set -o pipefail
		xbcloud get --parallel="$(grep -c processor /proc/cpuinfo)" ${XBCLOUD_ARGS} "${src}" \
			| xbstream -x -C "${dest}" --parallel="$(grep -c processor /proc/cpuinfo)" $XBSTREAM_EXTRA_ARGS
	)
}

fetch_object "$(destination).sst_info" "${tmp}" || true

XTRABACKUP_VERSION=$(get_xtrabackup_version)
if check_for_version "$XTRABACKUP_VERSION" '8.0.0'; then
	XBSTREAM_EXTRA_ARGS="$XBSTREAM_EXTRA_ARGS --decompress"
fi

fetch_object "$(destination)" "${tmp}"

set +o xtrace
if [[ -f "${tmp}/sst_info" ]]; then
	transition_key=$(vault_get "$tmp/sst_info")
	if [[ -n $transition_key && $transition_key != null ]]; then
		MYSQL_VERSION=$(parse_ini 'mysql-version' "$tmp/sst_info")
		if ! check_for_version "$MYSQL_VERSION" '5.7.29' \
			&& [[ $MYSQL_VERSION != '5.7.28-31-57.2' ]]; then

			# shellcheck disable=SC2016
			transition_key='$transition_key'
		fi

		transition_option="--transition-key=$transition_key"
		echo transition-key exists
	fi
fi

PXB_VAULT_PREPARE_ARGS=""
PXB_VAULT_MOVEBACK_ARGS=""

VAULT_CONFIG_FILE=""
VAULT_KEYRING_COMPONENT=/opt/percona/component_keyring.cnf

if [[ -f "/usr/lib64/mysql/plugin/component_keyring_file.cnf" ]]; then
	VAULT_CONFIG_FILE="/usr/lib64/mysql/plugin/component_keyring_file.cnf"
elif [[ -f "/etc/mysql/vault-keyring-secret/keyring_vault.conf" ]]; then
	VAULT_CONFIG_FILE="/etc/mysql/vault-keyring-secret/keyring_vault.conf"
fi

# Detect if we should use component-based keyring
# Check for:
# 1. XtraBackup 8.4.0+ (always uses components)
# 2. XtraBackup 8.0.25+ with component config (has "path" key in JSON format)
USE_COMPONENT_KEYRING=0

if check_for_version "$XTRABACKUP_VERSION" '8.4.0'; then
	# XtraBackup 8.4+ always uses components
	USE_COMPONENT_KEYRING=1
elif check_for_version "$XTRABACKUP_VERSION" '8.0.25' && [[ -f ${VAULT_CONFIG_FILE} ]]; then
	# XtraBackup 8.0.25+ supports components
	# Check if config is for component (has "path" key) vs plugin (has "vault_url" key)
	if grep -q '"path"' "${VAULT_CONFIG_FILE}"; then
		USE_COMPONENT_KEYRING=1
	fi
fi

if [[ -f ${VAULT_CONFIG_FILE} ]]; then
	if [[ ${USE_COMPONENT_KEYRING} -eq 1 ]]; then
		cp ${VAULT_CONFIG_FILE} ${VAULT_KEYRING_COMPONENT}
		PXB_VAULT_MOVEBACK_ARGS="--component-keyring-config=${VAULT_KEYRING_COMPONENT}"
		PXB_VAULT_PREPARE_ARGS="${PXB_VAULT_MOVEBACK_ARGS}"
	else
		PXB_VAULT_MOVEBACK_ARGS="--keyring-vault-config=${VAULT_CONFIG_FILE} --early-plugin-load=keyring_vault.so"

		# If backup-my.cnf does not contain plugin_load, then --prepare will fail if you pass the --keyring-vault-config option.
		if [[ -n "$(parse_ini 'plugin_load' "${tmp}/backup-my.cnf")" ]] && [[ -z $transition_key ]]; then
			PXB_VAULT_PREPARE_ARGS="--keyring-vault-config=${VAULT_CONFIG_FILE}"
		fi
	fi
fi

if [ -f "${tmp}/xtrabackup_keys" ]; then
	master_key_options="--generate-new-master-key"
fi

if ! check_for_version "$XTRABACKUP_VERSION" '8.0.0' \
	&& ! check_for_version "$XTRABACKUP_VERSION" '8.4.0'; then
	# shellcheck disable=SC2086
	innobackupex ${XB_USE_MEMORY+--use-memory=$XB_USE_MEMORY} --parallel="$(grep -c processor /proc/cpuinfo)" $REMAINING_XB_ARGS --decompress "$tmp"
	XB_EXTRA_ARGS="$XB_EXTRA_ARGS --binlog-info=ON"
fi

DEFAULTS_GROUP="--defaults-group=mysqld"
if [[ ${XTRABACKUP_ENABLED} == "true" ]]; then
	DEFAULTS_GROUP=""
fi

fetch_incremental() {
	local incr_path=$1
	local incrdir=$2

	fetch_object "$(incremental_destination "${incr_path}")" "${incrdir}"

	# For xtrabackup < 8.0 the stream is not decompressed by xbstream
	if ! check_for_version "$XTRABACKUP_VERSION" '8.0.0' \
		&& ! check_for_version "$XTRABACKUP_VERSION" '8.4.0'; then
		# shellcheck disable=SC2086
		innobackupex ${XB_USE_MEMORY+--use-memory=$XB_USE_MEMORY} --parallel="$(grep -c processor /proc/cpuinfo)" $REMAINING_XB_ARGS --decompress "${incrdir}"
	fi
}

prepare_incremental_chain() {
	echo "Restoring incremental chain onto base ${BACKUP_DEST:-$(destination)}"
	echo "Incrementals: ${BACKUP_INCREMENTALS_DEST}"

	echo "+ xtrabackup $DEFAULTS_FILE ${XB_USE_MEMORY+--use-memory=$XB_USE_MEMORY} --prepare --apply-log-only \
	$REMAINING_XB_ARGS --xtrabackup-plugin-dir=/usr/lib64/xtrabackup/plugin \
	--target-dir=$tmp ${PXB_VAULT_PREPARE_ARGS}"

	# shellcheck disable=SC2086
	xtrabackup $DEFAULTS_FILE ${XB_USE_MEMORY+--use-memory=$XB_USE_MEMORY} --prepare --apply-log-only \
		$REMAINING_XB_ARGS $transition_option \
		--xtrabackup-plugin-dir=/usr/lib64/xtrabackup/plugin --target-dir="$tmp" ${PXB_VAULT_PREPARE_ARGS}

	local incrementals
	IFS=',' read -r -a incrementals <<<"${BACKUP_INCREMENTALS_DEST}"
	local total=${#incrementals[@]}
	local count=0

	for incr_path in "${incrementals[@]}"; do
		count=$((count + 1))
		echo "Downloading incremental backup ${count}/${total}: ${incr_path}"

		local incrdir
		incrdir=$(mktemp --directory /datadir/pxc_incr_XXXX)
		fetch_incremental "${incr_path}" "${incrdir}"

		if [ "${count}" -lt "${total}" ]; then
			echo "+ xtrabackup $DEFAULTS_FILE ${XB_USE_MEMORY+--use-memory=$XB_USE_MEMORY} --prepare --apply-log-only \
			$REMAINING_XB_ARGS --xtrabackup-plugin-dir=/usr/lib64/xtrabackup/plugin \
			--target-dir=$tmp --incremental-dir=$incrdir ${PXB_VAULT_PREPARE_ARGS}"

			# shellcheck disable=SC2086
			xtrabackup $DEFAULTS_FILE ${XB_USE_MEMORY+--use-memory=$XB_USE_MEMORY} --prepare --apply-log-only \
				$REMAINING_XB_ARGS $transition_option \
				--xtrabackup-plugin-dir=/usr/lib64/xtrabackup/plugin --target-dir="$tmp" --incremental-dir="${incrdir}" ${PXB_VAULT_PREPARE_ARGS}
		else
			# The LAST incremental is prepared WITHOUT --apply-log-only so that
			# uncommitted transactions are rolled back and the dataset ends up
			# consistent.
			echo "+ xtrabackup $DEFAULTS_FILE ${XB_USE_MEMORY+--use-memory=$XB_USE_MEMORY} --prepare \
			$REMAINING_XB_ARGS --rollback-prepared-trx --xtrabackup-plugin-dir=/usr/lib64/xtrabackup/plugin \
			--target-dir=$tmp --incremental-dir=$incrdir ${PXB_VAULT_PREPARE_ARGS}"

			# shellcheck disable=SC2086
			xtrabackup $DEFAULTS_FILE ${XB_USE_MEMORY+--use-memory=$XB_USE_MEMORY} --prepare \
				$REMAINING_XB_ARGS $transition_option --rollback-prepared-trx \
				--xtrabackup-plugin-dir=/usr/lib64/xtrabackup/plugin --target-dir="$tmp" --incremental-dir="${incrdir}" ${PXB_VAULT_PREPARE_ARGS}
		fi
		rm -rf "${incrdir}"
	done
}

if [ -n "${BACKUP_INCREMENTALS_DEST:-}" ]; then
	prepare_incremental_chain
else
	echo "+ xtrabackup $DEFAULTS_FILE ${XB_USE_MEMORY+--use-memory=$XB_USE_MEMORY} --prepare \
	$REMAINING_XB_ARGS --rollback-prepared-trx  --xtrabackup-plugin-dir=/usr/lib64/xtrabackup/plugin \
	--target-dir=$tmp ${PXB_VAULT_PREPARE_ARGS}"

	# shellcheck disable=SC2086
	xtrabackup $DEFAULTS_FILE ${XB_USE_MEMORY+--use-memory=$XB_USE_MEMORY} --prepare \
		$REMAINING_XB_ARGS $transition_option --rollback-prepared-trx \
		--xtrabackup-plugin-dir=/usr/lib64/xtrabackup/plugin --target-dir="$tmp" ${PXB_VAULT_PREPARE_ARGS}
fi

echo "+ xtrabackup $DEFAULTS_FILE --defaults-group=mysqld --datadir=/datadir --move-back \
	$REMAINING_XB_ARGS --force-non-empty-directories $master_key_options \
	${PXB_VAULT_MOVEBACK_ARGS} --xtrabackup-plugin-dir=/usr/lib64/xtrabackup/plugin --target-dir=$tmp"

# shellcheck disable=SC2086
xtrabackup $DEFAULTS_FILE $DEFAULTS_GROUP --datadir=/datadir --move-back $REMAINING_XB_ARGS \
	--force-non-empty-directories $transition_option $master_key_options \
	${PXB_VAULT_MOVEBACK_ARGS} --xtrabackup-plugin-dir=/usr/lib64/xtrabackup/plugin --target-dir="$tmp"

rm -rf "$tmp"
