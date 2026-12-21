package naming

// BackupStorageCAFileDirectory is the path where the CA bundle file will be mounted in a container.
const (
	BackupStorageCAFileDirectory = "/etc/s3/certs"
	BackupStorageCAFileName      = "ca.crt"
)

const (
	PITRNotReady     = "pitr-not-ready"
	GapDetected      = "/tmp/gap-detected"
	TimelinePath     = "/tmp/pitr-timeline" // path to file with timeline
	LatestBackupPath = "/tmp/latest-backup"
)

const (
	BinVolumeMountPath        = "/opt/percona"
	BackupLogDir              = "/var/log/xtrabackup"
	MySQLUsersSecretMountPath = "/etc/mysql/mysql-users-secret"
	CustomConfigMountPath     = "/etc/xtrabackup/pxc-config"
	SSLInternalMountPath      = "/etc/mysql/ssl-internal"
	// XtrabackupCAMountPath has the CA the backup job checks the sidecar with.
	// Backup jobs already mount the whole ssl-internal secret at
	// SSLInternalMountPath, see backup.appendStorageSecret.
	XtrabackupCAMountPath = "/etc/mysql/xtrabackup-ca"
)
