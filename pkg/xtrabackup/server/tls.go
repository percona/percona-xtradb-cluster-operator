package server

import (
	"crypto/tls"
	"path/filepath"

	"github.com/pkg/errors"
	"google.golang.org/grpc/credentials"
)

// serverTLS returns transport credentials with the certificate in dir.
//
// The files are read for every new connection, so a renewed certificate is
// used without a restart. There are only a few connections per backup, so
// this is cheap. It fails right away if the files can't be read, so a sidecar
// that should serve TLS never starts without it.
func serverTLS(dir string) (credentials.TransportCredentials, error) {
	load := func() (*tls.Certificate, error) {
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
