package main

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxctls"
	xbscapi "github.com/percona/percona-xtradb-cluster-operator/pkg/xtrabackup/api"
)

type fakeServer struct {
	xbscapi.UnimplementedXtrabackupServiceServer

	err     error
	logsFor []string
}

func (s *fakeServer) CreateBackup(*xbscapi.CreateBackupRequest, xbscapi.XtrabackupService_CreateBackupServer) error {
	return s.err
}

func (s *fakeServer) GetLogs(req *xbscapi.GetLogsRequest, stream xbscapi.XtrabackupService_GetLogsServer) error {
	s.logsFor = append(s.logsFor, req.BackupName)
	return stream.Send(&xbscapi.LogChunk{Log: "line"})
}

func TestRunBackup(t *testing.T) {
	tests := map[string]struct {
		err      error
		expected string
	}{
		"success":         {},
		"backup failed":   {err: status.Error(codes.Unknown, "xtrabackup failed"), expected: "xtrabackup failed"},
		"already running": {err: status.Error(codes.FailedPrecondition, "busy"), expected: "another backup is already running"},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			lis := bufconn.Listen(1024 * 1024)
			fake := &fakeServer{err: tt.err}
			server := grpc.NewServer()
			xbscapi.RegisterXtrabackupServiceServer(server, fake)
			go server.Serve(lis) //nolint:errcheck
			t.Cleanup(server.Stop)

			conn, err := grpc.NewClient("passthrough:///bufconn",
				grpc.WithTransportCredentials(insecure.NewCredentials()),
				grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
			)
			require.NoError(t, err)
			t.Cleanup(func() { _ = conn.Close() })

			err = runBackup(t.Context(), xbscapi.NewXtrabackupServiceClient(conn), &xbscapi.CreateBackupRequest{BackupName: "backup1"})
			if tt.expected == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.expected)
				assert.NotContains(t, err.Error(), "%w")
			}
			// The log is printed either way.
			assert.Equal(t, []string{"backup1"}, fake.logsFor)
		})
	}
}

func TestTransportCredentials(t *testing.T) {
	t.Run("plaintext without a TLS folder", func(t *testing.T) {
		creds, err := transportCredentials("", "cluster1-pxc-0.cluster1-pxc.ns")
		require.NoError(t, err)
		assert.Equal(t, "insecure", creds.Info().SecurityProtocol)
	})

	t.Run("TLS with the CA from the folder", func(t *testing.T) {
		dir := t.TempDir()
		ca, _, _, err := pxctls.Issue([]string{"*.cluster1-pxc"}, true, true)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "ca.crt"), ca, 0o600))

		creds, err := transportCredentials(dir, "cluster1-pxc-0.cluster1-pxc.ns")
		require.NoError(t, err)
		assert.Equal(t, "tls", creds.Info().SecurityProtocol)
	})

	// Some issuers leave out ca.crt. That's still TLS, with other CAs.
	t.Run("TLS without ca.crt in the folder", func(t *testing.T) {
		creds, err := transportCredentials(t.TempDir(), "cluster1-pxc-0.cluster1-pxc.ns")
		require.NoError(t, err)
		assert.Equal(t, "tls", creds.Info().SecurityProtocol)
	})

	t.Run("an unreadable ca.crt fails", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.Mkdir(filepath.Join(dir, "ca.crt"), 0o700))

		_, err := transportCredentials(dir, "cluster1-pxc-0.cluster1-pxc.ns")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "read CA")
	})
}
