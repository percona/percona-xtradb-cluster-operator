package api

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"

	"google.golang.org/grpc"
)

// UserKey is the gRPC metadata key for the user.
const UserKey = "user"

type userInfo struct {
	user     string
	password string
}

// WithUser sets the user for all calls on a connection.
func WithUser(user, password string) grpc.DialOption {
	return grpc.WithPerRPCCredentials(userInfo{user: user, password: password})
}

func (u userInfo) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	return map[string]string{UserKey: EncodeUser(u.user, u.password)}, nil
}

func (u userInfo) RequireTransportSecurity() bool {
	return false
}

// EncodeUser returns the metadata value for a user: a hash of the user name,
// keyed with the password.
func EncodeUser(user, password string) string {
	h := hmac.New(sha256.New, []byte(password))
	h.Write([]byte("xtrabackup-sidecar:" + user))
	return hex.EncodeToString(h.Sum(nil))
}
