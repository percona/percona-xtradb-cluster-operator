package k8s_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/percona/percona-xtradb-cluster-operator/pkg/k8s"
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
			got := k8s.LimitOrRequest(res, tc.name)
			if tc.want == "" {
				assert.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			assert.Equal(t, tc.want, got.String())
		})
	}
}
