#!/bin/bash

# Restores a logical backup, a MySQL Shell dump at s3://$S3_BUCKET_URL/, into
# the standalone mysqld of the restore job at $PXC_HOST, which runs on the data
# directory of the cluster's first PXC pod while the cluster is stopped:
#
# 1. drops the objects that the load is going to create, as reported by a dry
#    run of the same load, so that load filters in MYSQLSH_LOAD_EXTRA_ARGS
#    also limit what is dropped;
# 2. loads the dump with MySQL Shell's load-dump utility.

set -o errexit
set -o xtrace

LIB_PATH='/opt/percona/backup/lib/pxc'
# shellcheck source=build/backup/lib/pxc/backup.sh
. ${LIB_PATH}/backup.sh
# shellcheck source=build/backup/lib/pxc/aws.sh
. ${LIB_PATH}/aws.sh
# shellcheck source=build/backup/lib/pxc/logical.sh
. ${LIB_PATH}/logical.sh

PXC_HOST=${PXC_HOST:-127.0.0.1}
SOURCE="s3://${S3_BUCKET_URL%/}"
DRY_RUN_LOG="${MYSQLSH_WORK_DIR}/dry-run.log"
PRE_DROP_SQL="${MYSQLSH_WORK_DIR}/pre-drop.sql"

# The user's load options must not set these:
# - createInvisiblePKs: the tables get a schema the backed-up cluster never
#   had, and a PXC node that replicates such a load leaves the cluster;
# - skipBinlog: binary logging is off in the restore's mysqld; the option stays
#   refused so that its effect does not change silently if that changes;
# - ignoreExistingObjects: existing tables keep their definition and rows are
#   loaded with REPLACE, which fires existing triggers;
# - updateGtidSet: refuses a restore into the cluster the dump was taken from;
# - progressFile, resetProgress: every attempt loads the whole dump;
# - dryRun, loadDdl, loadData, loadIndexes: the load would not recreate, or
#   not completely, the objects the script drops before it;
# - the storage, credentials and password, which this script sets.
REFUSED_OPTIONS=(
	createInvisiblePKs skipBinlog ignoreExistingObjects updateGtidSet
	progressFile resetProgress
	dryRun loadDdl loadData loadIndexes
	"${FIXED_OPTIONS[@]}"
)
TRIGGER_FILTERS=(includeTriggers excludeTriggers)

# Messages of a dry run of load-dump about objects that already exist.
# shellcheck disable=SC2016
EXISTING_OBJECT_RE='^ERROR: Schema `(.*)` already contains an? (table|view|trigger|function|procedure|event) named `(.*)`$'
EXISTING_OBJECTS_SUMMARY=(
	'ERROR: One or more objects in the dump already exist in the destination database. You must either DROP these objects or exclude them from the load.'
	"ERROR: While 'Checking for pre-existing objects': Duplicate objects found in destination database"
)

fail() {
	log 'ERROR' "$1"
	log 'ERROR' 'Restore was finished unsuccessful'
	exit 1
}

# parse_source splits S3_BUCKET_URL, <bucket>/<path to the dump>, into BUCKET
# and DUMP_PATH.
parse_source() {
	local url=${S3_BUCKET_URL%/}
	BUCKET=${url%%/*}
	DUMP_PATH=${url#*/}
	if [[ ${url} != */* || -z ${BUCKET} || -z ${DUMP_PATH} ]]; then
		fail "S3_BUCKET_URL must be <bucket>/<path>, got '${S3_BUCKET_URL}'"
	fi
}

# check_dump fails when the dump is incomplete, or was taken with the
# create_invisible_pks compatibility option, which makes the load create
# invisible primary keys (see createInvisiblePKs above).
check_dump() {
	if ! s3_object_exists "${BUCKET}" "${DUMP_PATH}/@.done.json"; then
		fail "@.done.json is missing in ${SOURCE}, the backup is incomplete or cannot be read"
	fi

	local metadata="${MYSQLSH_WORK_DIR}/dump-metadata.json"
	# shellcheck disable=SC2086
	aws ${AWS_S3_NO_VERIFY_SSL} s3 cp --only-show-errors "${SOURCE}/@.json" "${metadata}" \
		|| fail "Cannot read ${SOURCE}/@.json"
	if jq -e 'any(.compatibilityOptions[]?; . == "create_invisible_pks")' "${metadata}" >/dev/null; then
		fail 'The dump was taken with the create_invisible_pks compatibility option, which cannot be loaded into PXC'
	fi
}

# remove_options prints, one per line, the given arguments without the
# options named in the first argument, a space-separated list, including an
# option's value when it is given in the next argument.
remove_options() {
	local options=$1
	shift

	local -a names
	read -r -a names <<<"${options}"

	local arg skip_value=false
	for arg in "$@"; do
		if [[ ${skip_value} == true ]]; then
			skip_value=false
			if [[ ${arg} != -* ]]; then
				continue
			fi
		fi
		if [[ ${arg} == -* ]] && has_arg "${arg}" "${names[@]}"; then
			if [[ ${arg} != *=* ]]; then
				skip_value=true
			fi
			continue
		fi
		printf '%s\n' "${arg}"
	done
}

# set_load_args fills LOAD_ARGS with the arguments of the load: the given
# user's arguments and the fixed options.
set_load_args() {
	LOAD_ARGS=(
		-- util load-dump "${DUMP_PATH}"
		"$@"
		--progressFile=
		"--s3BucketName=${BUCKET}"
		"${S3_OPTIONS[@]}"
	)
}

# quote_identifier prints a name quoted with backticks.
quote_identifier() {
	# shellcheck disable=SC2016
	printf '`%s`' "${1//\`/\`\`}"
}

# existing_objects writes to the given file a DROP statement for every object
# that the load with the given user's arguments is going to create and that
# already exists.
#
# It runs the same load with dryRun=true. The dry run applies the load
# filters, checks every object it would create against the database, and
# reports each one that exists. A table or a view is dropped with both DROP
# TABLE and DROP VIEW: the dry run reports a table of the dump that exists as a
# view as a table, and each statement does nothing when the object is of the
# other kind.
existing_objects() {
	local output=$1
	shift

	set_load_args "$@"
	local status=0
	run_mysqlsh "${PXC_HOST}" "${LOAD_ARGS[@]}" --dryRun=true >/dev/null 2>"${DRY_RUN_LOG}" || status=$?

	# mysqlsh colours its messages even when the output is not a terminal
	sed -i 's/\x1b\[[0-9;]*m//g' "${DRY_RUN_LOG}"
	cat "${DRY_RUN_LOG}"

	{ set +x; } 2>/dev/null
	local line kind schema name found_summary=false
	: >"${output}"
	while IFS= read -r line; do
		if [[ ${line} =~ ${EXISTING_OBJECT_RE} ]]; then
			schema=$(quote_identifier "${BASH_REMATCH[1]}")
			kind=${BASH_REMATCH[2]}
			name=$(quote_identifier "${BASH_REMATCH[3]}")
			case ${kind} in
				table | view)
					printf 'DROP TABLE IF EXISTS %s.%s;\n' "${schema}" "${name}" >>"${output}"
					printf 'DROP VIEW IF EXISTS %s.%s;\n' "${schema}" "${name}" >>"${output}"
					;;
				*)
					printf 'DROP %s IF EXISTS %s.%s;\n' "${kind^^}" "${schema}" "${name}" >>"${output}"
					;;
			esac
		elif [[ ${line} == "${EXISTING_OBJECTS_SUMMARY[0]}" || ${line} == "${EXISTING_OBJECTS_SUMMARY[1]}" ]]; then
			found_summary=true
		elif [[ ${line} == *ERROR* ]]; then
			log 'ERROR' "Unexpected message from the dry run of the load: ${line}"
			return 1
		fi
	done <"${DRY_RUN_LOG}"
	set -x

	if ((status != 0)) && [[ ${found_summary} != true ]]; then
		log 'ERROR' "The dry run of the load failed with ${status}"
		return 1
	fi
}

# check_trigger_filters fails when the user's trigger filters leave out a
# trigger of a table that is going to be dropped and loaded: the trigger exists
# now, goes away with its table, and the load does not create it again. It
# compares the triggers the dry run reports with and without the trigger
# filters.
check_trigger_filters() {
	local drops=$1

	local -a user_args=() unfiltered_args=()
	read -r -a user_args <<<"${MYSQLSH_LOAD_EXTRA_ARGS}"
	mapfile -t unfiltered_args < <(remove_options "${TRIGGER_FILTERS[*]}" "${user_args[@]}")

	local unfiltered="${MYSQLSH_WORK_DIR}/pre-drop-unfiltered.sql"
	existing_objects "${unfiltered}" "${unfiltered_args[@]}" || return 1

	local lost
	lost=$(grep '^DROP TRIGGER ' "${unfiltered}" | grep -vxF -f <(grep '^DROP TRIGGER ' "${drops}") || :)
	if [[ -n ${lost} ]]; then
		log 'ERROR' "The trigger filters in MYSQLSH_LOAD_EXTRA_ARGS leave out existing triggers of tables that are going to be recreated. They would be dropped with their tables and not loaded again: ${lost//$'\n'/ }"
		return 1
	fi
}

# pre_drop drops the objects that the load is going to create.
pre_drop() {
	local -a user_args=()
	read -r -a user_args <<<"${MYSQLSH_LOAD_EXTRA_ARGS}"

	local drops="${MYSQLSH_WORK_DIR}/pre-drop-objects.sql"
	existing_objects "${drops}" "${user_args[@]}" || fail 'The dry run of the load failed, nothing was dropped or loaded'

	if has_arg "${MYSQLSH_LOAD_EXTRA_ARGS}" "${TRIGGER_FILTERS[@]}"; then
		check_trigger_filters "${drops}" || fail 'Refused MYSQLSH_LOAD_EXTRA_ARGS'
	fi

	if [[ ! -s ${drops} ]]; then
		log 'INFO' 'None of the objects the load is going to create exists, nothing to drop'
		return
	fi

	{
		echo 'SET SESSION foreign_key_checks=0;'
		cat "${drops}"
	} >"${PRE_DROP_SQL}"
	log 'INFO' 'Dropping the objects the load is going to create:'
	cat "${PRE_DROP_SQL}"

	run_sql "${PXC_HOST}" <"${PRE_DROP_SQL}" || fail 'Cannot drop the objects the load is going to create'
}

on_exit() {
	local status=$?
	stop_mysqlsh
	exit "${status}"
}

run_load() {
	local -a user_args=()
	read -r -a user_args <<<"${MYSQLSH_LOAD_EXTRA_ARGS}"
	set_load_args "${user_args[@]}"

	local status=0
	run_mysqlsh "${PXC_HOST}" "${LOAD_ARGS[@]}" || status=$?
	if ((status != 0)); then
		fail "mysqlsh exited with ${status}"
	fi
}

trap on_exit EXIT
trap 'exit 143' TERM
trap 'exit 130' INT

require_tools mysqlsh aws jq mysql || fail 'The backup image must contain mysqlsh, aws, jq and mysql'
refuse_args "${MYSQLSH_LOAD_EXTRA_ARGS}" MYSQLSH_LOAD_EXTRA_ARGS "${REFUSED_OPTIONS[@]}" \
	|| fail 'Refused MYSQLSH_LOAD_EXTRA_ARGS'

parse_source
setup_s3
check_dump

log 'INFO' "Logical restore from ${SOURCE} to ${PXC_HOST} was started"

pre_drop
run_load

log 'INFO' 'Restore was finished successfully'
