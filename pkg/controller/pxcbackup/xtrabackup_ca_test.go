package pxcbackup

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc"
)

func caSecret(name string, data map[string][]byte) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: incrNamespace},
		Data:       data,
	}
}

func TestXtrabackupCA(t *testing.T) {
	tests := map[string]struct {
		secrets     []client.Object
		expected    []byte
		expectedErr string
	}{
		"ssl-internal comes first": {
			secrets: []client.Object{
				caSecret(incrSSLInternalSecret, map[string][]byte{"ca.crt": []byte("internal")}),
				caSecret(incrSSLSecret, map[string][]byte{"ca.crt": []byte("ssl")}),
			},
			expected: []byte("internal"),
		},
		// The user only created the ssl secret.
		"no ssl-internal": {
			secrets:  []client.Object{caSecret(incrSSLSecret, map[string][]byte{"ca.crt": []byte("ssl")})},
			expected: []byte("ssl"),
		},
		// Some issuers leave out ca.crt. The caller falls back to other CAs.
		"no ca.crt": {
			secrets: []client.Object{
				caSecret(incrSSLInternalSecret, map[string][]byte{"tls.crt": []byte("cert")}),
				caSecret(incrSSLSecret, map[string][]byte{"tls.crt": []byte("cert")}),
			},
		},
		"no secrets is an error": {
			expectedErr: "secrets " + incrSSLInternalSecret + " and " + incrSSLSecret + " don't exist",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cluster := incrCluster("1.21.0", true)
			r := incrReconciler(t, append([]client.Object{cluster}, tt.secrets...)...)

			ca, err := r.xtrabackupCA(t.Context(), cluster)
			if tt.expectedErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectedErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.expected, ca)
		})
	}
}

func TestXtrabackupCredentials(t *testing.T) {
	tests := map[string]struct {
		objs             []client.Object
		expectedProtocol string
		expectedErr      string
	}{
		"sidecar with TLS": {
			objs:             []client.Object{sidecarPod(incrBaseSourcePod, true), caSecret(incrSSLInternalSecret, map[string][]byte{"ca.crt": testCA(t)})},
			expectedProtocol: "tls",
		},
		"sidecar with TLS and no ca.crt": {
			objs:             []client.Object{sidecarPod(incrBaseSourcePod, true), caSecret(incrSSLInternalSecret, nil)},
			expectedProtocol: "tls",
		},
		// TLS is on in the cluster, but the pod hasn't restarted yet.
		"sidecar without TLS": {
			objs:             []client.Object{sidecarPod(incrBaseSourcePod, false), caSecret(incrSSLInternalSecret, map[string][]byte{"ca.crt": testCA(t)})},
			expectedProtocol: "insecure",
		},
		// The call then fails as unreachable, which is retried.
		"a missing pod uses the cluster's setting": {
			objs:             []client.Object{caSecret(incrSSLInternalSecret, map[string][]byte{"ca.crt": testCA(t)})},
			expectedProtocol: "tls",
		},
		"a ca.crt that isn't PEM is an error": {
			objs:        []client.Object{sidecarPod(incrBaseSourcePod, true), caSecret(incrSSLInternalSecret, map[string][]byte{"ca.crt": []byte("ca")})},
			expectedErr: "no CA certificates found",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cluster := incrCluster("1.21.0", true)
			r := incrReconciler(t, append([]client.Object{cluster}, tt.objs...)...)

			creds, err := r.xtrabackupCredentials(t.Context(), cluster, pxc.NewSourceNode(cluster, incrBaseSourcePod))
			if tt.expectedErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectedErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.expectedProtocol, creds.Info().SecurityProtocol)
		})
	}
}
