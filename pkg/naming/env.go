package naming

// EnvXtrabackupUserPassword is the xtrabackup user's password in the sidecar
// and the backup job.
const EnvXtrabackupUserPassword = "XTRABACKUP_USER_PASS"

// EnvXtrabackupTLSDir is the folder with the sidecar's TLS files. When it is
// set, the sidecar serves TLS and the backup job checks the sidecar's
// certificate. The sidecar reads tls.crt and tls.key, the job reads ca.crt.
const EnvXtrabackupTLSDir = "XTRABACKUP_TLS_DIR"
