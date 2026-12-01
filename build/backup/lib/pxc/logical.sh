#!/bin/bash

# Helpers shared by the logical backup and restore scripts, which run MySQL
# Shell (mysqlsh) against S3 storage.

# MYSQLSH_WORK_DIR holds mysqlsh's configuration and log, and every temporary
# file of the scripts. The jobs mount an emptyDir there.
MYSQLSH_WORK_DIR=${MYSQLSH_USER_CONFIG_HOME:-/tmp/mysqlsh}
export MYSQLSH_USER_CONFIG_HOME=${MYSQLSH_WORK_DIR}

# Options that point mysqlsh at a storage, or give it credentials or a
# password. The scripts set the ones they need themselves, and a user must not
# set any of them.
# shellcheck disable=SC2034
FIXED_OPTIONS=(
	s3BucketName s3EndpointOverride s3Region s3CredentialsFile s3ConfigFile s3Profile
	osBucketName osNamespace ociConfigFile ociProfile
	azureContainerName azureConfigFile azureStorageAccount azureStorageSasToken
	password passwordsFromStdin
)

# The process ID of the mysqlsh that run_mysqlsh waits for.
MYSQLSH_PID=''

# require_tools fails when any of the given commands is missing in the image.
require_tools() {
	local tool missing=()
	for tool in "$@"; do
		if ! command -v "${tool}" >/dev/null; then
			missing+=("${tool}")
		fi
	done
	if ((${#missing[@]} > 0)); then
		log 'ERROR' "Not found in the image: ${missing[*]}"
		return 1
	fi
}

# option_key prints the name of a command-line option in a form that is the
# same for every spelling mysqlsh accepts for it. mysqlsh takes the option
# name in camelCase or with '-' or '_' between the words, with any case for
# the first letter, and with its value after '=' or in the next argument:
# --consistent=false, --consistent false, --Consistent, --s3-bucket-name=x and
# --s3_bucket_name=x are all accepted. The key drops the leading dashes and the
# value, removes '-' and '_' and lowercases the rest, so it also matches some
# spellings that mysqlsh rejects, which is harmless.
option_key() {
	local key=${1%%=*}
	key=${key#"${key%%[!-]*}"}
	key=${key//[-_]/}
	printf '%s' "${key,,}"
}

# has_arg reports whether a string of command-line arguments sets any of the
# given options. Options are given by name, e.g. has_arg "$ARGS" users.
has_arg() {
	# the comparisons would fill the trace
	local xtrace=${-//[^x]/}
	{ set +x; } 2>/dev/null

	local -a args
	read -r -a args <<<"$1"
	shift

	local arg option found=1
	for arg in "${args[@]}"; do
		if [[ ${arg} != -* ]]; then
			continue
		fi
		for option in "$@"; do
			if [[ "$(option_key "${arg}")" == "$(option_key "${option}")" ]]; then
				found=0
				break 2
			fi
		done
	done

	if [[ -n ${xtrace} ]]; then
		set -x
	fi
	return "${found}"
}

# refuse_args fails, naming them, when a string of command-line arguments sets
# any of the given options.
#
# Usage: refuse_args "$MYSQLSH_LOAD_EXTRA_ARGS" MYSQLSH_LOAD_EXTRA_ARGS skipBinlog ...
refuse_args() {
	local user_args=$1
	local name=$2
	shift 2

	local option found=()
	for option in "$@"; do
		if has_arg "${user_args}" "${option}"; then
			found+=("${option}")
		fi
	done
	if ((${#found[@]} > 0)); then
		log 'ERROR' "${name} must not set these options: ${found[*]}"
		return 1
	fi
}

# setup_s3 gives the aws CLI and mysqlsh the storage's credentials and fills
# S3_OPTIONS with the mysqlsh options that select the bucket's endpoint and
# region. The bucket name itself is added by the caller.
setup_s3() {
	# aws configure writes the addressing style to the aws CLI's config file,
	# which must be writable whatever the user's home directory is.
	export AWS_CONFIG_FILE="${MYSQLSH_WORK_DIR}/aws-config"
	if [[ ${S3_FORCE_PATH} == 'true' ]]; then
		aws configure set default.s3.addressing_style path
	fi

	# Both the aws CLI and mysqlsh read the credentials from the environment.
	{ set +x; } 2>/dev/null
	if [[ -n ${ACCESS_KEY_ID} && -n ${SECRET_ACCESS_KEY} ]]; then
		export AWS_ACCESS_KEY_ID="${ACCESS_KEY_ID}"
		export AWS_SECRET_ACCESS_KEY="${SECRET_ACCESS_KEY}"
	fi
	if [[ -n ${S3_SESSION_TOKEN} ]]; then
		export AWS_SESSION_TOKEN="${S3_SESSION_TOKEN}"
	fi
	set -x

	# aws.sh sets AWS_REGION to the storage's region, or to its default, and
	# the aws CLI uses it. mysqlsh is given the same region, and the storage's
	# endpoint only when it has one, so that mysqlsh addresses AWS S3 as usual.
	S3_OPTIONS=("--s3Region=${AWS_REGION}")
	if [[ -n ${ENDPOINT} ]]; then
		S3_OPTIONS+=("--s3EndpointOverride=${ENDPOINT}")
	fi
}

# s3_object_exists reports whether the object s3://<bucket>/<key> exists.
s3_object_exists() {
	local bucket=$1
	local key=$2

	# shellcheck disable=SC2086
	aws ${AWS_S3_NO_VERIFY_SSL} s3api head-object --bucket "${bucket}" --key "${key}" >/dev/null
}

# run_mysqlsh runs mysqlsh as the xtrabackup user against the given PXC host,
# with the given arguments. The password is written to mysqlsh's standard
# input, so it is neither in the command line nor in the trace.
#
# mysqlsh runs in the background and the script waits for it, so that a
# SIGTERM or SIGINT trap of the script runs right away and not only after
# mysqlsh has finished. stop_mysqlsh stops it from such a trap.
run_mysqlsh() {
	local host=$1
	shift

	{ set +x; } 2>/dev/null
	printf '%s\n' "${PXC_PASS}" \
		| mysqlsh --uri="xtrabackup@${host}:3306" --passwords-from-stdin "$@" &
	MYSQLSH_PID=$!
	set -x

	local status=0
	wait "${MYSQLSH_PID}" || status=$?
	MYSQLSH_PID=''
	return "${status}"
}

# stop_mysqlsh stops the mysqlsh that run_mysqlsh is waiting for, if any.
stop_mysqlsh() {
	if [[ -n ${MYSQLSH_PID} ]]; then
		kill -TERM "${MYSQLSH_PID}" 2>/dev/null || :
		wait "${MYSQLSH_PID}" 2>/dev/null || :
		MYSQLSH_PID=''
	fi
}

# run_sql runs SQL as the xtrabackup user on the given PXC host with the mysql
# client: the given statements, or the client's standard input when none are
# given.
run_sql() {
	local host=$1
	local sql=$2

	local args=(--host="${host}" --port=3306 --user=xtrabackup --batch --skip-column-names)
	if [[ -n ${sql} ]]; then
		args+=(--execute="${sql}")
	fi

	local status=0
	{ set +x; } 2>/dev/null
	MYSQL_PWD="${PXC_PASS}" mysql "${args[@]}" || status=$?
	set -x
	return "${status}"
}
