package pxc

import (
	"os"
	"testing"

	"github.com/percona/percona-xtradb-cluster-operator/pkg/apis"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/k8s"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/version"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestVersionMeta(t *testing.T) {
	tests := []struct {
		name              string
		want              versionMeta
		namespace         string
		watchNamespaces   string
		expectError       bool
		setWatchNamespace bool
	}{
		{
			name: "Cluster-wide turn off",
			want: versionMeta{
				Apply:              "disabled",
				ClusterWideEnabled: false,
			},
			namespace:         "test-namespace",
			watchNamespaces:   "test-namespace",
			setWatchNamespace: true,
			expectError:       false,
		},
		{
			name:              "Cluster-wide unset (env var not set)",
			want:              versionMeta{},
			namespace:         "test-namespace",
			watchNamespaces:   "",
			setWatchNamespace: false,
			expectError:       true,
		},
		{
			name: "Cluster-wide with specified namespaces",
			want: versionMeta{
				Apply:              "disabled",
				ClusterWideEnabled: true,
			},
			namespace:         "test-namespace",
			watchNamespaces:   "test-namespace,another-namespace",
			setWatchNamespace: true,
			expectError:       false,
		},
		{
			name: "Cluster-wide with empty namespaces",
			want: versionMeta{
				Apply:              "disabled",
				ClusterWideEnabled: true,
			},
			namespace:         "test-namespace",
			watchNamespaces:   "",
			setWatchNamespace: true,
			expectError:       false,
		},
	}

	size := int32(1)
	operatorName := "percona-xtradb-cluster-operator"
	operatorDepl := appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      operatorName,
			Namespace: "pxc-operator",
			Labels:    make(map[string]string),
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &size,
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{
					"name": "percona-xtradb-cluster-operator",
				},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						"name": "percona-xtradb-cluster-operator",
					},
				},
				Spec: corev1.PodSpec{
					ServiceAccountName: "percona-xtradb-cluster-operator",
					Containers: []corev1.Container{
						{
							Name: "percona-xtradb-cluster-operator",
						},
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.setWatchNamespace {
				t.Setenv(k8s.WatchNamespaceEnvVar, tt.watchNamespaces)
			}

			cr, err := readDefaultCR("cluster1", tt.namespace)
			if err != nil {
				t.Fatalf("failed to read default CR: %v", err)
			}

			scheme := k8sruntime.NewScheme()
			if err := clientgoscheme.AddToScheme(scheme); err != nil {
				t.Fatal(err, "failed to add client-go scheme")
			}
			if err := apis.AddToScheme(scheme); err != nil {
				t.Fatal(err, "failed to add apis scheme")
			}

			cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cr, &operatorDepl).Build()
			sv := &version.ServerVersion{Platform: version.PlatformKubernetes}
			r := &ReconcilePerconaXtraDBCluster{
				client:        cl,
				scheme:        scheme,
				serverVersion: sv,
			}

			vm, err := r.getVersionMeta(cr)

			if tt.expectError {
				if err == nil {
					t.Fatal("expected error but got none")
				}
				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if vm.Apply != tt.want.Apply || vm.ClusterWideEnabled != tt.want.ClusterWideEnabled {
				t.Fatalf("Have: %+v; Want: %+v", vm, tt.want)
			}
		})
	}
}

func TestIsDowngrade(t *testing.T) {
	tests := []struct {
		name           string
		currentVersion string
		newVersion     string
		want           bool
		wantErr        bool
	}{
		{
			name:           "no version in status yet",
			currentVersion: "",
			newVersion:     "8.4.8-8.1",
			want:           false,
		},
		{
			name:           "same version",
			currentVersion: "8.0.45-36.1",
			newVersion:     "8.0.45-36.1",
			want:           false,
		},
		{
			name:           "patch upgrade",
			currentVersion: "8.0.45-36.1",
			newVersion:     "8.0.46-37.1",
			want:           false,
		},
		{
			name:           "patch downgrade",
			currentVersion: "8.0.46-37.1",
			newVersion:     "8.0.45-36.1",
			want:           true,
		},
		{
			name:           "major upgrade 8.0 to 8.4",
			currentVersion: "8.0.45-36.1",
			newVersion:     "8.4.8-8.1",
			want:           false,
		},
		{
			name:           "major downgrade 8.4 to 8.0",
			currentVersion: "8.4.8-8.1",
			newVersion:     "8.0.45-36.1",
			want:           true,
		},
		{
			name:           "major downgrade 8.0 to 5.7",
			currentVersion: "8.0.45-36.1",
			newVersion:     "5.7.44-31.65",
			want:           true,
		},
		{
			name:           "only the percona build differs",
			currentVersion: "8.0.45-36.1",
			newVersion:     "8.0.45-35.1",
			want:           false,
		},
		{
			name:           "intermediate build of the same upstream version",
			currentVersion: "8.0.25-intermediate",
			newVersion:     "8.0.25-15.1",
			want:           false,
		},
		{
			name:           "upgrade from an intermediate build",
			currentVersion: "8.0.25-intermediate",
			newVersion:     "8.0.29-21.1",
			want:           false,
		},
		{
			name:           "empty new version",
			currentVersion: "8.0.45-36.1",
			newVersion:     "",
			wantErr:        true,
		},
		{
			name:           "empty new version on a cluster without a version in status",
			currentVersion: "",
			newVersion:     "",
			wantErr:        true,
		},
		{
			name:           "unparsable current version",
			currentVersion: "not-a-version",
			newVersion:     "8.0.45-36.1",
			wantErr:        true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := isDowngrade(tt.currentVersion, tt.newVersion)

			if tt.wantErr {
				assert.Error(t, err)
				return
			}

			assert.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestTelemetryEnabled(t *testing.T) {
	tests := map[string]struct {
		value      *string
		want       bool
		wantErrMsg string
	}{
		"unset":                 {value: nil, want: true},
		"empty":                 {value: new(""), want: true},
		"blank":                 {value: new("  "), want: true},
		"true":                  {value: new("true"), want: false},
		"True":                  {value: new("True"), want: false},
		"TRUE":                  {value: new("TRUE"), want: false},
		"1":                     {value: new("1"), want: false},
		"padded true":           {value: new(" true "), want: false},
		"false":                 {value: new("false"), want: true},
		"False":                 {value: new("False"), want: true},
		"0":                     {value: new("0"), want: true},
		"invalid keeps enabled": {value: new("yes"), want: true, wantErrMsg: `invalid DISABLE_TELEMETRY value "yes", telemetry stays enabled`},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Setenv("DISABLE_TELEMETRY", "")
			if tt.value == nil {
				require.NoError(t, os.Unsetenv("DISABLE_TELEMETRY"))
			} else {
				t.Setenv("DISABLE_TELEMETRY", *tt.value)
			}

			assert.Equal(t, tt.want, telemetryEnabled())

			err := ValidateTelemetryEnv()
			if tt.wantErrMsg != "" {
				assert.EqualError(t, err, tt.wantErrMsg)
				return
			}
			assert.NoError(t, err)
		})
	}
}
