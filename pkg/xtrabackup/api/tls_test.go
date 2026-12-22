package api

import (
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxctls"
)

func TestServerName(t *testing.T) {
	tests := map[string]string{
		"cluster1-pxc-0.cluster1-pxc.ns":                   "cluster1-pxc-0.cluster1-pxc",
		"cluster1-pxc-0.cluster1-pxc.ns.svc.cluster.local": "cluster1-pxc-0.cluster1-pxc",
		"cluster1-pxc-0.cluster1-pxc":                      "cluster1-pxc-0.cluster1-pxc",
		"cluster1-pxc-0":                                   "cluster1-pxc-0",
	}
	for host, expected := range tests {
		t.Run(host, func(t *testing.T) {
			assert.Equal(t, expected, ServerName(host))
		})
	}
}

func TestClientTLSBadCA(t *testing.T) {
	_, err := ClientTLS([]byte("not a certificate"), "cluster1-pxc-0.cluster1-pxc.ns")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no CA certificates found")
}

// Without ca.crt, a certificate signed by the Kubernetes CA must still verify,
// like it does for PXC.
func TestRootCAsFallback(t *testing.T) {
	ca, cert, _, err := pxctls.Issue([]string{"*.cluster1-pxc"}, true, true)
	require.NoError(t, err)

	dir := t.TempDir()
	caFile := filepath.Join(dir, "ca.crt")
	require.NoError(t, os.WriteFile(caFile, ca, 0o600))

	old := kubernetesCAFiles
	kubernetesCAFiles = []string{filepath.Join(dir, "missing.crt"), caFile}
	t.Cleanup(func() { kubernetesCAFiles = old })

	verify := func(pool *x509.CertPool) error {
		block, _ := pem.Decode(cert)
		require.NotNil(t, block)
		leaf, err := x509.ParseCertificate(block.Bytes)
		require.NoError(t, err)
		_, err = leaf.Verify(x509.VerifyOptions{DNSName: "cluster1-pxc-0.cluster1-pxc", Roots: pool})
		return err
	}

	for name, caPEM := range map[string][]byte{"nil": nil, "empty": {}} {
		t.Run(name, func(t *testing.T) {
			pool, err := rootCAs(caPEM)
			require.NoError(t, err)
			assert.NoError(t, verify(pool))
		})
	}

	t.Run("a given CA replaces the fallback", func(t *testing.T) {
		otherCA, _, _, err := pxctls.Issue([]string{"*.cluster1-pxc"}, true, true)
		require.NoError(t, err)

		pool, err := rootCAs(otherCA)
		require.NoError(t, err)
		assert.Error(t, verify(pool))
	})
}

func TestReadCA(t *testing.T) {
	internal, ssl := t.TempDir(), t.TempDir()
	dirs := internal + string(filepath.ListSeparator) + ssl

	ca, err := ReadCA(dirs)
	require.NoError(t, err)
	assert.Empty(t, ca, "no ca.crt anywhere")

	require.NoError(t, os.WriteFile(filepath.Join(ssl, "ca.crt"), []byte("ssl"), 0o600))
	ca, err = ReadCA(dirs)
	require.NoError(t, err)
	assert.Equal(t, "ssl", string(ca), "only the second folder has one")

	require.NoError(t, os.WriteFile(filepath.Join(internal, "ca.crt"), []byte("internal"), 0o600))
	ca, err = ReadCA(dirs)
	require.NoError(t, err)
	assert.Equal(t, "internal", string(ca), "the first folder wins")
}
