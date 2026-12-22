package server

import (
	"crypto/tls"
	"os"
	"path/filepath"

	"github.com/pkg/errors"
	"google.golang.org/grpc/credentials"
)

// serverTLS returns transport credentials with the certificate from the first
// folder in dirs that has one. dirs is a list like naming.XtrabackupTLSDirs.
//
// The files are read for every new connection, so a renewed certificate is
// used without a restart. There are only a few connections per backup, so
// this is cheap. It fails right away if the files can't be read, so a sidecar
// that should serve TLS never starts without it.
func serverTLS(dirs string) (credentials.TransportCredentials, error) {
	load := func() (*tls.Certificate, error) {
		dir, err := certDir(dirs)
		if err != nil {
			return nil, err
		}
		cert, err := tls.LoadX509KeyPair(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
		if err != nil {
			return nil, errors.Wrapf(err, "load certificate from %s", dir)
		}
		return &cert, nil
	}
	if _, err := load(); err != nil {
		return nil, err
	}

	return credentials.NewTLS(&tls.Config{
		MinVersion: tls.VersionTLS12,
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			return load()
		},
	}), nil
}

func certDir(dirs string) (string, error) {
	for _, dir := range filepath.SplitList(dirs) {
		_, certErr := os.Stat(filepath.Join(dir, "tls.crt"))
		_, keyErr := os.Stat(filepath.Join(dir, "tls.key"))
		if certErr == nil && keyErr == nil {
			return dir, nil
		}
	}
	return "", errors.Errorf("no tls.crt and tls.key in %s", dirs)
}
