package api

import (
	"crypto/tls"
	"crypto/x509"
	"os"
	"strings"

	"github.com/pkg/errors"
	"google.golang.org/grpc/credentials"
)

// kubernetesCAFiles are the CAs PXC falls back to when the cluster's TLS
// secrets have no ca.crt. OpenShift puts its service CA in service-ca.crt.
var kubernetesCAFiles = []string{
	"/var/run/secrets/kubernetes.io/serviceaccount/service-ca.crt",
	"/var/run/secrets/kubernetes.io/serviceaccount/ca.crt",
}

// ClientTLS returns transport credentials that check the sidecar's certificate
// against the CA in caPEM. host is the sidecar's address, as the job and the
// operator dial it.
//
// Some issuers don't fill in ca.crt, so caPEM can be empty. The certificate is
// then checked against the system CAs and the Kubernetes CA, like PXC does.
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

// ServerName returns the name to check in the sidecar's certificate.
//
// Hosts look like <pod>.<cluster>-pxc.<namespace>, but the PXC certificates
// cover *.<cluster>-pxc, and a wildcard matches one label only. So the check
// uses the first two labels, the same name the PXC nodes use for each other.
func ServerName(host string) string {
	labels := strings.SplitN(host, ".", 3)
	if len(labels) < 2 {
		return host
	}
	return labels[0] + "." + labels[1]
}
