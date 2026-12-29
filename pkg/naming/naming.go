package naming

const (
	annotationPrefix         = "percona.com/"
	internalAnnotationPrefix = "internal." + annotationPrefix
)

const (
	FinalizerDeleteSSL            = annotationPrefix + "delete-ssl"
	FinalizerDeletePxcPodsInOrder = annotationPrefix + "delete-pxc-pods-in-order"
	FinalizerDeleteProxysqlPvc    = annotationPrefix + "delete-proxysql-pvc"
	FinalizerDeletePxcPvc         = annotationPrefix + "delete-pxc-pvc"
	FinalizerDeleteBackup         = annotationPrefix + "delete-backup"
	FinalizerReleaseLock          = internalAnnotationPrefix + "release-lock"
	FinalizerKeepJob              = internalAnnotationPrefix + "keep-job"
)

const (
	AnnotationReplicationPassOutdated        = internalAnnotationPrefix + "replication-pass-outdated"
	AnnotationReplicationChannelPassOutdated = internalAnnotationPrefix + "replication-channel-pass-outdated"
	AnnotationProxySQLMonitorPassOutdated    = internalAnnotationPrefix + "proxysql-monitor-pass-outdated"
	// AnnotationBaseBackupName records the object-storage leaf name of the full
	// backup an incremental backup is chained to.
	AnnotationBaseBackupName = annotationPrefix + "base-backup-name"
)

const (
	OperatorController           = "pxc-controller"
	OperatorWebhookTLSSecretName = "pxc-webhook-ssl"
)

const (
	EventStorageClassNotSupportResize  = "StorageClassNotSupportResize"
	EventExceededQuota                 = "ExceededQuota"
	EventPVCStorageSizeMismatch        = "PVCStorageSizeMismatch"
	EventAutoConfigFallback            = "AutoConfigFallback"
	EventAutoConfigInsufficientStorage = "AutoConfigInsufficientStorage"
	EventAutoConfigVersionMismatch     = "AutoConfigVersionMismatch"
	EventMySQLConfigSyncFailed         = "MySQLConfigSyncFailed"
	EventMySQLConfigApplied            = "MySQLConfigApplied"
	EventMySQLConfigRestart            = "MySQLConfigRestart"
)

const (
	ContainerNamePXC = "pxc"
)

const (
	DataVolumeName                 = "datadir"
	BinVolumeName                  = "bin"
	PMMTmpVolumeName               = "pmm-tmp"
	MySQLUsersSecretVolumeName     = "mysql-users-secret-file"
	XtrabackupUserSecretVolumeName = "xtrabackup-user-secret-file"
)
