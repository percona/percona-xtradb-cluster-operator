package server

import (
	"context"
	"crypto/hmac"
	"os"
	"path/filepath"

	"github.com/go-logr/logr"
	"github.com/pkg/errors"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	"github.com/percona/percona-xtradb-cluster-operator/pkg/naming"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/users"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/xtrabackup/api"
)

type passwordFunc func() (string, error)

// getUserPassword returns the current password of the xtrabackup user.
func getUserPassword() (string, error) {
	return readUserPassword(filepath.Join(naming.MySQLUsersSecretMountPath, users.Xtrabackup))
}

// readUserPassword reads the mounted file, so a new password is picked up
// without a restart. Clusters below 1.21.0 don't have the file and use the
// environment variable.
func readUserPassword(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return "", errors.Wrap(err, "read user password file")
	}

	password := string(data)
	if err != nil {
		password = os.Getenv(naming.EnvXtrabackupUserPassword)
	}
	if password == "" {
		return "", errors.Errorf("password of user %s is not set", users.Xtrabackup)
	}
	return password, nil
}

// serverOptions sets up the xtrabackup user for the server.
func serverOptions(log logr.Logger, getPassword passwordFunc) []grpc.ServerOption {
	return []grpc.ServerOption{
		grpc.ChainUnaryInterceptor(func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
			if err := checkUser(ctx, log, info.FullMethod, getPassword); err != nil {
				return nil, err
			}
			return handler(ctx, req)
		}),
		grpc.ChainStreamInterceptor(func(srv any, stream grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
			if err := checkUser(stream.Context(), log, info.FullMethod, getPassword); err != nil {
				return err
			}
			return handler(srv, stream)
		}),
	}
}

func checkUser(ctx context.Context, log logr.Logger, method string, getPassword passwordFunc) error {
	password, err := getPassword()
	if err == nil && password == "" {
		err = errors.New("empty password")
	}
	if err != nil {
		log.Error(err, "failed to look up user", "method", method)
		return status.Error(codes.Unavailable, "user lookup failed")
	}

	md, _ := metadata.FromIncomingContext(ctx)
	values := md.Get(api.UserKey)
	if len(values) == 1 && hmac.Equal([]byte(values[0]), []byte(api.EncodeUser(users.Xtrabackup, password))) {
		return nil
	}

	remote := ""
	if p, ok := peer.FromContext(ctx); ok {
		remote = p.Addr.String()
	}
	log.Info("Unknown user", "method", method, "remote", remote)
	return status.Error(codes.Unauthenticated, "unknown user")
}
