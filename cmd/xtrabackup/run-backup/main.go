package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/percona/percona-xtradb-cluster-operator/pkg/naming"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/users"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/xtrabackup/api"
	xbscapi "github.com/percona/percona-xtradb-cluster-operator/pkg/xtrabackup/api"
	xbscserver "github.com/percona/percona-xtradb-cluster-operator/pkg/xtrabackup/server"
)

func main() {
	req := getRequestObject()
	if req == nil {
		log.Fatal("Failed to get request object")
	}

	serverHost, ok := os.LookupEnv("HOST")
	if !ok {
		log.Fatalf("HOST environment variable is not set")
	}

	password := os.Getenv(naming.EnvXtrabackupUserPassword)
	if password == "" {
		log.Fatalf("%s environment variable is not set", naming.EnvXtrabackupUserPassword)
	}

	creds, err := transportCredentials(os.Getenv(naming.EnvXtrabackupTLSDir), serverHost)
	if err != nil {
		log.Fatalf("Failed to set up TLS: %v", err)
	}

	connUrl := fmt.Sprintf("%s:%d", serverHost, xbscserver.DefaultPort)
	conn, err := grpc.NewClient(connUrl,
		grpc.WithTransportCredentials(creds),
		xbscapi.WithUser(users.Xtrabackup, password),
	)
	if err != nil {
		log.Fatalf("Failed to connect to server: %v", err)
	}
	defer conn.Close()

	log.Printf("Created connection to server at %s", connUrl)

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	client := xbscapi.NewXtrabackupServiceClient(conn)

	if err := runBackup(ctx, client, req); err != nil {
		log.Fatalf("Backup failed: %v", err)
	}
	log.Println("Backup created successfully")
}

// transportCredentials returns TLS credentials with the CA in tlsDir, or
// plaintext when tlsDir is empty. Without ca.crt in tlsDir, ClientTLS uses the
// system and Kubernetes CAs.
func transportCredentials(tlsDir, host string) (credentials.TransportCredentials, error) {
	if tlsDir == "" {
		return insecure.NewCredentials(), nil
	}
	ca, err := os.ReadFile(filepath.Join(tlsDir, "ca.crt"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("read CA: %w", err)
	}
	if len(ca) == 0 {
		log.Printf("No CA in %s, checking the server certificate with the system and Kubernetes CAs", tlsDir)
	}
	creds, err := xbscapi.ClientTLS(ca, host)
	if err != nil {
		return nil, fmt.Errorf("load CA from %s: %w", tlsDir, err)
	}
	return creds, nil
}

// runBackup requests the backup, waits for it and prints the sidecar's log.
func runBackup(ctx context.Context, client xbscapi.XtrabackupServiceClient, req *xbscapi.CreateBackupRequest) error {
	defer printLogs(ctx, req.BackupName, client)

	stream, err := client.CreateBackup(ctx, req)
	if err != nil {
		return fmt.Errorf("create backup: %w", err)
	}

	log.Println("Backup requested")
	for {
		_, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if status.Code(err) == codes.FailedPrecondition {
			return fmt.Errorf("another backup is already running: %w", err)
		}
		if err != nil {
			return fmt.Errorf("receive response: %w", err)
		}
	}
}

// printLogs streams the sidecar's log for this backup to stdout.
// This is best effort, if we cannot stream logs, simply print a warning because this can otherwise fail the backup.
func printLogs(ctx context.Context, backupName string, client xbscapi.XtrabackupServiceClient) {
	log.Println("Requesting logs for backup", backupName)

	stream, err := client.GetLogs(ctx, &xbscapi.GetLogsRequest{
		BackupName: backupName,
	})
	if err != nil {
		log.Printf("WARNING: could not get logs for backup %s: %v", backupName, err)
		return
	}

	for {
		chunk, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return
		}
		if err != nil {
			log.Printf("WARNING: could not receive log chunk for backup %s: %v", backupName, err)
			return
		}

		fmt.Fprintln(os.Stdout, chunk.Log)
	}
}

func getRequestObject() *xbscapi.CreateBackupRequest {
	req := &xbscapi.CreateBackupRequest{
		BackupConfig: &api.BackupConfig{},
	}

	req.BackupName = os.Getenv("BACKUP_NAME")
	req.BackupConfig.Destination = os.Getenv("BACKUP_DEST")
	req.BackupConfig.VerifyTls = os.Getenv("VERIFY_TLS") == "true"
	req.BackupConfig.IncrementalLsn = os.Getenv("INCREMENTAL_LSN")
	req.BackupConfig.ContainerOptions = &xbscapi.ContainerOptions{
		Args: &xbscapi.BackupContainerArgs{
			Xtrabackup: strings.Fields(os.Getenv("XB_EXTRA_ARGS")),
			Xbcloud:    strings.Fields(os.Getenv("XBCLOUD_EXTRA_ARGS")),
			Xbstream:   strings.Fields(os.Getenv("XBSTREAM_EXTRA_ARGS")),
		},
	}

	storageType := os.Getenv("STORAGE_TYPE")
	switch storageType {
	case "s3":
		req.BackupConfig.Type = xbscapi.BackupStorageType_S3
		setS3Config(req)
	case "azure":
		req.BackupConfig.Type = xbscapi.BackupStorageType_AZURE
		setAzureConfig(req)
	default:
		log.Fatalf("Invalid storage type: %s", storageType)
	}

	reqSanitized, err := sanitizeRequest(req)
	if err != nil {
		log.Fatalf("Failed to sanitize request: %v", err)
	}
	log.Printf("Request=%s", reqSanitized)
	return req
}

func setS3Config(req *xbscapi.CreateBackupRequest) {
	req.BackupConfig.S3 = &xbscapi.S3Config{
		Bucket:                os.Getenv("S3_BUCKET"),
		Region:                os.Getenv("DEFAULT_REGION"),
		EndpointUrl:           os.Getenv("ENDPOINT"),
		AccessKey:             os.Getenv("ACCESS_KEY_ID"),
		SecretKey:             os.Getenv("SECRET_ACCESS_KEY"),
		SessionToken:          os.Getenv("S3_SESSION_TOKEN"),
		StorageClass:          os.Getenv("S3_STORAGE_CLASS"),
		ForcePathStyle:        os.Getenv("S3_FORCE_PATH") == "true",
		SkipBucketExistsCheck: os.Getenv("S3_SKIP_BUCKET_EXISTS_CHECK") == "true",
	}
}

func setAzureConfig(req *xbscapi.CreateBackupRequest) {
	req.BackupConfig.Azure = &xbscapi.AzureConfig{
		ContainerName:  os.Getenv("AZURE_CONTAINER_NAME"),
		EndpointUrl:    os.Getenv("AZURE_ENDPOINT"),
		StorageClass:   os.Getenv("AZURE_STORAGE_CLASS"),
		StorageAccount: os.Getenv("AZURE_STORAGE_ACCOUNT"),
		AccessKey:      os.Getenv("AZURE_ACCESS_KEY"),
	}
}

func sanitizeRequest(req *xbscapi.CreateBackupRequest) (string, error) {
	// Create a deep copy to avoid modifying the original request
	reqBytes, err := json.Marshal(req)
	if err != nil {
		return "", err
	}

	var reqCopy xbscapi.CreateBackupRequest
	if err := json.Unmarshal(reqBytes, &reqCopy); err != nil {
		return "", err
	}

	// Sanitize the copy
	if reqCopy.BackupConfig != nil {
		if reqCopy.BackupConfig.S3 != nil {
			reqCopy.BackupConfig.S3.SecretKey = "********"
			reqCopy.BackupConfig.S3.AccessKey = "********"
			reqCopy.BackupConfig.S3.SessionToken = "********"
		}
		if reqCopy.BackupConfig.Azure != nil {
			reqCopy.BackupConfig.Azure.AccessKey = "********"
		}
	}

	js, err := json.Marshal(&reqCopy)
	if err != nil {
		return "", err
	}
	return string(js), nil
}
