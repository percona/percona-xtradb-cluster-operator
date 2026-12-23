package server

import (
	"crypto/tls"
	"os"
	"path/filepath"

	"github.com/pkg/errors"
	"google.golang.org/grpc/credentials"
)

// serverTLS reads the certificate again for every connection, so a renewed one
// is used without a restart.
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
