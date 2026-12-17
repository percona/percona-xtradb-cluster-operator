package server

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/percona/percona-xtradb-cluster-operator/pkg/naming"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/users"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/xtrabackup/api"
)

func startServer(t *testing.T, getPassword passwordFunc) (*grpc.Server, func(...grpc.DialOption) *grpc.ClientConn) {
	t.Helper()

	lis := bufconn.Listen(1024 * 1024)
	server := newGRPCServer(&appServer{log: logr.Discard()}, logr.Discard(), getPassword)
	go server.Serve(lis) //nolint:errcheck
	t.Cleanup(server.Stop)

	return server, func(opts ...grpc.DialOption) *grpc.ClientConn {
		opts = append(opts,
			grpc.WithTransportCredentials(insecure.NewCredentials()),
			grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		)
		conn, err := grpc.NewClient("passthrough:///bufconn", opts...)
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		return conn
	}
}

// callMethod sends an empty request and returns the status code.
func callMethod(t *testing.T, conn *grpc.ClientConn, method string, streaming bool) codes.Code {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	if !streaming {
		return status.Code(conn.Invoke(ctx, method, &emptypb.Empty{}, &emptypb.Empty{}))
	}

	stream, err := conn.NewStream(ctx, &grpc.StreamDesc{ServerStreams: true}, method)
	require.NoError(t, err)
	if err := stream.SendMsg(&emptypb.Empty{}); err != nil && !errors.Is(err, io.EOF) {
		require.NoError(t, err)
	}
	require.NoError(t, stream.CloseSend())
	return status.Code(stream.RecvMsg(&emptypb.Empty{}))
}

func TestServerUser(t *testing.T) {
	// Not ASCII on purpose.
	const password = "p:ä#1"

	withUser := func(user, password string) []grpc.DialOption {
		return []grpc.DialOption{api.WithUser(user, password)}
	}
	current := func() (string, error) { return password, nil }

	tests := map[string]struct {
		getPassword passwordFunc
		opts        []grpc.DialOption
		expected    codes.Code
	}{
		"no user":        {current, nil, codes.Unauthenticated},
		"other password": {current, withUser(users.Xtrabackup, "other"), codes.Unauthenticated},
		"empty password": {current, withUser(users.Xtrabackup, ""), codes.Unauthenticated},
		"another user":   {current, withUser(users.Monitor, password), codes.Unauthenticated},
		"server has an empty password": {
			func() (string, error) { return "", nil }, withUser(users.Xtrabackup, ""), codes.Unavailable,
		},
		"server can't read its password": {
			func() (string, error) { return "", errors.New("read failed") }, withUser(users.Xtrabackup, password), codes.Unavailable,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			server, dial := startServer(t, tt.getPassword)
			conn := dial(tt.opts...)

			forEachMethod(t, server, func(t *testing.T, method string, streaming bool) {
				assert.Equal(t, tt.expected, callMethod(t, conn, method, streaming))
			})
		})
	}

	t.Run("same password", func(t *testing.T) {
		server, dial := startServer(t, current)
		conn := dial(withUser(users.Xtrabackup, password)...)

		forEachMethod(t, server, func(t *testing.T, method string, streaming bool) {
			assert.Contains(t, []codes.Code{codes.InvalidArgument, codes.Unimplemented},
				callMethod(t, conn, method, streaming))
		})
	})

	t.Run("password change on an open connection", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), users.Xtrabackup)
		require.NoError(t, os.WriteFile(path, []byte("old"), 0o600))

		_, dial := startServer(t, func() (string, error) { return readUserPassword(path) })
		oldConn, newConn := dial(withUser(users.Xtrabackup, "old")...), dial(withUser(users.Xtrabackup, "new")...)
		method := api.XtrabackupService_GetBackupInfo_FullMethodName

		assert.Equal(t, codes.InvalidArgument, callMethod(t, oldConn, method, false))
		assert.Equal(t, codes.Unauthenticated, callMethod(t, newConn, method, false))

		require.NoError(t, os.WriteFile(path, []byte("new"), 0o600))

		assert.Equal(t, codes.Unauthenticated, callMethod(t, oldConn, method, false))
		assert.Equal(t, codes.InvalidArgument, callMethod(t, newConn, method, false))
	})
}

// forEachMethod runs f for all methods of the service.
func forEachMethod(t *testing.T, server *grpc.Server, f func(t *testing.T, method string, streaming bool)) {
	t.Helper()

	count := 0
	for service, info := range server.GetServiceInfo() {
		for _, method := range info.Methods {
			count++
			t.Run(method.Name, func(t *testing.T) {
				f(t, "/"+service+"/"+method.Name, method.IsServerStream)
			})
		}
	}
	require.NotZero(t, count)
}

func TestReadUserPassword(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "password")
	require.NoError(t, os.WriteFile(file, []byte("from-file"), 0o600))
	empty := filepath.Join(dir, "empty")
	require.NoError(t, os.WriteFile(empty, nil, 0o600))

	tests := map[string]struct {
		path, env, expected string
		wantErr             bool
	}{
		"file wins over the variable":     {path: file, env: "from-env", expected: "from-file"},
		"variable is used without a file": {path: filepath.Join(dir, "missing"), env: "from-env", expected: "from-env"},
		"neither is set":                  {path: filepath.Join(dir, "missing"), wantErr: true},
		"empty file has no fallback":      {path: empty, env: "from-env", wantErr: true},
		"unreadable file has no fallback": {path: dir, env: "from-env", wantErr: true},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Setenv(naming.EnvXtrabackupUserPassword, tt.env)

			got, err := readUserPassword(tt.path)
			assert.Equal(t, tt.wantErr, err != nil)
			assert.Equal(t, tt.expected, got)
		})
	}
}
