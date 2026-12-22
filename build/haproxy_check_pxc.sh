#!/bin/bash

PXC_SERVER_IP=$3

PXC_SERVER_PORT='33062'
path_to_haproxy_cfg='/etc/haproxy/pxc'

MONITOR_USER='monitor'
MONITOR_PASSWORD=$(/bin/cat /etc/mysql/mysql-users-secret/monitor)

PATH_TO_SECRET='/etc/mysql/haproxy-env-secret'
if [ -f "$PATH_TO_SECRET/HA_CONNECTION_TIMEOUT" ]; then
	CUSTOM_TIMEOUT=$(/bin/cat $PATH_TO_SECRET/HA_CONNECTION_TIMEOUT)
fi

if [ -f "$PATH_TO_SECRET/OK_IF_DONOR" ]; then
	OK_IF_DONOR=$(/bin/cat $PATH_TO_SECRET/OK_IF_DONOR)
fi

if [ -f "$PATH_TO_SECRET/VERBOSE" ]; then
	VERBOSE=$(/bin/cat $PATH_TO_SECRET/VERBOSE)
fi

VERBOSE=${VERBOSE:-1}
TIMEOUT=${CUSTOM_TIMEOUT:-10}
DONOR_IS_OK=${OK_IF_DONOR:-0}
MYSQL_CMDLINE="/usr/bin/timeout $TIMEOUT /usr/bin/mysql -nNB -u$MONITOR_USER"

AVAILABLE_NODES=1
if [ -f "$path_to_haproxy_cfg/AVAILABLE_NODES" ]; then
	AVAILABLE_NODES=$(/bin/cat $path_to_haproxy_cfg/AVAILABLE_NODES)
fi

log() {
	local address=$1
	local port=$2
	local message=$3
	local should_log=$4

	if [ "$should_log" -eq 1 ]; then
		local date=$(/usr/bin/date +"%d/%b/%Y:%H:%M:%S.%3N")
		echo "{\"time\":\"${date}\", \"backend_source_ip\": \"${address}\", \"backend_source_port\": \"${port}\", \"message\": \"${message}\"}"
	fi
}

# One query instead of a SHOW per value. The performance_schema tables used here
# answer on PXC 5.7, 8.0 and 8.4, also with performance_schema=OFF and
# show_compatibility_56=ON. Row order differs between versions (5.7 returns
# global_status rows in another order), so values are read by name, not position.
PXC_NODE_STATUS_QUERY="SELECT VARIABLE_NAME, VARIABLE_VALUE FROM performance_schema.global_status \
	WHERE VARIABLE_NAME IN ('wsrep_local_state', 'wsrep_cluster_status') \
	UNION ALL \
	SELECT VARIABLE_NAME, VARIABLE_VALUE FROM performance_schema.global_variables \
	WHERE VARIABLE_NAME IN ('pxc_maint_mode', 'wsrep_reject_queries', 'wsrep_sst_donor_rejects_queries');"

PXC_NODE_STATUS_ROWS=$(MYSQL_PWD="${MONITOR_PASSWORD}" $MYSQL_CMDLINE -h "$PXC_SERVER_IP" -P "$PXC_SERVER_PORT" -e "$PXC_NODE_STATUS_QUERY")

declare -A PXC_NODE_STATUS
while IFS=$'\t' read -r name value; do
	[[ -n $name ]] || continue # empty output when the node is unreachable
	PXC_NODE_STATUS[${name,,}]=$value
done <<<"$PXC_NODE_STATUS_ROWS"

WSREP_LOCAL_STATE=${PXC_NODE_STATUS[wsrep_local_state]}
PXC_MAINT_MODE=${PXC_NODE_STATUS[pxc_maint_mode]}
WSREP_CLUSTER_STATUS=${PXC_NODE_STATUS[wsrep_cluster_status]}
WSREP_REJECT_QUERIES=${PXC_NODE_STATUS[wsrep_reject_queries]}
WSREP_SST_DONOR_REJECTS_QUERIES=${PXC_NODE_STATUS[wsrep_sst_donor_rejects_queries]}

status_log="The following values are used for PXC node $PXC_SERVER_IP in backend $HAPROXY_PROXY_NAME: "
status_log+="wsrep_local_state is ${WSREP_LOCAL_STATE}; pxc_maint_mod is ${PXC_MAINT_MODE}; wsrep_cluster_status is ${WSREP_CLUSTER_STATUS}; wsrep_reject_queries is ${WSREP_REJECT_QUERIES}; wsrep_sst_donor_rejects_queries is ${WSREP_SST_DONOR_REJECTS_QUERIES}; $AVAILABLE_NODES nodes are available"

if [[ ${WSREP_CLUSTER_STATUS} == 'Primary' && (${WSREP_LOCAL_STATE} -eq 4
	|| ${WSREP_LOCAL_STATE} -eq 2 && (${AVAILABLE_NODES} -le 1 || ${DONOR_IS_OK} -eq 1))
	&& ${PXC_MAINT_MODE} == 'DISABLED' && ${WSREP_REJECT_QUERIES} == 'NONE' && ${WSREP_SST_DONOR_REJECTS_QUERIES} == 'OFF' ]]
then
	log "$PXC_SERVER_IP" "$PXC_SERVER_PORT" "$status_log" "$VERBOSE"
	log "$PXC_SERVER_IP" "$PXC_SERVER_PORT" "PXC node $PXC_SERVER_IP for backend $HAPROXY_PROXY_NAME is ok" "$VERBOSE"
	exit 0
else
	log "$PXC_SERVER_IP" "$PXC_SERVER_PORT" "$status_log" 1
	log "$PXC_SERVER_IP" "$PXC_SERVER_PORT" "PXC node $PXC_SERVER_IP for backend $HAPROXY_PROXY_NAME is not ok" 1
	exit 1
fi
