package api

import (
	"crypto/tls"
	"crypto/x509"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/pkg/errors"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
)

// kubernetesCAFiles are the CAs PXC uses when its TLS secrets have no ca.crt.
// service-ca.crt is the one from OpenShift.
var kubernetesCAFiles = []string{
	"/var/run/secrets/kubernetes.io/serviceaccount/service-ca.crt",
	"/var/run/secrets/kubernetes.io/serviceaccount/ca.crt",
}

// ClientTLS checks the sidecar's certificate against caPEM. It can be empty,
// since some issuers leave out ca.crt: the system and Kubernetes CAs are used
// then.
func ClientTLS(caPEM []byte, host string) (credentials.TransportCredentials, error) {
	pool, err := rootCAs(caPEM)
	if err != nil {
		return nil, err
	}
	return credentials.NewTLS(&tls.Config{
		MinVersion: tls.VersionTLS12,
		RootCAs:    pool,
		ServerName: ServerName(host),
	}), nil
}

// IsCertificateError reports whether a call failed because the sidecar's
// certificate can't be verified. gRPC reports that as Unavailable and only
// keeps the text of the original error.
func IsCertificateError(err error) bool {
	return status.Code(err) == codes.Unavailable &&
		strings.Contains(err.Error(), "tls: failed to verify certificate")
}

// ReadCA returns the first ca.crt in dirs, or nil if there is none.
func ReadCA(dirs string) ([]byte, error) {
	for _, dir := range filepath.SplitList(dirs) {
		ca, err := os.ReadFile(filepath.Join(dir, "ca.crt"))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, errors.Wrap(err, "read CA")
		}
		if len(ca) > 0 {
			return ca, nil
		}
	}
	return nil, nil
}

func rootCAs(caPEM []byte) (*x509.CertPool, error) {
	if len(caPEM) > 0 {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caPEM) {
			return nil, errors.New("no CA certificates found")
		}
		return pool, nil
	}

	pool, err := x509.SystemCertPool()
	if err != nil {
		pool = x509.NewCertPool()
	}
	for _, path := range kubernetesCAFiles {
		ca, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		pool.AppendCertsFromPEM(ca)
	}
	return pool, nil
}

// ServerName drops the namespace from <pod>.<cluster>-pxc.<namespace>, because
// the PXC certificates only cover *.<cluster>-pxc.
func ServerName(host string) string {
	labels := strings.SplitN(host, ".", 3)
	if len(labels) < 2 {
		return host
	}
	return labels[0] + "." + labels[1]
}
