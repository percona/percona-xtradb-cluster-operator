package server

import (
	"context"
	"crypto/tls"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/users"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxctls"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/xtrabackup/api"
)

const (
	tlsTestPassword = "secret"
	tlsTestHost     = "cluster1-pxc-0.cluster1-pxc.ns"
)

// writeCert returns the CA of the certificate it writes to dir.
func writeCert(t *testing.T, dir string, hosts ...string) []byte {
	t.Helper()

	ca, cert, key, err := pxctls.Issue(hosts, true, true)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "tls.crt"), cert, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "tls.key"), key, 0o600))
	return ca
}

func startTLSServer(t *testing.T, dir string) func(creds credentials.TransportCredentials) *grpc.ClientConn {
	t.Helper()

	creds, err := serverTLS(dir)
	require.NoError(t, err)

	lis := bufconn.Listen(1024 * 1024)
	server := newGRPCServer(&appServer{log: logr.Discard()}, logr.Discard(),
		func() (string, error) { return tlsTestPassword, nil }, grpc.Creds(creds))
	go server.Serve(lis) //nolint:errcheck
	t.Cleanup(server.Stop)

	return func(creds credentials.TransportCredentials) *grpc.ClientConn {
		conn, err := grpc.NewClient("passthrough:///bufconn",
			grpc.WithTransportCredentials(creds),
			api.WithUser(users.Xtrabackup, tlsTestPassword),
			grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		)
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		return conn
	}
}

// getBackupInfo calls a method that answers InvalidArgument to an empty
// request, so that code means the call got through.
func getBackupInfo(t *testing.T, conn *grpc.ClientConn) codes.Code {
	t.Helper()
	return callMethod(t, conn, api.XtrabackupService_GetBackupInfo_FullMethodName, false)
}

func TestServerTLS(t *testing.T) {
	dir := t.TempDir()
	ca := writeCert(t, dir, "cluster1-pxc", "*.cluster1-pxc")
	dial := startTLSServer(t, dir)

	clientTLS := func(t *testing.T, ca []byte, host string) credentials.TransportCredentials {
		t.Helper()
		creds, err := api.ClientTLS(ca, host)
		require.NoError(t, err)
		return creds
	}
	otherCA := writeCert(t, t.TempDir(), "cluster1-pxc", "*.cluster1-pxc")

	t.Run("client with the cluster CA", func(t *testing.T) {
		assert.Equal(t, codes.InvalidArgument, getBackupInfo(t, dial(clientTLS(t, ca, tlsTestHost))))
	})
	t.Run("client with another CA", func(t *testing.T) {
		assert.Equal(t, codes.Unavailable, getBackupInfo(t, dial(clientTLS(t, otherCA, tlsTestHost))))
	})
	t.Run("host the certificate doesn't cover", func(t *testing.T) {
		assert.Equal(t, codes.Unavailable, getBackupInfo(t, dial(clientTLS(t, ca, "cluster2-pxc-0.cluster2-pxc.ns"))))
	})
	t.Run("plaintext client", func(t *testing.T) {
		assert.Equal(t, codes.Unavailable, getBackupInfo(t, dial(insecure.NewCredentials())))
	})
}

func TestServerTLSRenewedCertificate(t *testing.T) {
	dir := t.TempDir()
	ca := writeCert(t, dir, "*.cluster1-pxc")
	dial := startTLSServer(t, dir)

	creds, err := api.ClientTLS(ca, tlsTestHost)
	require.NoError(t, err)
	require.Equal(t, codes.InvalidArgument, getBackupInfo(t, dial(creds)))

	newCA := writeCert(t, dir, "*.cluster1-pxc")
	newCreds, err := api.ClientTLS(newCA, tlsTestHost)
	require.NoError(t, err)
	assert.Equal(t, codes.InvalidArgument, getBackupInfo(t, dial(newCreds)))
	assert.Equal(t, codes.Unavailable, getBackupInfo(t, dial(creds)))
}

func TestServerTLSMissingFiles(t *testing.T) {
	_, err := serverTLS(t.TempDir())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no tls.crt and tls.key in")
}

func TestServerTLSSecondFolder(t *testing.T) {
	internal, ssl := t.TempDir(), t.TempDir()
	sslCA := writeCert(t, ssl, "*.cluster1-pxc")
	dial := startTLSServer(t, internal+string(filepath.ListSeparator)+ssl)

	sslCreds, err := api.ClientTLS(sslCA, tlsTestHost)
	require.NoError(t, err)
	assert.Equal(t, codes.InvalidArgument, getBackupInfo(t, dial(sslCreds)))

	internalCA := writeCert(t, internal, "*.cluster1-pxc")
	internalCreds, err := api.ClientTLS(internalCA, tlsTestHost)
	require.NoError(t, err)
	assert.Equal(t, codes.InvalidArgument, getBackupInfo(t, dial(internalCreds)), "the first folder wins")
}

func TestServerTLSMinVersion(t *testing.T) {
	dir := t.TempDir()
	writeCert(t, dir, "*.cluster1-pxc")
	creds, err := serverTLS(dir)
	require.NoError(t, err)

	lis := bufconn.Listen(1024 * 1024)
	server := grpc.NewServer(grpc.Creds(creds))
	go server.Serve(lis) //nolint:errcheck
	t.Cleanup(server.Stop)

	conn, err := lis.DialContext(t.Context())
	require.NoError(t, err)
	client := tls.Client(conn, &tls.Config{
		InsecureSkipVerify: true, //nolint:gosec // only the version is checked here
		MaxVersion:         tls.VersionTLS11,
	})
	defer client.Close() //nolint:errcheck
	assert.Error(t, client.HandshakeContext(t.Context()))
}

func TestIsCertificateError(t *testing.T) {
	dir := t.TempDir()
	ca := writeCert(t, dir, "*.cluster1-pxc")
	otherCA := writeCert(t, t.TempDir(), "*.cluster1-pxc")
	dial := startTLSServer(t, dir)

	call := func(creds credentials.TransportCredentials) error {
		_, err := api.NewXtrabackupServiceClient(dial(creds)).GetBackupInfo(t.Context(), &api.GetBackupInfoRequest{})
		require.Error(t, err)
		return err
	}
	clientTLS := func(ca []byte, host string) credentials.TransportCredentials {
		creds, err := api.ClientTLS(ca, host)
		require.NoError(t, err)
		return creds
	}

	assert.True(t, api.IsCertificateError(call(clientTLS(otherCA, tlsTestHost))), "another CA")
	assert.True(t, api.IsCertificateError(call(clientTLS(ca, "cluster2-pxc-0.cluster2-pxc.ns"))), "another host")
	assert.False(t, api.IsCertificateError(call(clientTLS(ca, tlsTestHost))), "a refused request")
	assert.False(t, api.IsCertificateError(call(insecure.NewCredentials())), "a plaintext client")
}
