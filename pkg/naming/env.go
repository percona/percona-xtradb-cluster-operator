package naming

const EnvXtrabackupUserPassword = "XTRABACKUP_USER_PASS"

// EnvXtrabackupTLSDirs lists the folders with the cluster's TLS files, see
// XtrabackupTLSDirs. When it is set, the sidecar serves TLS and the backup job
// checks the sidecar's certificate. The sidecar reads tls.crt and tls.key, the
// job reads ca.crt.
const EnvXtrabackupTLSDirs = "XTRABACKUP_TLS_DIRS"
