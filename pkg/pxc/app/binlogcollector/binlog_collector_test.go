package binlogcollector

import (
	"reflect"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/version"
)

func TestGetDeployment(t *testing.T) {
	createCR := func() *api.PerconaXtraDBCluster {
		return &api.PerconaXtraDBCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster",
				Namespace: "default",
			},
			Spec: api.PerconaXtraDBClusterSpec{
				CRVersion: version.Version(),
				PXC: &api.PXCSpec{
					PodSpec: &api.PodSpec{
						Enabled:                  true,
						Size:                     3,
						ContainerSecurityContext: &corev1.SecurityContext{},
					},
				},
				Backup: &api.BackupSpec{
					PITR: api.PITRSpec{
						Enabled:            true,
						StorageName:        "test-storage",
						TimeBetweenUploads: 60.0,
						TimeoutSeconds:     30.0,
					},
					Image:           "percona/pxc-backup:1.0",
					ImagePullPolicy: corev1.PullAlways,
					Storages: map[string]*api.BackupStorageSpec{
						"test-storage": {
							Type: "s3",
							S3: &api.BackupStorageS3Spec{
								Bucket:            "test-bucket",
								Region:            "us-east-1",
								CredentialsSecret: "minio-secret",
								EndpointURL:       "https://minio-service.default:9000/",
							},
							Labels: map[string]string{
								"storage-type": "s3",
							},
							Annotations: map[string]string{
								"annotation-key": "annotation-value",
							},
							ContainerSecurityContext: &corev1.SecurityContext{},
							PodSecurityContext:       &corev1.PodSecurityContext{},
						},
					},
				},
			},
		}
	}

	tests := []struct {
		name                string
		cr                  *api.PerconaXtraDBCluster
		existingMatchLabels map[string]string
		expectedLabels      map[string]string
		expectedMatchLabels map[string]string
		expectedEnvNames    []string
	}{
		{
			name:                "Default labels and matchLabels",
			cr:                  createCR(),
			existingMatchLabels: nil,
			expectedLabels: map[string]string{
				"app.kubernetes.io/component":  "pitr",
				"app.kubernetes.io/instance":   "test-cluster",
				"app.kubernetes.io/managed-by": "percona-xtradb-cluster-operator",
				"app.kubernetes.io/name":       "percona-xtradb-cluster",
				"app.kubernetes.io/part-of":    "percona-xtradb-cluster",
				"storage-type":                 "s3",
			},
			expectedMatchLabels: map[string]string{
				"app.kubernetes.io/component":  "pitr",
				"app.kubernetes.io/instance":   "test-cluster",
				"app.kubernetes.io/managed-by": "percona-xtradb-cluster-operator",
				"app.kubernetes.io/name":       "percona-xtradb-cluster",
				"app.kubernetes.io/part-of":    "percona-xtradb-cluster",
			},
		},
		{
			name: "Custom existing matchLabels",
			cr:   createCR(),
			existingMatchLabels: map[string]string{
				"custom-label": "custom-value",
			},
			expectedLabels: map[string]string{
				"app.kubernetes.io/component":  "pitr",
				"app.kubernetes.io/instance":   "test-cluster",
				"app.kubernetes.io/managed-by": "percona-xtradb-cluster-operator",
				"app.kubernetes.io/name":       "percona-xtradb-cluster",
				"app.kubernetes.io/part-of":    "percona-xtradb-cluster",
				"storage-type":                 "s3",
			},
			expectedMatchLabels: map[string]string{
				"custom-label": "custom-value",
			},
		},
		{
			name: "Version 1.16.0 includes labels on deployment",
			cr: func() *api.PerconaXtraDBCluster {
				cr := createCR()
				cr.Spec.CRVersion = "1.16.0"
				return cr
			}(),
			existingMatchLabels: nil,
			expectedLabels: map[string]string{
				"app.kubernetes.io/component":  "pitr",
				"app.kubernetes.io/instance":   "test-cluster",
				"app.kubernetes.io/managed-by": "percona-xtradb-cluster-operator",
				"app.kubernetes.io/name":       "percona-xtradb-cluster",
				"app.kubernetes.io/part-of":    "percona-xtradb-cluster",
				"storage-type":                 "s3",
			},
			expectedMatchLabels: map[string]string{
				"app.kubernetes.io/component":  "pitr",
				"app.kubernetes.io/instance":   "test-cluster",
				"app.kubernetes.io/managed-by": "percona-xtradb-cluster-operator",
				"app.kubernetes.io/name":       "percona-xtradb-cluster",
				"app.kubernetes.io/part-of":    "percona-xtradb-cluster",
			},
		},
		{
			name: "Version 1.20.0 keeps BUFFER_SIZE env",
			cr: func() *api.PerconaXtraDBCluster {
				cr := createCR()
				cr.Spec.CRVersion = "1.20.0"
				return cr
			}(),
			expectedLabels: map[string]string{
				"app.kubernetes.io/component":  "pitr",
				"app.kubernetes.io/instance":   "test-cluster",
				"app.kubernetes.io/managed-by": "percona-xtradb-cluster-operator",
				"app.kubernetes.io/name":       "percona-xtradb-cluster",
				"app.kubernetes.io/part-of":    "percona-xtradb-cluster",
				"storage-type":                 "s3",
			},
			expectedMatchLabels: map[string]string{
				"app.kubernetes.io/component":  "pitr",
				"app.kubernetes.io/instance":   "test-cluster",
				"app.kubernetes.io/managed-by": "percona-xtradb-cluster-operator",
				"app.kubernetes.io/name":       "percona-xtradb-cluster",
				"app.kubernetes.io/part-of":    "percona-xtradb-cluster",
			},
			expectedEnvNames: []string{
				"SECRET_ACCESS_KEY", "ACCESS_KEY_ID", "S3_SESSION_TOKEN", "S3_BUCKET_URL", "DEFAULT_REGION",
				"S3_CHECKSUM_ALGORITHM", "STORAGE_TYPE", "ENDPOINT", "VERIFY_TLS", "PXC_SERVICE", "PXC_USER",
				"PXC_PASS", "COLLECT_SPAN_SEC", "BUFFER_SIZE", "TIMEOUT_SECONDS", "GTID_CACHE_KEY",
			},
		},
		{
			name: "Current version has no BUFFER_SIZE env",
			cr:   createCR(),
			expectedLabels: map[string]string{
				"app.kubernetes.io/component":  "pitr",
				"app.kubernetes.io/instance":   "test-cluster",
				"app.kubernetes.io/managed-by": "percona-xtradb-cluster-operator",
				"app.kubernetes.io/name":       "percona-xtradb-cluster",
				"app.kubernetes.io/part-of":    "percona-xtradb-cluster",
				"storage-type":                 "s3",
			},
			expectedMatchLabels: map[string]string{
				"app.kubernetes.io/component":  "pitr",
				"app.kubernetes.io/instance":   "test-cluster",
				"app.kubernetes.io/managed-by": "percona-xtradb-cluster-operator",
				"app.kubernetes.io/name":       "percona-xtradb-cluster",
				"app.kubernetes.io/part-of":    "percona-xtradb-cluster",
			},
			expectedEnvNames: []string{
				"SECRET_ACCESS_KEY", "ACCESS_KEY_ID", "S3_SESSION_TOKEN", "S3_BUCKET_URL", "DEFAULT_REGION",
				"S3_CHECKSUM_ALGORITHM", "STORAGE_TYPE", "ENDPOINT", "VERIFY_TLS", "PXC_SERVICE", "PXC_USER",
				"PXC_PASS", "COLLECT_SPAN_SEC", "TIMEOUT_SECONDS", "GTID_CACHE_KEY",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			depl, err := GetDeployment(tt.cr, "perconalab/percona-xtradb-cluster-operator:main", tt.existingMatchLabels)
			if err != nil {
				t.Errorf("GetDeployment() error = %v", err)
				return
			}

			if !reflect.DeepEqual(depl.Spec.Template.ObjectMeta.Labels, tt.expectedLabels) {
				t.Errorf("Pod template labels = %v, want %v", depl.Spec.Template.ObjectMeta.Labels, tt.expectedLabels)
			}

			if !reflect.DeepEqual(depl.Spec.Selector.MatchLabels, tt.expectedMatchLabels) {
				t.Errorf("Selector matchLabels = %v, want %v", depl.Spec.Selector.MatchLabels, tt.expectedMatchLabels)
			}

			if tt.expectedEnvNames != nil {
				var envNames []string
				for _, env := range depl.Spec.Template.Spec.Containers[0].Env {
					envNames = append(envNames, env.Name)
				}
				assert.Equal(t, tt.expectedEnvNames, envNames)
			}

			if tt.cr.CompareVersionWith("1.16.0") >= 0 && tt.cr.CompareVersionWith("1.18.0") < 0 {
				if !reflect.DeepEqual(depl.Labels, tt.expectedLabels) {
					t.Errorf("Deployment labels = %v, want %v", depl.Labels, tt.expectedLabels)
				}
			} else {
				if len(depl.Labels) != 0 {
					t.Errorf("Deployment labels = %v, want empty", depl.Labels)
				}
			}
		})
	}
}

func TestGetBufferSize(t *testing.T) {
	tests := []struct {
		name      string
		resources corev1.ResourceRequirements
		expected  int64
	}{
		{
			name:     "no resources",
			expected: 0,
		},
		{
			name: "cpu only",
			resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m")},
			},
			expected: 0,
		},
		{
			name: "memory request only",
			resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1000")},
			},
			expected: 750,
		},
		{
			name: "memory limit only",
			resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("2000")},
			},
			expected: 1500,
		},
		{
			name: "limit takes precedence over request",
			resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1000")},
				Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("2000")},
			},
			expected: 1500,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := api.PerconaXtraDBClusterSpec{
				Backup: &api.BackupSpec{
					PITR: api.PITRSpec{Resources: tt.resources},
				},
			}
			assert.Equal(t, tt.expected, getBufferSize(spec))
		})
	}
}

func TestGetStorageEnvsAzureContainerPath(t *testing.T) {
	tests := map[string]struct {
		crVersion string
		azure     api.BackupStorageAzureSpec
		expected  string
	}{
		"no prefix": {
			crVersion: version.Version(),
			azure:     api.BackupStorageAzureSpec{ContainerPath: "pxc", CredentialsSecret: "s"},
			expected:  "pxc",
		},
		"prefix is appended to the container": {
			crVersion: version.Version(),
			azure:     api.BackupStorageAzureSpec{ContainerPath: "pxc", Prefix: "p3", CredentialsSecret: "s"},
			expected:  "pxc/p3",
		},
		"prefix is appended to the container path": {
			crVersion: version.Version(),
			azure:     api.BackupStorageAzureSpec{ContainerPath: "pxc/data", Prefix: "p3/", CredentialsSecret: "s"},
			expected:  "pxc/data/p3",
		},
		"prefix is ignored before 1.21.0": {
			crVersion: "1.20.0",
			azure:     api.BackupStorageAzureSpec{ContainerPath: "pxc/data", Prefix: "p3", CredentialsSecret: "s"},
			expected:  "pxc/data",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			azure := tt.azure
			cr := &api.PerconaXtraDBCluster{
				Spec: api.PerconaXtraDBClusterSpec{
					CRVersion: tt.crVersion,
					Backup: &api.BackupSpec{
						PITR: api.PITRSpec{StorageName: "st"},
						Storages: map[string]*api.BackupStorageSpec{
							"st": {Type: api.BackupStorageAzure, Azure: &azure},
						},
					},
				},
			}

			envs, err := getStorageEnvs(cr)
			require.NoError(t, err)

			idx := slices.IndexFunc(envs, func(e corev1.EnvVar) bool { return e.Name == "AZURE_CONTAINER_PATH" })
			require.NotEqual(t, -1, idx)
			assert.Equal(t, tt.expected, envs[idx].Value)
		})
	}
}

func TestGetStorageEnvsS3Prefix(t *testing.T) {
	tests := map[string]struct {
		crVersion string
		s3        api.BackupStorageS3Spec
		expected  string
	}{
		"no prefix": {
			crVersion: version.Version(),
			s3:        api.BackupStorageS3Spec{Bucket: "pxc", Region: "us-east-1", CredentialsSecret: "s"},
			expected:  "pxc",
		},
		"prefix is appended to the bucket": {
			crVersion: version.Version(),
			s3:        api.BackupStorageS3Spec{Bucket: "pxc", Prefix: "p3", Region: "us-east-1", CredentialsSecret: "s"},
			expected:  "pxc/p3",
		},
		"prefix is appended to the bucket path": {
			crVersion: version.Version(),
			s3:        api.BackupStorageS3Spec{Bucket: "pxc/data", Prefix: "p3/", Region: "us-east-1", CredentialsSecret: "s"},
			expected:  "pxc/data/p3",
		},
		"prefix is ignored before 1.21.0": {
			crVersion: "1.20.0",
			s3:        api.BackupStorageS3Spec{Bucket: "pxc/data", Prefix: "p3", Region: "us-east-1", CredentialsSecret: "s"},
			expected:  "pxc/data",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			s3 := tt.s3
			cr := &api.PerconaXtraDBCluster{
				Spec: api.PerconaXtraDBClusterSpec{
					CRVersion: tt.crVersion,
					Backup: &api.BackupSpec{
						PITR: api.PITRSpec{StorageName: "st"},
						Storages: map[string]*api.BackupStorageSpec{
							"st": {Type: api.BackupStorageS3, S3: &s3},
						},
					},
				},
			}

			envs, err := getStorageEnvs(cr)
			require.NoError(t, err)

			idx := slices.IndexFunc(envs, func(e corev1.EnvVar) bool { return e.Name == "S3_BUCKET_URL" })
			require.NotEqual(t, -1, idx)
			assert.Equal(t, tt.expected, envs[idx].Value)
		})
	}
}
