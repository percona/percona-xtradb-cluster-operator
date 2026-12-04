#!/bin/bash

# Takes a logical backup of a PXC cluster with MySQL Shell's dump-instance
# utility, straight to s3://$S3_BUCKET/$S3_BUCKET_PATH/. A complete dump ends
# with the @.done.json object.

set -o errexit
set -o xtrace

LIB_PATH='/opt/percona/backup/lib/pxc'
# shellcheck source=build/backup/lib/pxc/backup.sh
. ${LIB_PATH}/backup.sh
# shellcheck source=build/backup/lib/pxc/aws.sh
. ${LIB_PATH}/aws.sh
# shellcheck source=build/backup/lib/pxc/backup-source.sh
. ${LIB_PATH}/backup-source.sh
# shellcheck source=build/backup/lib/pxc/logical.sh
. ${LIB_PATH}/logical.sh

DESTINATION="s3://${S3_BUCKET}/${S3_BUCKET_PATH}"

# The user's dump options must not set these. The dump has to stay consistent
# (consistent, skipConsistencyChecks), and the storage, credentials and
# password are set by this script.
REFUSED_OPTIONS=(consistent skipConsistencyChecks "${FIXED_OPTIONS[@]}")

fail() {
	log 'ERROR' "$1"
	log 'ERROR' 'Backup was finished unsuccessful'
	exit 1
}

# check_dump_args fails when the user's dump options set an option this script
# refuses. create_invisible_pks is refused as a compatibility value because a
# dump taken with it makes the restore create invisible primary keys, which
# PXC does not apply the same way on every node.
check_dump_args() {
	refuse_args "${MYSQLSH_DUMP_EXTRA_ARGS}" MYSQLSH_DUMP_EXTRA_ARGS "${REFUSED_OPTIONS[@]}" || return 1

	local dump_args=${MYSQLSH_DUMP_EXTRA_ARGS,,}
	if [[ ${dump_args//-/_} == *create_invisible_pks* ]]; then
		log 'ERROR' 'MYSQLSH_DUMP_EXTRA_ARGS must not use the create_invisible_pks compatibility option'
		return 1
	fi
}

# clean_destination deletes what an earlier attempt of the job left in the
# destination: mysqlsh refuses to dump into a prefix that is not empty. Some
# S3-compatible stores (SeaweedFS) keep an empty <prefix>/ directory object
# after its contents are deleted, and mysqlsh counts it as a file, so it is
# deleted too.
clean_destination() {
	# shellcheck disable=SC2086
	aws ${AWS_S3_NO_VERIFY_SSL} s3 rm --only-show-errors --recursive "${DESTINATION}/"
	# shellcheck disable=SC2086
	aws ${AWS_S3_NO_VERIFY_SSL} s3api delete-object --bucket "${S3_BUCKET}" --key "${S3_BUCKET_PATH}/" >/dev/null
}

run_dump() {
	local node=$1

	local user_args=()
	read -r -a user_args <<<"${MYSQLSH_DUMP_EXTRA_ARGS}"

	# overridable defaults
	local defaults=()
	if ! has_arg "${MYSQLSH_DUMP_EXTRA_ARGS}" users; then
		defaults+=(--users=false)
	fi

	run_mysqlsh "${node}.${PXC_SERVICE}" -- util dump-instance "${S3_BUCKET_PATH}" \
		"${user_args[@]}" \
		"${defaults[@]}" \
		"--s3BucketName=${S3_BUCKET}" \
		"${S3_OPTIONS[@]}"
}

trap 'stop_mysqlsh; exit 143' TERM
trap 'stop_mysqlsh; exit 130' INT

require_tools mysqlsh aws mysql || fail 'The backup image must contain mysqlsh, aws and mysql'
check_dump_args || fail 'Refused MYSQLSH_DUMP_EXTRA_ARGS'

setup_s3

NODE_NAME=$(get_backup_source) || :
if [ -z "${NODE_NAME}" ]; then
	/opt/percona/peer-list -on-start=/opt/percona/backup/lib/pxc/get-pxc-state.sh -service="${PXC_SERVICE}"
	fail 'Cannot find node for backup'
fi

clean_destination

log 'INFO' "Logical backup of ${NODE_NAME} to ${DESTINATION} was started"

dump_status=0
run_dump "${NODE_NAME}" || dump_status=$?
if ((dump_status != 0)); then
	fail "mysqlsh exited with ${dump_status}"
fi

if ! s3_object_exists "${S3_BUCKET}" "${S3_BUCKET_PATH}/@.done.json"; then
	fail "@.done.json is missing in ${DESTINATION}"
fi

log 'INFO' 'Backup was finished successfully'
