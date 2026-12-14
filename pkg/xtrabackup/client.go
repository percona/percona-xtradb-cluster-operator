package xtrabackup

import (
	"context"
	"fmt"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	xbscapi "github.com/percona/percona-xtradb-cluster-operator/pkg/xtrabackup/api"
	xbscserver "github.com/percona/percona-xtradb-cluster-operator/pkg/xtrabackup/server"
)

// Client is the part of the sidecar's API the operator uses. It is an interface
// so a test can stand in for a sidecar that is not there.
type Client interface {
	GetBackupInfo(ctx context.Context, in *xbscapi.GetBackupInfoRequest, opts ...grpc.CallOption) (*xbscapi.BackupInfo, error)
}

// NewClientFunc opens a connection to the sidecar running beside one PXC node.
// The close function must be called when the caller is done with it.
type NewClientFunc func(ctx context.Context, host string) (Client, func() error, error)

// NewClient dials the xtrabackup sidecar on a PXC pod.
//
// Same address and credentials the backup Job uses: the sidecar listens on a
// fixed port and speaks plaintext, since it is only ever reached from inside
// the cluster.
func NewClient(_ context.Context, host string) (Client, func() error, error) {
	conn, err := grpc.NewClient(
		fmt.Sprintf("%s:%d", host, xbscserver.DefaultPort),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		return nil, nil, err
	}

	return xbscapi.NewXtrabackupServiceClient(conn), conn.Close, nil
}
