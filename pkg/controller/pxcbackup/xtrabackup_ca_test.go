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

func caSecret(data map[string][]byte) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: incrSSLInternalSecret, Namespace: incrNamespace},
		Data:       data,
	}
}

func TestXtrabackupCA(t *testing.T) {
	tests := map[string]struct {
		secret      *corev1.Secret
		expected    []byte
		expectedErr string
	}{
		"returns the CA": {
			secret:   caSecret(map[string][]byte{"ca.crt": []byte("ca"), "tls.key": []byte("key")}),
			expected: []byte("ca"),
		},
		// Some issuers leave out ca.crt. The caller falls back to other CAs.
		"no ca.crt": {
			secret: caSecret(map[string][]byte{"tls.crt": []byte("cert")}),
		},
		"a missing secret is an error": {
			expectedErr: "get secret " + incrSSLInternalSecret,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cluster := incrCluster("1.21.0", true)
			objs := []client.Object{cluster}
			if tt.secret != nil {
				objs = append(objs, tt.secret)
			}
			r := incrReconciler(t, objs...)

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
		expectTransient  bool
		expectedErr      string
	}{
		"sidecar with TLS": {
			objs:             []client.Object{sidecarPod(incrBaseSourcePod, true), caSecret(map[string][]byte{"ca.crt": testCA(t)})},
			expectedProtocol: "tls",
		},
		"sidecar with TLS and no ca.crt": {
			objs:             []client.Object{sidecarPod(incrBaseSourcePod, true), caSecret(nil)},
			expectedProtocol: "tls",
		},
		// TLS is on in the cluster, but the pod hasn't restarted yet.
		"sidecar without TLS": {
			objs:             []client.Object{sidecarPod(incrBaseSourcePod, false), caSecret(map[string][]byte{"ca.crt": testCA(t)})},
			expectedProtocol: "insecure",
		},
		"a missing pod is retried": {
			expectTransient: true,
			expectedErr:     "check the xtrabackup sidecar on " + incrBaseSourcePod,
		},
		"a ca.crt that isn't PEM is an error": {
			objs:        []client.Object{sidecarPod(incrBaseSourcePod, true), caSecret(map[string][]byte{"ca.crt": []byte("ca")})},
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
				if tt.expectTransient {
					assert.ErrorIs(t, err, errTransient)
				}
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.expectedProtocol, creds.Info().SecurityProtocol)
		})
	}
}
