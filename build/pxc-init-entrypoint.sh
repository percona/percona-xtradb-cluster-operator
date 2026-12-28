#!/bin/bash

set -o errexit
set -o xtrace

install -o "$(id -u)" -g "$(id -g)" -m 0755 -D /pxc-entrypoint.sh /var/lib/mysql/pxc-entrypoint.sh
install -o "$(id -u)" -g "$(id -g)" -m 0755 -D /pxc-configure-pxc.sh /var/lib/mysql/pxc-configure-pxc.sh
install -o "$(id -u)" -g "$(id -g)" -m 0755 -D /liveness-check.sh /var/lib/mysql/liveness-check.sh
install -o "$(id -u)" -g "$(id -g)" -m 0755 -D /readiness-check.sh /var/lib/mysql/readiness-check.sh
install -o "$(id -u)" -g "$(id -g)" -m 0755 -D /peer-list /var/lib/mysql/peer-list
install -o "$(id -u)" -g "$(id -g)" -m 0755 -D /xtrabackup-server-sidecar /var/lib/mysql/xtrabackup-server-sidecar
install -o "$(id -u)" -g "$(id -g)" -m 0755 -D /get-pxc-state /var/lib/mysql/get-pxc-state
install -o "$(id -u)" -g "$(id -g)" -m 0755 -D /pmm-prerun.sh /var/lib/mysql/pmm-prerun.sh
install -o "$(id -u)" -g "$(id -g)" -m 0755 -D /mysql-state-monitor /var/lib/mysql/mysql-state-monitor
install -o "$(id -u)" -g "$(id -g)" -m 0755 -D /wsrep_cmd_notify_handler.sh /var/lib/mysql/wsrep_cmd_notify_handler.sh
install -o "$(id -u)" -g "$(id -g)" -m 0755 -D /prepare_restored_cluster.sh /var/lib/mysql/prepare_restored_cluster.sh

# /pmm-tmp is mounted only in pods with pmm-client. pmm-agent-entrypoint exits if
# the pmm-agent config is missing at startup, so create an empty one.
# pmm-client runs as a different user and later writes credentials to the file.
# With a pod fsGroup the volume is setgid, so the file gets the fsGroup, which every
# container in the pod has: group access is enough. Without an fsGroup the users
# share no group, so others need write access.
if [ -d /pmm-tmp ] && [ ! -e /pmm-tmp/pmm-agent.yaml ]; then
	touch /pmm-tmp/pmm-agent.yaml
	if [ -g /pmm-tmp ]; then
		chmod 0660 /pmm-tmp/pmm-agent.yaml
	else
		chmod 0666 /pmm-tmp/pmm-agent.yaml
	fi
fi

if [ -d /opt/percona ]; then
	cp -a /logcollector /opt/percona/
	chown -R "$(id -u)":"$(id -g)" /opt/percona/logcollector
	chmod -R 0755 /opt/percona/logcollector
fi
