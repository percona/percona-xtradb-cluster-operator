package k8s

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

func TestLimitOrRequest(t *testing.T) {
	res := corev1.ResourceRequirements{
		Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("2Gi")},
		Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi"), corev1.ResourceCPU: resource.MustParse("500m")},
	}

	tests := map[string]struct {
		name corev1.ResourceName
		want string
	}{
		"limit wins over request": {name: corev1.ResourceMemory, want: "2Gi"},
		"request without a limit": {name: corev1.ResourceCPU, want: "500m"},
		"neither is set":          {name: corev1.ResourceStorage},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got := LimitOrRequest(res, tc.name)
			if tc.want == "" {
				assert.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			assert.Equal(t, tc.want, got.String())
		})
	}
}

func TestImageWithTag(t *testing.T) {
	tests := map[string]struct {
		image string
		want  string
	}{
		"tag": {
			image: "percona/percona-xtradb-cluster-operator:1.18.0",
			want:  "percona/percona-xtradb-cluster-operator:1.19.0",
		},
		"no tag": {
			image: "percona/percona-xtradb-cluster-operator",
			want:  "percona/percona-xtradb-cluster-operator:1.19.0",
		},
		"digest": {
			image: "percona/percona-xtradb-cluster-operator@sha256:6f7d8d4e472b8c4d166573cc7bb714bbb0fdf1535142b6138c62fdecbf881df9",
			want:  "percona/percona-xtradb-cluster-operator:1.19.0",
		},
		"tag and digest": {
			image: "percona/percona-xtradb-cluster-operator:1.18.0@sha256:6f7d8d4e472b8c4d166573cc7bb714bbb0fdf1535142b6138c62fdecbf881df9",
			want:  "percona/percona-xtradb-cluster-operator:1.19.0",
		},
		"registry with port": {
			image: "registry:5000/percona/percona-xtradb-cluster-operator:1.18.0",
			want:  "registry:5000/percona/percona-xtradb-cluster-operator:1.19.0",
		},
		"registry with port, no tag": {
			image: "registry:5000/percona/percona-xtradb-cluster-operator",
			want:  "registry:5000/percona/percona-xtradb-cluster-operator:1.19.0",
		},
		"registry with port, tag and digest": {
			image: "registry:5000/percona/percona-xtradb-cluster-operator:1.18.0@sha256:6f7d8d4e472b8c4d166573cc7bb714bbb0fdf1535142b6138c62fdecbf881df9",
			want:  "registry:5000/percona/percona-xtradb-cluster-operator:1.19.0",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.want, imageWithTag(tt.image, "1.19.0"))
		})
	}
}
