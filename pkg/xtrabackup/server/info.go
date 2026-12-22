package server

import (
	"bufio"
	"bytes"
	"context"
	stderrors "errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/go-logr/logr"
	"github.com/pkg/errors"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/percona/percona-xtradb-cluster-operator/pkg/xtrabackup/api"
)

const (
	xbstreamCmd     = "xbstream"
	checkpointsFile = "xtrabackup_checkpoints"
	// backupMyCnfFile holds the configuration of the server the backup was
	// taken from, including its server_uuid.
	backupMyCnfFile = "backup-my.cnf"
)

// compressExtensions lists the file extensions produced by the compression
// algorithms xtrabackup supports.
var compressExtensions = []string{".zst", ".lz4"}

// GetBackupInfo reads the bookkeeping files of an already uploaded backup and
// returns its LSN values, the server_uuid it was taken from, and the
// server_uuid of this node. It does not judge whether the two match: the caller
// decides what to do about that.
func (s *appServer) GetBackupInfo(ctx context.Context, req *api.GetBackupInfoRequest) (*api.BackupInfo, error) {
	log := s.log.WithName("xtrabackup-server").WithName("GetBackupInfo")

	cfg := req.GetBackupConfig()
	if cfg == nil {
		return nil, status.Error(codes.InvalidArgument, "backup_config is required")
	}

	log = log.WithValues("namespace", s.namespace, "destination", cfg.Destination, "storage", cfg.Type)

	checkpoints, err := s.fetchFirstCandidate(ctx, log, cfg, checkpointsFile)
	if err != nil {
		return nil, err
	}

	info, err := parseBackupInfo(bytes.NewReader(checkpoints))
	if err != nil {
		return nil, errors.Wrapf(err, "parse %s from %s", checkpointsFile, cfg.Destination)
	}

	myCnf, err := s.fetchFirstCandidate(ctx, log, cfg, backupMyCnfFile)
	if err != nil {
		return nil, err
	}

	info.BackupServerUuid, err = parseServerUUID(bytes.NewReader(myCnf))
	if err != nil {
		return nil, errors.Wrapf(err, "parse %s from %s", backupMyCnfFile, cfg.Destination)
	}

	if !req.GetSkipNodeServerUuid() {
		password, err := getUserPassword()
		if err != nil {
			return nil, errors.Wrap(err, "get backup user password")
		}

		// A node whose mysqld cannot be reached could not take a backup either, so
		// this is reported as transient rather than as an answer about the backup.
		info.NodeServerUuid, err = readServerUUID(ctx, password)
		if err != nil {
			return nil, status.Errorf(codes.Unavailable, "read this node's server_uuid: %v", err)
		}
	}

	log.Info("Read backup info",
		"toLSN", info.ToLsn,
		"backupServerUUID", info.BackupServerUuid,
		"nodeServerUUID", info.NodeServerUuid)

	return info, nil
}

// fetchFirstCandidate returns the contents of base as stored in the backup.
// Compression and encryption each add a suffix to the stored name, so every
// variant is probed and the first that comes back wins.
func (s *appServer) fetchFirstCandidate(
	ctx context.Context,
	log logr.Logger,
	cfg *api.BackupConfig,
	base string,
) ([]byte, error) {
	candidates := infoFileCandidates(base)
	probeErrs := make([]error, 0, len(candidates))
	for _, candidate := range candidates {
		data, err := s.fetchBackupFile(ctx, log, cfg, candidate)
		if err != nil {
			log.V(1).Info("Failed to read backup file candidate", "file", candidate, "error", err.Error())
			probeErrs = append(probeErrs, errors.Wrapf(err, "file %s", candidate))
			continue
		}

		return data, nil
	}

	return nil, errors.Wrapf(stderrors.Join(probeErrs...), "read %s from %s", base, cfg.Destination)
}

func (s *appServer) fetchBackupFile(
	ctx context.Context,
	log logr.Logger,
	cfg *api.BackupConfig,
	file string,
) ([]byte, error) {
	tmpDir, err := os.MkdirTemp("", "xb-info-*")
	if err != nil {
		return nil, errors.Wrap(err, "create temp dir")
	}
	defer os.RemoveAll(tmpDir) //nolint:errcheck

	xbcloud := cfg.NewXbcloudCmd(ctx, api.XBCloudActionGet, nil, file)
	xbstream := exec.CommandContext(ctx, xbstreamCmd, xbstreamExtractArgs(cfg, tmpDir)...)

	var xbcloudErr, xbstreamErr bytes.Buffer
	xbcloud.Stderr = &xbcloudErr
	xbstream.Stderr = &xbstreamErr

	xbcloudOut, err := xbcloud.StdoutPipe()
	if err != nil {
		return nil, errors.Wrap(err, "xbcloud stdout pipe failed")
	}
	xbstream.Stdin = xbcloudOut

	log.V(1).Info(
		"Fetching backup info file",
		"file", file,
		"xbcloudCmd", sanitizeCmd(xbcloud),
		"xbstreamCmd", sanitizeCmd(xbstream),
	)

	if err := streamThrough(xbcloud, xbstream, xbcloudOut, &xbcloudErr, &xbstreamErr); err != nil {
		return nil, err
	}

	data, err := os.ReadFile(filepath.Join(tmpDir, extractedFileName(file)))
	if err != nil {
		return nil, errors.Wrap(err, "read extracted file")
	}

	return data, nil
}

func infoFileCandidates(base string) []string {
	candidates := []string{base}
	for _, ext := range compressExtensions {
		candidates = append(candidates, base+ext)
	}
	candidates = append(candidates, base+".xbcrypt")
	for _, ext := range compressExtensions {
		candidates = append(candidates, base+ext+".xbcrypt")
	}
	return candidates
}

func extractedFileName(file string) string {
	file = strings.TrimSuffix(file, ".xbcrypt")
	for _, ext := range compressExtensions {
		file = strings.TrimSuffix(file, ext)
	}
	return file
}

// streamThrough runs producer with its output piped into consumer and waits for
// both, reporting whichever failed.
func streamThrough(
	producer, consumer *exec.Cmd,
	producerOut io.Closer,
	producerErr, consumerErr *bytes.Buffer,
) error {
	if err := producer.Start(); err != nil {
		return errors.Wrapf(err, "failed to start %s", filepath.Base(producer.Path))
	}

	stopProducer := func() {
		_ = producerOut.Close()
		if producer.Process != nil {
			_ = producer.Process.Kill()
		}
		_ = producer.Wait()
	}

	if err := consumer.Start(); err != nil {
		stopProducer()
		return errors.Wrapf(err, "failed to start %s", filepath.Base(consumer.Path))
	}

	if err := consumer.Wait(); err != nil {
		stopProducer()
		return errors.Wrapf(err, "%s failed: %s", filepath.Base(consumer.Path), consumerErr.String())
	}

	if err := producer.Wait(); err != nil {
		return errors.Wrapf(err, "%s failed: %s", filepath.Base(producer.Path), producerErr.String())
	}

	return nil
}

func xbstreamExtractArgs(cfg *api.BackupConfig, dir string) []string {
	args := []string{"-x", "--decompress"}
	args = append(args, xbstreamDecryptArgs(cfg)...)
	return append(args, "-C", dir)
}

func xbstreamDecryptArgs(cfg *api.BackupConfig) []string {
	xtrabackupArgs := cfg.GetContainerOptions().GetArgs().GetXtrabackup()

	algorithm := flagValue(xtrabackupArgs, "--encrypt")
	if algorithm == "" {
		return nil
	}

	args := []string{"--decrypt=" + algorithm}
	for _, flag := range []string{"--encrypt-key-file", "--encrypt-key"} {
		if v := flagValue(xtrabackupArgs, flag); v != "" {
			args = append(args, flag+"="+v)
		}
	}
	return args
}

func flagValue(args []string, flag string) string {
	prefix := flag + "="
	value := ""
	for i, arg := range args {
		switch {
		case strings.HasPrefix(arg, prefix):
			value = strings.TrimPrefix(arg, prefix)
		case arg == flag:
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "--") {
				value = args[i+1]
			}
		}
	}
	return value
}

func parseBackupInfo(r io.Reader) (*api.BackupInfo, error) {
	info := new(api.BackupInfo)

	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		key, value, ok := strings.Cut(scanner.Text(), "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)

		switch key {
		case "from_lsn":
			info.FromLsn = value
		case "to_lsn":
			info.ToLsn = value
		case "last_lsn":
			info.LastLsn = value
		case "flushed_lsn":
			info.FlushedLsn = value
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, errors.Wrap(err, "scan checkpoints file")
	}

	// An empty to_lsn would be passed on as `--incremental-lsn=`, which silently
	// produces an unusable backup, so refuse it here instead.
	if info.ToLsn == "" {
		return nil, errors.Errorf("to_lsn is missing from %s", checkpointsFile)
	}

	return info, nil
}

// parseServerUUID pulls server_uuid out of backup-my.cnf, which is my.cnf
// shaped: section headers, comments, and key = value lines. MySQL accepts
// either spelling of the key and lets a later line win, so this does too.
func parseServerUUID(r io.Reader) (string, error) {
	uuid := ""

	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "[") || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}

		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		if key := strings.TrimSpace(key); key != "server_uuid" && key != "server-uuid" {
			continue
		}

		uuid = strings.Trim(strings.TrimSpace(value), `"'`)
	}
	if err := scanner.Err(); err != nil {
		return "", errors.Wrapf(err, "scan %s", backupMyCnfFile)
	}

	// Refused rather than returned empty: an empty uuid would compare equal to
	// another empty one and quietly pass the check it exists for.
	if uuid == "" {
		return "", errors.Errorf("server_uuid is missing from %s", backupMyCnfFile)
	}

	return uuid, nil
}
