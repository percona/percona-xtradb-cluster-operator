package main

import (
	"context"
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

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
