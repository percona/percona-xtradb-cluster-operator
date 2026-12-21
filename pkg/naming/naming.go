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
	// ContainerNameXtrabackup is the xtrabackup sidecar in PXC pods.
	ContainerNameXtrabackup = "xtrabackup"
)

const (
	DataVolumeName             = "datadir"
	BinVolumeName              = "bin"
	MySQLUsersSecretVolumeName = "mysql-users-secret-file"
	// XtrabackupUserSecretVolumeName is the volume with the xtrabackup user.
	XtrabackupUserSecretVolumeName = "xtrabackup-user-secret-file"
)
