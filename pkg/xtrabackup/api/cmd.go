package api

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	goversion "github.com/hashicorp/go-version"
	"github.com/pkg/errors"
)

const (
	xtrabackupCmd = "xtrabackup"
	xbcloudCmd    = "xbcloud"

	defaultsFilePrefix      = "--defaults-file="
	defaultsExtraFilePrefix = "--defaults-extra-file="

	mergedDefaultsFile = "/tmp/xtrabackup-defaults.cnf"
)

type XBCloudAction string

const (
	XBCloudActionPut    XBCloudAction = "put"
	XBCloudActionDelete XBCloudAction = "delete"
	XBCloudActionGet    XBCloudAction = "get"
)

// NewXtrabackupCmd creates a new xtrabackup command
func (cfg *BackupConfig) NewXtrabackupCmd(
	ctx context.Context,
	user,
	password string,
	mysqlVersion *goversion.Version,
	withTablespaceEncryption bool,
	configDir string,
) (*exec.Cmd, error) {
	args, userFile := withoutDefaultsFile(cfg.xtrabackupArgs(user, password, mysqlVersion, withTablespaceEncryption))
	env := cfg.envs()
	defaultsArg, err := mergeDefaultsFiles(ctx, env, configDir, userFile)
	if err != nil {
		return nil, err
	}
	if defaultsArg != "" {
		// xtrabackup accepts a --defaults-file= or --defaults-extra-file= only as the first argument
		args = append([]string{defaultsArg}, args...)
	}
	cmd := exec.CommandContext(ctx, xtrabackupCmd, args...)
	cmd.Env = env
	return cmd, nil
}

func DefaultsFile(args []string) string {
	_, path := withoutDefaultsFile(args)
	return path
}

func withoutDefaultsFile(args []string) ([]string, string) {
	var rest []string
	var path string
	for _, arg := range args {
		if p, ok := strings.CutPrefix(arg, defaultsFilePrefix); ok {
			if path == "" {
				path = p
			}
			continue
		}
		rest = append(rest, arg)
	}
	return rest, path
}

// mergeDefaultsFiles merges the cluster configuration files and the file provided in --defaults-file.
func mergeDefaultsFiles(ctx context.Context, env []string, configDir, userFile string) (string, error) {
	var paths []string
	if configDir != "" {
		configFiles, err := filepath.Glob(filepath.Join(configDir, "*.cnf"))
		if err != nil {
			return "", errors.Wrap(err, "list cluster configuration files")
		}
		paths = configFiles
	}
	flag := defaultsExtraFilePrefix
	if userFile != "" {
		path, err := filepath.Abs(userFile)
		if err != nil {
			return "", errors.Wrap(err, "resolve defaults file path")
		}
		paths = append(paths, path)
		flag = defaultsFilePrefix
	}
	if len(paths) == 0 {
		return "", nil
	}

	var merged strings.Builder
	for _, path := range paths {
		if userFile != "" {
			if err := preflightDefaultsFile(ctx, env, path); err != nil {
				return "", err
			}
		}
		fmt.Fprintf(&merged, "!include %s\n", path)
	}
	if err := os.WriteFile(mergedDefaultsFile, []byte(merged.String()), 0o600); err != nil {
		return "", errors.Wrap(err, "write merged defaults file")
	}
	return flag + mergedDefaultsFile, nil
}

func preflightDefaultsFile(ctx context.Context, env []string, path string) error {
	cmd := exec.CommandContext(ctx, xtrabackupCmd, defaultsFilePrefix+path, "--print-defaults")
	cmd.Env = env
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	output := strings.TrimSpace(stderr.String())
	if err == nil && strings.Contains(output, "[ERROR]") {
		err = errors.New("reported an error")
	}
	return errors.Wrapf(err, "preflight defaults file %q: %s", path, output)
}

// NewXbcloudCmd creates a new xbcloud command. Optional files are appended after
// the destination; they are only meaningful for XBCloudActionGet, which fetches
// individual files out of an already uploaded backup.
func (cfg *BackupConfig) NewXbcloudCmd(ctx context.Context, action XBCloudAction, in io.Reader, files ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, xbcloudCmd, cfg.xbcloudArgs(action, files...)...)
	cmd.Env = cfg.envs()
	cmd.Stdin = in
	return cmd
}

func (cfg *BackupConfig) xbcloudArgs(action XBCloudAction, files ...string) []string {
	args := []string{string(action), "--parallel=10", "--curl-retriable-errors=7"}

	if !cfg.VerifyTls {
		args = append(args, "--insecure")
	}

	if cfg.ContainerOptions != nil && cfg.ContainerOptions.Args != nil {
		args = append(args, cfg.ContainerOptions.Args.Xbcloud...)
	}

	switch cfg.Type {
	case BackupStorageType_GCS:
		args = append(
			args,
			[]string{
				"--md5",
				"--storage=google",
				fmt.Sprintf("--google-bucket=%s", cfg.Gcs.Bucket),
				fmt.Sprintf("--google-access-key=%s", cfg.Gcs.AccessKey),
				fmt.Sprintf("--google-secret-key=%s", cfg.Gcs.SecretKey),
			}...,
		)
		if len(cfg.Gcs.EndpointUrl) > 0 {
			args = append(args, fmt.Sprintf("--google-endpoint=%s", cfg.Gcs.EndpointUrl))
		}
	case BackupStorageType_S3:
		args = append(
			args,
			[]string{
				"--md5",
				"--storage=s3",
				fmt.Sprintf("--s3-bucket=%s", cfg.S3.Bucket),
				fmt.Sprintf("--s3-region=%s", cfg.S3.Region),
				fmt.Sprintf("--s3-access-key=%s", cfg.S3.AccessKey),
				fmt.Sprintf("--s3-secret-key=%s", cfg.S3.SecretKey),
			}...,
		)
		if len(cfg.S3.SessionToken) > 0 {
			args = append(args, fmt.Sprintf("--s3-session-token=%s", cfg.S3.SessionToken))
		}
		if len(cfg.S3.EndpointUrl) > 0 {
			args = append(args, fmt.Sprintf("--s3-endpoint=%s", cfg.S3.EndpointUrl))
		}
		if cfg.S3.ForcePathStyle {
			args = append(args, "--s3-bucket-lookup=PATH")
		}
	case BackupStorageType_AZURE:
		args = append(
			args,
			[]string{
				"--storage=azure",
				fmt.Sprintf("--azure-storage-account=%s", cfg.Azure.StorageAccount),
				fmt.Sprintf("--azure-container-name=%s", cfg.Azure.ContainerName),
				fmt.Sprintf("--azure-access-key=%s", cfg.Azure.AccessKey),
			}...,
		)
		if len(cfg.Azure.EndpointUrl) > 0 {
			args = append(args, fmt.Sprintf("--azure-endpoint=%s", cfg.Azure.EndpointUrl))
		}
	}

	args = append(args, cfg.Destination)
	args = append(args, files...)

	return args
}

func (cfg *BackupConfig) xtrabackupArgs(user, pass string, mysqlVersion *goversion.Version, withTablespaceEncryption bool) []string {
	args := []string{
		"--backup",
		"--stream=xbstream",
		"--safe-slave-backup",
		"--slave-info",
		"--target-dir=/backup/",
		"--socket=/tmp/mysql.sock",
		fmt.Sprintf("--user=%s", user),
		fmt.Sprintf("--password=%s", pass),
	}
	if withTablespaceEncryption {
		args = append(args, "--generate-transition-key")

		vaultConfigFlag := "--keyring-vault-config=/etc/mysql/vault-keyring-secret/keyring_vault.conf"
		if mysqlVersion.Compare(goversion.Must(goversion.NewVersion("8.4.0"))) >= 0 {
			vaultConfigFlag = "--component-keyring-config=/etc/mysql/vault-keyring-secret/keyring_vault.conf"
		}
		args = append(args, vaultConfigFlag)
	}
	if cfg != nil && cfg.ContainerOptions != nil && cfg.ContainerOptions.Args != nil {
		args = append(args, cfg.ContainerOptions.Args.Xtrabackup...)
	}
	if cfg != nil && cfg.IncrementalLsn != "" {
		args = append(args, "--incremental-lsn="+cfg.IncrementalLsn)
	}
	return args
}

func (cfg *BackupConfig) envs() []string {
	envs := os.Environ()
	if cfg.ContainerOptions != nil {
		for _, env := range cfg.ContainerOptions.Env {
			envs = append(envs, fmt.Sprintf("%s=%s", env.Key, env.Value))
		}
	}
	return envs
}
