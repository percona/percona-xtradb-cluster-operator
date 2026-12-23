package v1

import (
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxctls"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/version"
)

func TestReconcileAffinity(t *testing.T) {
	cases := []struct {
		name     string
		pod      *PodSpec
		desiered *PodSpec
	}{
		{
			name: "no affinity set",
			pod:  &PodSpec{},
			desiered: &PodSpec{
				Affinity: &PodAffinity{
					TopologyKey: &DefaultAffinityTopologyKey,
				},
			},
		},
		{
			name: "wrong antiAffinityTopologyKey",
			pod: &PodSpec{
				Affinity: &PodAffinity{
					TopologyKey: func(s string) *string { return &s }("beta.kubernetes.io/instance-type"),
				},
			},
			desiered: &PodSpec{
				Affinity: &PodAffinity{
					TopologyKey: &DefaultAffinityTopologyKey,
				},
			},
		},
		{
			name: "valid antiAffinityTopologyKey",
			pod: &PodSpec{
				Affinity: &PodAffinity{
					TopologyKey: func(s string) *string { return &s }("kubernetes.io/hostname"),
				},
			},
			desiered: &PodSpec{
				Affinity: &PodAffinity{
					TopologyKey: func(s string) *string { return &s }("kubernetes.io/hostname"),
				},
			},
		},
		{
			name: "valid antiAffinityTopologyKey with Advanced",
			pod: &PodSpec{
				Affinity: &PodAffinity{
					TopologyKey: func(s string) *string { return &s }("kubernetes.io/hostname"),
					Advanced: &corev1.Affinity{
						NodeAffinity: &corev1.NodeAffinity{},
					},
				},
			},
			desiered: &PodSpec{
				Affinity: &PodAffinity{
					Advanced: &corev1.Affinity{
						NodeAffinity: &corev1.NodeAffinity{},
					},
				},
			},
		},
	}

	for _, c := range cases {
		c.pod.reconcileAffinityOpts()
		if !reflect.DeepEqual(c.desiered.Affinity, c.pod.Affinity) {
			t.Errorf("case %q:\n want: %#v\n have: %#v", c.name, c.desiered.Affinity, c.pod.Affinity)
		}
	}
}

func TestGetRetention(t *testing.T) {
	tests := map[string]struct {
		input    PXCScheduledBackupSchedule
		expected *PXCScheduledBackupRetention
	}{
		"both keep and retention are configured - the retention config is used": {
			input: PXCScheduledBackupSchedule{
				Keep: 3,
				Retention: &PXCScheduledBackupRetention{
					Type:              pxcScheduledBackupRetentionCount,
					Count:             4,
					DeleteFromStorage: false,
				},
			},
			expected: &PXCScheduledBackupRetention{
				Type:              pxcScheduledBackupRetentionCount,
				Count:             4,
				DeleteFromStorage: false,
			},
		},
		"only keep is configured - the keep config is transformed to PXCScheduledBackupRetention": {
			input: PXCScheduledBackupSchedule{
				Keep: 10,
			},
			expected: &PXCScheduledBackupRetention{
				Type:              "count",
				Count:             10,
				DeleteFromStorage: true,
			},
		},
		"nothing is configure - return zero count": {
			input: PXCScheduledBackupSchedule{
				Keep: 0,
			},
			expected: &PXCScheduledBackupRetention{
				Type:              "count",
				Count:             0,
				DeleteFromStorage: true,
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			actual := tc.input.GetRetention()

			if actual.Type != tc.expected.Type {
				t.Errorf("unexpected Type: got %q, want %q", actual.Type, tc.expected.Type)
			}

			if actual.Count != tc.expected.Count {
				t.Errorf("unexpected Count: got %d, want %d", actual.Count, tc.expected.Count)
			}

			if actual.DeleteFromStorage != tc.expected.DeleteFromStorage {
				t.Errorf("unexpected DeleteFromStorage: got %t, want %t", actual.DeleteFromStorage, tc.expected.DeleteFromStorage)
			}
		})
	}
}

func TestGetLoadBalancerClass(t *testing.T) {
	tests := map[string]struct {
		exposeType          corev1.ServiceType
		loadBalancerClass   *string
		expectedErrorString string
	}{
		"not a LoadBalancer type": {
			exposeType:          corev1.ServiceTypeClusterIP,
			expectedErrorString: "expose type ClusterIP is not LoadBalancer",
		},
		"load balancer class is nil": {
			exposeType:          corev1.ServiceTypeLoadBalancer,
			expectedErrorString: "",
		},
		"load balancer class is empty string": {
			exposeType:          corev1.ServiceTypeLoadBalancer,
			loadBalancerClass:   new(""),
			expectedErrorString: "load balancer class not provided or is empty",
		},
		"valid load balancer class": {
			exposeType:        corev1.ServiceTypeLoadBalancer,
			loadBalancerClass: new("my-lb-class"),
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			spec := ServiceExpose{
				Type:              tt.exposeType,
				LoadBalancerClass: tt.loadBalancerClass,
			}
			class, err := spec.GetLoadBalancerClass()
			if class != nil && class != tt.loadBalancerClass {
				t.Fatal("expected lb class:", tt.loadBalancerClass, "; got:", class)
			}
			if err != nil && err.Error() != tt.expectedErrorString {
				t.Fatal("expected err:", tt.expectedErrorString, "; got:", err.Error())
			}
		})
	}
}

func TestBackupStorageS3SpecBucketAndPrefix(t *testing.T) {
	tests := map[string]struct {
		spec           BackupStorageS3Spec
		expectedBucket string
		expectedPrefix string
	}{
		"bucket only": {
			spec: BackupStorageS3Spec{
				Bucket: "backups",
			},
			expectedBucket: "backups",
			expectedPrefix: "",
		},
		"bucket path only": {
			spec: BackupStorageS3Spec{
				Bucket: "backups/daily/",
			},
			expectedBucket: "backups",
			expectedPrefix: "daily/",
		},
		"explicit prefix only": {
			spec: BackupStorageS3Spec{
				Bucket: "backups",
				Prefix: "cluster-a/",
			},
			expectedBucket: "backups",
			expectedPrefix: "cluster-a",
		},
		"bucket path and explicit prefix": {
			spec: BackupStorageS3Spec{
				Bucket: "backups/daily/",
				Prefix: "cluster-a/",
			},
			expectedBucket: "backups",
			expectedPrefix: "daily/cluster-a",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			bucket, prefix, err := tt.spec.BucketAndPrefix()
			require.NoError(t, err)

			assert.Equal(t, tt.expectedBucket, bucket)
			assert.Equal(t, tt.expectedPrefix, prefix)
		})
	}
}

func TestBackupStorageAzureSpecContainerAndPrefix(t *testing.T) {
	tests := map[string]struct {
		spec              BackupStorageAzureSpec
		expectedContainer string
		expectedPrefix    string
	}{
		"container only": {
			spec: BackupStorageAzureSpec{
				ContainerPath: "backups",
			},
			expectedContainer: "backups",
			expectedPrefix:    "",
		},
		"container path only": {
			spec: BackupStorageAzureSpec{
				ContainerPath: "backups/daily/",
			},
			expectedContainer: "backups",
			expectedPrefix:    "daily/",
		},
		"explicit prefix only": {
			spec: BackupStorageAzureSpec{
				ContainerPath: "backups",
				Prefix:        "cluster-a/",
			},
			expectedContainer: "backups",
			expectedPrefix:    "cluster-a",
		},
		"container path and explicit prefix": {
			spec: BackupStorageAzureSpec{
				ContainerPath: "backups/daily/",
				Prefix:        "cluster-a/",
			},
			expectedContainer: "backups",
			expectedPrefix:    "daily/cluster-a",
		},
		"explicit prefix with leading slash is preserved": {
			spec: BackupStorageAzureSpec{
				ContainerPath: "backups",
				Prefix:        "/cluster-a",
			},
			expectedContainer: "backups",
			expectedPrefix:    "/cluster-a",
		},
		"container path with trailing slash and prefix with leading slash": {
			spec: BackupStorageAzureSpec{
				ContainerPath: "backups/daily/",
				Prefix:        "/cluster-a",
			},
			expectedContainer: "backups",
			expectedPrefix:    "daily/cluster-a",
		},
		"prefix of only a slash keeps container path prefix": {
			spec: BackupStorageAzureSpec{
				ContainerPath: "backups/daily/",
				Prefix:        "/",
			},
			expectedContainer: "backups",
			expectedPrefix:    "daily/",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			container, prefix := tt.spec.ContainerAndPrefix()

			assert.Equal(t, tt.expectedContainer, container)
			assert.Equal(t, tt.expectedPrefix, prefix)
		})
	}
}

func TestBackupStorageAzureSpecContainerPathWithPrefix(t *testing.T) {
	tests := map[string]struct {
		spec     BackupStorageAzureSpec
		expected string
	}{
		"container only": {
			spec:     BackupStorageAzureSpec{ContainerPath: "backups"},
			expected: "backups",
		},
		"container path only is returned unchanged": {
			spec:     BackupStorageAzureSpec{ContainerPath: "backups/daily/"},
			expected: "backups/daily/",
		},
		"explicit prefix": {
			spec:     BackupStorageAzureSpec{ContainerPath: "backups", Prefix: "cluster-a"},
			expected: "backups/cluster-a",
		},
		"explicit prefix with trailing slash": {
			spec:     BackupStorageAzureSpec{ContainerPath: "backups", Prefix: "cluster-a/"},
			expected: "backups/cluster-a",
		},
		"container path and explicit prefix": {
			spec:     BackupStorageAzureSpec{ContainerPath: "backups/daily/", Prefix: "cluster-a/"},
			expected: "backups/daily/cluster-a",
		},
		"explicit prefix with leading slash is preserved": {
			spec:     BackupStorageAzureSpec{ContainerPath: "backups", Prefix: "/cluster-a"},
			expected: "backups//cluster-a",
		},
		"container path with trailing slash and prefix with leading slash": {
			spec:     BackupStorageAzureSpec{ContainerPath: "backups/daily/", Prefix: "/cluster-a"},
			expected: "backups/daily/cluster-a",
		},
		"prefix of only a slash": {
			spec:     BackupStorageAzureSpec{ContainerPath: "backups", Prefix: "/"},
			expected: "backups",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.expected, tt.spec.ContainerPathWithPrefix())
		})
	}
}

func TestBackupStorageS3SpecForcePath(t *testing.T) {
	tests := map[string]struct {
		spec              BackupStorageS3Spec
		expectedEndpoint  string
		expectedBucketURL string
		expectedBucket    string
		expectedPrefix    string
	}{
		"full endpoint url path is used when force path style is enabled": {
			spec: BackupStorageS3Spec{
				Bucket:         "ignored-bucket",
				EndpointURL:    "https://s3.example.com/my-bucket/prefix",
				ForcePathStyle: true,
			},
			expectedEndpoint:  "https://s3.example.com",
			expectedBucketURL: "my-bucket/prefix",
			expectedBucket:    "my-bucket",
			expectedPrefix:    "prefix/",
		},
		"endpoint url without path falls back to bucket": {
			spec: BackupStorageS3Spec{
				Bucket:         "my-bucket/prefix",
				EndpointURL:    "https://s3.example.com",
				ForcePathStyle: true,
			},
			expectedEndpoint:  "https://s3.example.com",
			expectedBucketURL: "my-bucket/prefix",
			expectedBucket:    "my-bucket",
			expectedPrefix:    "prefix/",
		},
		"root-only endpoint path falls back to bucket": {
			spec: BackupStorageS3Spec{
				Bucket:         "my-bucket/prefix",
				EndpointURL:    "https://s3.example.com/",
				ForcePathStyle: true,
			},
			expectedEndpoint:  "https://s3.example.com",
			expectedBucketURL: "my-bucket/prefix",
			expectedBucket:    "my-bucket",
			expectedPrefix:    "prefix/",
		},
		"scheme-less endpoint path is split into endpoint and bucket": {
			spec: BackupStorageS3Spec{
				Bucket:         "ignored-bucket",
				EndpointURL:    "s3.example.com/my-bucket/prefix",
				ForcePathStyle: true,
			},
			expectedEndpoint:  "s3.example.com",
			expectedBucketURL: "my-bucket/prefix",
			expectedBucket:    "my-bucket",
			expectedPrefix:    "prefix/",
		},
		"trailing slash is normalized in prefix": {
			spec: BackupStorageS3Spec{
				Bucket:         "ignored-bucket",
				EndpointURL:    "https://s3.example.com/my-bucket/prefix/",
				ForcePathStyle: true,
			},
			expectedEndpoint:  "https://s3.example.com",
			expectedBucketURL: "my-bucket/prefix/",
			expectedBucket:    "my-bucket",
			expectedPrefix:    "prefix/",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			gotEndpoint, err := tt.spec.Endpoint()
			assert.NoError(t, err)
			assert.Equal(t, tt.expectedEndpoint, gotEndpoint)

			gotBucketURL, err := tt.spec.BucketURL()
			assert.NoError(t, err)
			assert.Equal(t, tt.expectedBucketURL, gotBucketURL)

			gotBucket, gotPrefix, err := tt.spec.BucketAndPrefix()
			assert.NoError(t, err)
			assert.Equal(t, tt.expectedBucket, gotBucket)
			assert.Equal(t, tt.expectedPrefix, gotPrefix)
		})
	}
}

func TestCheckNSetDefaults(t *testing.T) {
	minimalCr := PerconaXtraDBCluster{
		Spec: PerconaXtraDBClusterSpec{
			CRVersion: version.Version(),
			PXC: &PXCSpec{
				PodSpec: &PodSpec{
					Size:  3,
					Image: "some-image",
					VolumeSpec: &VolumeSpec{
						EmptyDir: &corev1.EmptyDirVolumeSource{},
					},
				},
			},
		},
	}
	t.Run("tls", func(t *testing.T) {
		ctx := t.Context()
		cr := minimalCr.DeepCopy()
		cr.Spec.TLS = &TLSSpec{
			Enabled: new(true),
		}

		assert.NoError(t, cr.CheckNSetDefaults(nil, logf.FromContext(ctx)))
		assert.Equal(t, &metav1.Duration{Duration: pxctls.DefaultCertValidity}, cr.Spec.TLS.Duration)
		assert.Equal(t, &metav1.Duration{Duration: pxctls.DefaultCAValidity}, cr.Spec.TLS.CADuration)

		cr = minimalCr.DeepCopy()
		cr.Spec.TLS = &TLSSpec{
			Enabled: new(false),
		}
		cr.Spec.Unsafe.TLS = true

		assert.NoError(t, cr.CheckNSetDefaults(nil, logf.FromContext(ctx)))
		assert.Equal(t, (*metav1.Duration)(nil), cr.Spec.TLS.Duration)
		assert.Equal(t, (*metav1.Duration)(nil), cr.Spec.TLS.CADuration)

		cr = minimalCr.DeepCopy()
		cr.Spec.TLS = &TLSSpec{
			Enabled:    new(true),
			Duration:   &metav1.Duration{Duration: time.Hour * 3000},
			CADuration: &metav1.Duration{Duration: time.Hour * 1000},
		}
		assert.EqualError(t, cr.CheckNSetDefaults(nil, logf.FromContext(ctx)), ".spec.tls.caValidityDuration shouldn't be smaller than .spec.tls.certValidityDuration")

		cr = minimalCr.DeepCopy()
		cr.Spec.TLS = &TLSSpec{
			Enabled:  new(true),
			Duration: &metav1.Duration{Duration: time.Hour * 30000},
		}
		assert.EqualError(t, cr.CheckNSetDefaults(nil, logf.FromContext(ctx)), ".spec.tls.caValidityDuration shouldn't be smaller than .spec.tls.certValidityDuration")

		cr = minimalCr.DeepCopy()
		cr.Spec.TLS = &TLSSpec{
			Enabled:    new(true),
			CADuration: &metav1.Duration{Duration: time.Hour * 2000},
		}
		assert.EqualError(t, cr.CheckNSetDefaults(nil, logf.FromContext(ctx)), ".spec.tls.caValidityDuration shouldn't be smaller than .spec.tls.certValidityDuration")

		cr = minimalCr.DeepCopy()
		cr.Spec.TLS = &TLSSpec{
			Enabled:    new(true),
			CADuration: &metav1.Duration{Duration: time.Hour * 720},
			Duration:   &metav1.Duration{Duration: time.Hour * 700},
		}
		assert.EqualError(t, cr.CheckNSetDefaults(nil, logf.FromContext(ctx)), ".spec.tls.caValidityDuration should be greater than 730 hours")

		cr = minimalCr.DeepCopy()
		cr.Spec.TLS = &TLSSpec{
			Enabled:  new(true),
			Duration: &metav1.Duration{Duration: time.Minute * 1},
		}
		assert.EqualError(t, cr.CheckNSetDefaults(nil, logf.FromContext(ctx)), ".spec.tls.certValidityDuration shouldn't be smaller than 1 hours")
	})

	t.Run("replication channels", func(t *testing.T) {
		tests := map[string]struct {
			pxcVersion               string
			expectedSourceRetryCount uint
		}{
			"unknown pxc version": {
				pxcVersion:               "",
				expectedSourceRetryCount: 10,
			},
			"pxc 8.0": {
				pxcVersion:               "8.0.42-33.1",
				expectedSourceRetryCount: 86400,
			},
			"pxc 8.4": {
				pxcVersion:               "8.4.5-5.1",
				expectedSourceRetryCount: 10,
			},
		}

		for name, tt := range tests {
			t.Run(name, func(t *testing.T) {
				ctx := t.Context()
				cr := minimalCr.DeepCopy()
				cr.Status.PXC.Version = tt.pxcVersion
				cr.Spec.PXC.ReplicationChannels = []ReplicationChannel{
					{
						Name:        "defaults",
						SourcesList: []ReplicationSource{{Host: "10.0.0.1"}},
					},
					{
						Name:        "custom",
						SourcesList: []ReplicationSource{{Host: "10.0.0.2"}},
						Config: &ReplicationChannelConfig{
							SourceRetryCount:   3,
							SourceConnectRetry: 10,
						},
					},
				}

				assert.NoError(t, cr.CheckNSetDefaults(nil, logf.FromContext(ctx)))

				channels := cr.Spec.PXC.ReplicationChannels
				require.NotNil(t, channels[0].Config)
				assert.Equal(t, tt.expectedSourceRetryCount, channels[0].Config.SourceRetryCount)
				assert.Equal(t, uint(60), channels[0].Config.SourceConnectRetry)
				assert.Equal(t, &ReplicationChannelConfig{SourceRetryCount: 3, SourceConnectRetry: 10}, channels[1].Config)

				cr = minimalCr.DeepCopy()
				cr.Status.PXC.Version = tt.pxcVersion
				cr.Spec.PXC.ReplicationChannels = []ReplicationChannel{{Name: "source", IsSource: true}}

				assert.NoError(t, cr.CheckNSetDefaults(nil, logf.FromContext(ctx)))
				assert.Nil(t, cr.Spec.PXC.ReplicationChannels[0].Config)
			})
		}
	})

	t.Run("deprecated probe names are resolved before defaults", func(t *testing.T) {
		ctx := t.Context()
		cr := minimalCr.DeepCopy()
		cr.Spec.PXC.ReadinessProbes = corev1.Probe{TimeoutSeconds: 9}

		assert.NoError(t, cr.CheckNSetDefaults(nil, logf.FromContext(ctx)))
		assert.Equal(t, int32(9), cr.Spec.PXC.ReadinessProbe.TimeoutSeconds)
		assert.Equal(t, int32(30), cr.Spec.PXC.ReadinessProbe.PeriodSeconds)
	})
}

func int32Ptr(v int32) *int32 { return &v }

func TestResolveDeprecatedProbes(t *testing.T) {
	newCR := func() *PerconaXtraDBCluster {
		return &PerconaXtraDBCluster{
			Spec: PerconaXtraDBClusterSpec{
				CRVersion: "1.21.0",
				PXC: &PXCSpec{
					PodSpec: &PodSpec{Enabled: true},
				},
				HAProxy: &HAProxySpec{
					PodSpec: PodSpec{Enabled: true},
				},
				ProxySQL: &ProxySQLSpec{
					PodSpec: PodSpec{Enabled: true},
				},
				PMM: &PMMSpec{},
			},
		}
	}

	tests := map[string]struct {
		setup        func(cr *PerconaXtraDBCluster)
		withDefaults bool
		check        func(t *testing.T, cr *PerconaXtraDBCluster)
	}{
		"deprecated only is copied": {
			setup: func(cr *PerconaXtraDBCluster) {
				cr.Spec.PXC.LivenessProbes = corev1.Probe{TimeoutSeconds: 9, PeriodSeconds: 11}
				cr.Spec.HAProxy.LivenessProbes = corev1.Probe{
					ProbeHandler:   corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{"x"}}},
					TimeoutSeconds: 8,
				}
				cr.Spec.ProxySQL.ReadinessProbes = corev1.Probe{TimeoutSeconds: 7}
				cr.Spec.PMM.ReadinessProbes = &corev1.Probe{TimeoutSeconds: 6}
			},
			check: func(t *testing.T, cr *PerconaXtraDBCluster) {
				assert.Equal(t, cr.Spec.PXC.LivenessProbes, cr.Spec.PXC.LivenessProbe)
				assert.Equal(t, []string{"x"}, cr.Spec.HAProxy.LivenessProbe.Exec.Command)
				assert.Equal(t, int32(8), cr.Spec.HAProxy.LivenessProbe.TimeoutSeconds)
				assert.Equal(t, int32(7), cr.Spec.ProxySQL.ReadinessProbe.TimeoutSeconds)
				require.NotNil(t, cr.Spec.PMM.ReadinessProbe)
				assert.Equal(t, int32(6), cr.Spec.PMM.ReadinessProbe.TimeoutSeconds)
			},
		},
		"new wins without merging": {
			setup: func(cr *PerconaXtraDBCluster) {
				cr.Spec.PXC.ReadinessProbes = corev1.Probe{TimeoutSeconds: 9, PeriodSeconds: 11}
				cr.Spec.PXC.ReadinessProbe = corev1.Probe{TimeoutSeconds: 3}
				cr.Spec.PMM.LivenessProbes = &corev1.Probe{TimeoutSeconds: 9}
				cr.Spec.PMM.LivenessProbe = &corev1.Probe{TimeoutSeconds: 3}
			},
			withDefaults: true,
			check: func(t *testing.T, cr *PerconaXtraDBCluster) {
				assert.Equal(t, int32(3), cr.Spec.PXC.ReadinessProbe.TimeoutSeconds)
				assert.Equal(t, int32(30), cr.Spec.PXC.ReadinessProbe.PeriodSeconds)
				assert.Equal(t, int32(3), cr.Spec.PMM.LivenessProbe.TimeoutSeconds)
			},
		},
		"legacy delay applies to the resolved probe": {
			setup: func(cr *PerconaXtraDBCluster) {
				cr.Spec.PXC.LivenessProbes = corev1.Probe{TimeoutSeconds: 9}
				cr.Spec.PXC.LivenessInitialDelaySeconds = new(int32(42))
			},
			withDefaults: true,
			check: func(t *testing.T, cr *PerconaXtraDBCluster) {
				assert.Equal(t, int32(42), cr.Spec.PXC.LivenessProbe.InitialDelaySeconds)
				assert.Equal(t, int32(9), cr.Spec.PXC.LivenessProbe.TimeoutSeconds)
			},
		},
		"absent sections do not panic": {
			setup: func(cr *PerconaXtraDBCluster) {
				cr.Spec.HAProxy = nil
				cr.Spec.ProxySQL = nil
				cr.Spec.PMM = nil
				cr.Spec.PXC.LivenessProbes = corev1.Probe{TimeoutSeconds: 9}
			},
			check: func(t *testing.T, cr *PerconaXtraDBCluster) {
				assert.Equal(t, int32(9), cr.Spec.PXC.LivenessProbe.TimeoutSeconds)
			},
		},
		"proxysql below 1.21.0 is resolved": {
			setup: func(cr *PerconaXtraDBCluster) {
				cr.Spec.CRVersion = "1.20.0"
				cr.Spec.ProxySQL.LivenessProbes = corev1.Probe{TimeoutSeconds: 9}
			},
			check: func(t *testing.T, cr *PerconaXtraDBCluster) {
				assert.Equal(t, int32(9), cr.Spec.ProxySQL.LivenessProbe.TimeoutSeconds)
			},
		},
		"pmm empty deprecated probe stays non-nil": {
			setup: func(cr *PerconaXtraDBCluster) {
				cr.Spec.PMM.LivenessProbes = &corev1.Probe{}
			},
			check: func(t *testing.T, cr *PerconaXtraDBCluster) {
				assert.NotNil(t, cr.Spec.PMM.LivenessProbe)
			},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cr := newCR()
			tt.setup(cr)

			cr.resolveDeprecatedProbes()
			if tt.withDefaults {
				cr.setProbesDefaults()
			}

			tt.check(t, cr)
		})
	}
}

func TestSetProbesDefaults(t *testing.T) {
	newCR := func() *PerconaXtraDBCluster {
		return &PerconaXtraDBCluster{
			Spec: PerconaXtraDBClusterSpec{
				CRVersion: "1.21.0",
				PXC: &PXCSpec{
					PodSpec: &PodSpec{Enabled: true},
				},
				HAProxy: &HAProxySpec{
					PodSpec: PodSpec{Enabled: true},
				},
				ProxySQL: &ProxySQLSpec{
					PodSpec: PodSpec{Enabled: true},
				},
			},
		}
	}

	t.Run("defaults are applied when everything is zero", func(t *testing.T) {
		cr := newCR()
		cr.setProbesDefaults()

		assert.Equal(t, corev1.Probe{
			ProbeHandler:        corev1.ProbeHandler{},
			InitialDelaySeconds: DefaultInitialDelaySeconds,
			TimeoutSeconds:      5,
			SuccessThreshold:    1,
			FailureThreshold:    3,
		}, cr.Spec.PXC.LivenessProbe)

		assert.Equal(t, corev1.Probe{
			ProbeHandler:        corev1.ProbeHandler{},
			InitialDelaySeconds: 15,
			PeriodSeconds:       30,
			TimeoutSeconds:      15,
			SuccessThreshold:    1,
			FailureThreshold:    5,
		}, cr.Spec.PXC.ReadinessProbe)

		assert.Equal(t, corev1.Probe{
			ProbeHandler:        corev1.ProbeHandler{},
			InitialDelaySeconds: 15,
			PeriodSeconds:       5,
			TimeoutSeconds:      1,
			SuccessThreshold:    1,
			FailureThreshold:    3,
		}, cr.Spec.HAProxy.ReadinessProbe)

		assert.Equal(t, corev1.Probe{
			ProbeHandler:        corev1.ProbeHandler{},
			InitialDelaySeconds: 60,
			PeriodSeconds:       30,
			TimeoutSeconds:      5,
			SuccessThreshold:    1,
			FailureThreshold:    4,
		}, cr.Spec.HAProxy.LivenessProbe)

		assert.Equal(t, corev1.Probe{
			ProbeHandler:        corev1.ProbeHandler{},
			InitialDelaySeconds: 15,
			PeriodSeconds:       5,
			TimeoutSeconds:      5,
			SuccessThreshold:    1,
			FailureThreshold:    3,
		}, cr.Spec.ProxySQL.ReadinessProbe)

		assert.Equal(t, corev1.Probe{
			ProbeHandler:        corev1.ProbeHandler{},
			InitialDelaySeconds: 60,
			PeriodSeconds:       30,
			TimeoutSeconds:      5,
			SuccessThreshold:    1,
			FailureThreshold:    4,
		}, cr.Spec.ProxySQL.LivenessProbe)
	})

	t.Run("partial overrides are preserved and the rest defaulted", func(t *testing.T) {
		cr := newCR()
		cr.Spec.PXC.ReadinessProbe.TimeoutSeconds = 99
		cr.Spec.HAProxy.LivenessProbe.FailureThreshold = 7
		cr.Spec.ProxySQL.ReadinessProbe.PeriodSeconds = 42

		cr.setProbesDefaults()

		assert.Equal(t, int32(99), cr.Spec.PXC.ReadinessProbe.TimeoutSeconds)
		assert.Equal(t, int32(15), cr.Spec.PXC.ReadinessProbe.InitialDelaySeconds)
		assert.Equal(t, int32(30), cr.Spec.PXC.ReadinessProbe.PeriodSeconds)
		assert.Equal(t, int32(5), cr.Spec.PXC.ReadinessProbe.FailureThreshold)

		assert.Equal(t, int32(7), cr.Spec.HAProxy.LivenessProbe.FailureThreshold)
		assert.Equal(t, int32(60), cr.Spec.HAProxy.LivenessProbe.InitialDelaySeconds)
		assert.Equal(t, int32(30), cr.Spec.HAProxy.LivenessProbe.PeriodSeconds)
		assert.Equal(t, int32(5), cr.Spec.HAProxy.LivenessProbe.TimeoutSeconds)

		assert.Equal(t, int32(42), cr.Spec.ProxySQL.ReadinessProbe.PeriodSeconds)
		assert.Equal(t, int32(15), cr.Spec.ProxySQL.ReadinessProbe.InitialDelaySeconds)
		assert.Equal(t, int32(5), cr.Spec.ProxySQL.ReadinessProbe.TimeoutSeconds)
	})

	t.Run("fully supplied values are preserved as-is", func(t *testing.T) {
		cr := newCR()
		full := corev1.Probe{
			InitialDelaySeconds: 11,
			PeriodSeconds:       22,
			TimeoutSeconds:      33,
			SuccessThreshold:    1,
			FailureThreshold:    44,
		}
		cr.Spec.PXC.LivenessProbe = *full.DeepCopy()
		cr.Spec.PXC.ReadinessProbe = *full.DeepCopy()
		cr.Spec.HAProxy.LivenessProbe = *full.DeepCopy()
		cr.Spec.HAProxy.ReadinessProbe = *full.DeepCopy()
		cr.Spec.ProxySQL.LivenessProbe = *full.DeepCopy()
		cr.Spec.ProxySQL.ReadinessProbe = *full.DeepCopy()

		cr.setProbesDefaults()

		assert.Equal(t, full, cr.Spec.PXC.LivenessProbe)
		assert.Equal(t, full, cr.Spec.PXC.ReadinessProbe)
		assert.Equal(t, full, cr.Spec.HAProxy.LivenessProbe)
		assert.Equal(t, full, cr.Spec.HAProxy.ReadinessProbe)
		assert.Equal(t, full, cr.Spec.ProxySQL.LivenessProbe)
		assert.Equal(t, full, cr.Spec.ProxySQL.ReadinessProbe)
	})

	t.Run("HAProxy probes are untouched when HAProxy is not enabled", func(t *testing.T) {
		cr := newCR()
		cr.Spec.HAProxy.Enabled = false

		cr.setProbesDefaults()

		assert.Equal(t, corev1.Probe{}, cr.Spec.HAProxy.LivenessProbe)
		assert.Equal(t, corev1.Probe{}, cr.Spec.HAProxy.ReadinessProbe)
	})

	t.Run("ProxySQL probes are untouched when ProxySQL is not enabled", func(t *testing.T) {
		cr := newCR()
		cr.Spec.ProxySQL.Enabled = false

		cr.setProbesDefaults()

		assert.Equal(t, corev1.Probe{}, cr.Spec.ProxySQL.LivenessProbe)
		assert.Equal(t, corev1.Probe{}, cr.Spec.ProxySQL.ReadinessProbe)
	})

	t.Run("ProxySQL probes are untouched below the 1.21.0 version gate", func(t *testing.T) {
		cr := newCR()
		cr.Spec.CRVersion = "1.20.0"

		cr.setProbesDefaults()

		assert.Equal(t, corev1.Probe{}, cr.Spec.ProxySQL.LivenessProbe)
		assert.Equal(t, corev1.Probe{}, cr.Spec.ProxySQL.ReadinessProbe)
	})

	t.Run("ProxySQL probes get defaults at and above the 1.21.0 version gate", func(t *testing.T) {
		cr := newCR()
		cr.Spec.CRVersion = "1.22.0"

		cr.setProbesDefaults()

		assert.Equal(t, int32(15), cr.Spec.ProxySQL.ReadinessProbe.InitialDelaySeconds)
		assert.Equal(t, int32(60), cr.Spec.ProxySQL.LivenessProbe.InitialDelaySeconds)
	})

	t.Run("legacy initial delay fields take precedence over the probe struct", func(t *testing.T) {
		cr := newCR()
		cr.Spec.PXC.LivenessInitialDelaySeconds = int32Ptr(123)
		cr.Spec.PXC.ReadinessInitialDelaySeconds = int32Ptr(234)
		cr.Spec.PXC.LivenessProbe.InitialDelaySeconds = 999
		cr.Spec.PXC.ReadinessProbe.InitialDelaySeconds = 999

		cr.Spec.HAProxy.LivenessInitialDelaySeconds = int32Ptr(321)
		cr.Spec.HAProxy.ReadinessInitialDelaySeconds = int32Ptr(432)
		cr.Spec.HAProxy.LivenessProbe.InitialDelaySeconds = 999
		cr.Spec.HAProxy.ReadinessProbe.InitialDelaySeconds = 999

		cr.setProbesDefaults()

		assert.Equal(t, int32(123), cr.Spec.PXC.LivenessProbe.InitialDelaySeconds)
		assert.Equal(t, int32(234), cr.Spec.PXC.ReadinessProbe.InitialDelaySeconds)
		assert.Equal(t, int32(321), cr.Spec.HAProxy.LivenessProbe.InitialDelaySeconds)
		assert.Equal(t, int32(432), cr.Spec.HAProxy.ReadinessProbe.InitialDelaySeconds)
	})

	t.Run("legacy initial delay fields explicitly set to zero are honored, not defaulted", func(t *testing.T) {
		cr := newCR()
		cr.Spec.PXC.LivenessInitialDelaySeconds = int32Ptr(0)
		cr.Spec.PXC.ReadinessInitialDelaySeconds = int32Ptr(0)
		cr.Spec.HAProxy.LivenessInitialDelaySeconds = int32Ptr(0)
		cr.Spec.HAProxy.ReadinessInitialDelaySeconds = int32Ptr(0)

		cr.setProbesDefaults()

		assert.Equal(t, int32(0), cr.Spec.PXC.LivenessProbe.InitialDelaySeconds)
		assert.Equal(t, int32(0), cr.Spec.PXC.ReadinessProbe.InitialDelaySeconds)
		assert.Equal(t, int32(0), cr.Spec.HAProxy.LivenessProbe.InitialDelaySeconds)
		assert.Equal(t, int32(0), cr.Spec.HAProxy.ReadinessProbe.InitialDelaySeconds)

		// the rest of the fields are still defaulted normally
		assert.Equal(t, int32(5), cr.Spec.PXC.LivenessProbe.TimeoutSeconds)
		assert.Equal(t, int32(5), cr.Spec.HAProxy.LivenessProbe.TimeoutSeconds)
	})

	t.Run("supplied InitialDelaySeconds is preserved when no legacy field is set", func(t *testing.T) {
		cr := newCR()
		cr.Spec.PXC.LivenessProbe.InitialDelaySeconds = 77
		cr.Spec.HAProxy.ReadinessProbe.InitialDelaySeconds = 88
		cr.Spec.ProxySQL.LivenessProbe.InitialDelaySeconds = 99

		cr.setProbesDefaults()

		assert.Equal(t, int32(77), cr.Spec.PXC.LivenessProbe.InitialDelaySeconds)
		assert.Equal(t, int32(88), cr.Spec.HAProxy.ReadinessProbe.InitialDelaySeconds)
		assert.Equal(t, int32(99), cr.Spec.ProxySQL.LivenessProbe.InitialDelaySeconds)
	})
}

func TestExtraPVCVolumeMounts(t *testing.T) {
	ctx := t.Context()

	tests := map[string]struct {
		extraPVCs []ExtraPVC
		expected  []corev1.VolumeMount
	}{
		"nil extra PVCs": {
			extraPVCs: nil,
			expected:  nil,
		},
		"empty extra PVCs": {
			extraPVCs: []ExtraPVC{},
			expected:  nil,
		},
		"single extra PVC without subPath and readOnly": {
			extraPVCs: []ExtraPVC{
				{
					Name:      "extra-data",
					ClaimName: "extra-storage-0",
					MountPath: "/var/lib/mysql-extra",
				},
			},
			expected: []corev1.VolumeMount{
				{
					Name:      "extra-data",
					MountPath: "/var/lib/mysql-extra",
					SubPath:   "",
					ReadOnly:  false,
				},
			},
		},
		"single extra PVC with subPath and readOnly": {
			extraPVCs: []ExtraPVC{
				{
					Name:      "backup-volume",
					ClaimName: "backup-storage-0",
					MountPath: "/backups",
					SubPath:   "mysql",
					ReadOnly:  true,
				},
			},
			expected: []corev1.VolumeMount{
				{
					Name:      "backup-volume",
					MountPath: "/backups",
					SubPath:   "mysql",
					ReadOnly:  true,
				},
			},
		},
		"multiple extra PVCs": {
			extraPVCs: []ExtraPVC{
				{
					Name:      "extra-data",
					ClaimName: "extra-storage-0",
					MountPath: "/var/lib/mysql-extra",
				},
				{
					Name:      "backup-volume",
					ClaimName: "backup-storage-0",
					MountPath: "/backups",
					SubPath:   "mysql",
					ReadOnly:  true,
				},
			},
			expected: []corev1.VolumeMount{
				{
					Name:      "extra-data",
					MountPath: "/var/lib/mysql-extra",
					SubPath:   "",
					ReadOnly:  false,
				},
				{
					Name:      "backup-volume",
					MountPath: "/backups",
					SubPath:   "mysql",
					ReadOnly:  true,
				},
			},
		},
		"duplicate names - only first should be included": {
			extraPVCs: []ExtraPVC{
				{
					Name:      "extra-data",
					ClaimName: "extra-storage-0",
					MountPath: "/var/lib/mysql-extra",
				},
				{
					Name:      "extra-data",
					ClaimName: "extra-storage-1",
					MountPath: "/var/lib/mysql-extra2",
				},
			},
			expected: []corev1.VolumeMount{
				{
					Name:      "extra-data",
					MountPath: "/var/lib/mysql-extra",
					SubPath:   "",
					ReadOnly:  false,
				},
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			actual := ExtraPVCVolumeMounts(ctx, tc.extraPVCs)
			assert.Equal(t, tc.expected, actual)
		})
	}
}

func TestIsReadOnly(t *testing.T) {
	tests := map[string]struct {
		channels []ReplicationChannel
		expected bool
	}{
		"no replication channels": {
			channels: nil,
			expected: false,
		},
		"empty replication channels": {
			channels: []ReplicationChannel{},
			expected: false,
		},
		"single source channel": {
			channels: []ReplicationChannel{
				{Name: "source-channel", IsSource: true},
			},
			expected: false,
		},
		"single replica channel": {
			channels: []ReplicationChannel{
				{Name: "replica-channel", IsSource: false},
			},
			expected: true,
		},
		"all channels are source": {
			channels: []ReplicationChannel{
				{Name: "channel-1", IsSource: true},
				{Name: "channel-2", IsSource: true},
			},
			expected: false,
		},
		"mixed channels - first source, second replica": {
			channels: []ReplicationChannel{
				{Name: "channel-1", IsSource: true},
				{Name: "channel-2", IsSource: false},
			},
			expected: true,
		},
		"mixed channels - first replica, second source": {
			channels: []ReplicationChannel{
				{Name: "channel-1", IsSource: false},
				{Name: "channel-2", IsSource: true},
			},
			expected: true,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cr := &PerconaXtraDBCluster{
				Spec: PerconaXtraDBClusterSpec{
					PXC: &PXCSpec{
						ReplicationChannels: tt.channels,
					},
				},
			}
			assert.Equal(t, tt.expected, cr.IsReadOnly())
		})
	}
}

func TestValidateExtraPVCs(t *testing.T) {
	tests := map[string]struct {
		extraPVCs []ExtraPVC
		errMsg    string
	}{
		"nil extra PVCs": {
			extraPVCs: nil,
		},
		"empty extra PVCs": {
			extraPVCs: []ExtraPVC{},
		},
		"valid single extra PVC": {
			extraPVCs: []ExtraPVC{
				{
					Name:      "extra-data",
					ClaimName: "extra-storage-0",
					MountPath: "/var/lib/mysql-extra",
				},
			},
		},
		"valid multiple extra PVCs": {
			extraPVCs: []ExtraPVC{
				{
					Name:      "extra-data",
					ClaimName: "extra-storage-0",
					MountPath: "/var/lib/mysql-extra",
				},
				{
					Name:      "backup-volume",
					ClaimName: "backup-storage-0",
					MountPath: "/backups",
				},
			},
		},
		"duplicate volume name": {
			extraPVCs: []ExtraPVC{
				{
					Name:      "extra-data",
					ClaimName: "extra-storage-0",
					MountPath: "/var/lib/mysql-extra",
				},
				{
					Name:      "extra-data",
					ClaimName: "extra-storage-1",
					MountPath: "/var/lib/mysql-extra2",
				},
			},
			errMsg: "extraPVC: duplicate volume name extra-data",
		},
		"duplicate mount path": {
			extraPVCs: []ExtraPVC{
				{
					Name:      "extra-data",
					ClaimName: "extra-storage-0",
					MountPath: "/var/lib/mysql-extra",
				},
				{
					Name:      "backup-volume",
					ClaimName: "backup-storage-0",
					MountPath: "/var/lib/mysql-extra",
				},
			},
			errMsg: "extraPVC backup-volume: duplicate mount path /var/lib/mysql-extra",
		},
		"duplicate claim name": {
			extraPVCs: []ExtraPVC{
				{
					Name:      "extra-data",
					ClaimName: "extra-storage-0",
					MountPath: "/var/lib/mysql-extra",
				},
				{
					Name:      "backup-volume",
					ClaimName: "extra-storage-0",
					MountPath: "/backups",
				},
			},
			errMsg: "extraPVC backup-volume: duplicate claim name extra-storage-0",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			err := validateExtraPVCs(tc.extraPVCs)
			if tc.errMsg != "" {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), tc.errMsg)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestExecuteConfigurationTemplate(t *testing.T) {
	memoryLimit := resource.MustParse("1Gi")

	tests := map[string]struct {
		pod         PodSpec
		expected    string
		expectError string
	}{
		"simple variable substitution": {
			pod: PodSpec{
				Configuration: "[mysqld]\ninnodb_buffer_pool_size={{containerMemoryLimit}}",
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceMemory: memoryLimit,
					},
				},
			},
			expected: "[mysqld]\ninnodb_buffer_pool_size=1073741824",
		},
		"arithmetic expression": {
			pod: PodSpec{
				Configuration: "[mysqld]\ninnodb_buffer_pool_size={{containerMemoryLimit * 3 / 4}}",
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceMemory: memoryLimit,
					},
				},
			},
			expected: "[mysqld]\ninnodb_buffer_pool_size=805306368",
		},
		"no template markers": {
			pod: PodSpec{
				Configuration: "[mysqld]\nmax_connections=200",
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceMemory: memoryLimit,
					},
				},
			},
			expected: "[mysqld]\nmax_connections=200",
		},
		"template without memory limit": {
			pod: PodSpec{
				Configuration: "[mysqld]\ninnodb_buffer_pool_size={{containerMemoryLimit}}",
				Resources:     corev1.ResourceRequirements{},
			},
			expectError: "resources.limits[memory] should be specified for template usage in configuration",
		},
		"no template and no memory limit": {
			pod: PodSpec{
				Configuration: "[mysqld]\nmax_connections=200",
				Resources:     corev1.ResourceRequirements{},
			},
			expected: "[mysqld]\nmax_connections=200",
		},
		"ssi tag is blocked": {
			pod: PodSpec{
				Configuration: `{% ssi "/var/run/secrets/kubernetes.io/serviceaccount/token" %}`,
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceMemory: memoryLimit,
					},
				},
			},
			expectError: "tag is banned for this template set",
		},
		"include tag is blocked": {
			pod: PodSpec{
				Configuration: `{% include "evil.html" %}`,
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceMemory: memoryLimit,
					},
				},
			},
			expectError: "tag is banned for this template set",
		},
		"import tag is blocked": {
			pod: PodSpec{
				Configuration: `{% import "macros.html" %}`,
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceMemory: memoryLimit,
					},
				},
			},
			expectError: "tag is banned for this template set",
		},
		"extends tag is blocked": {
			pod: PodSpec{
				Configuration: `{% extends "base.html" %}`,
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceMemory: memoryLimit,
					},
				},
			},
			expectError: "tag is banned for this template set",
		},
		"invalid template syntax": {
			pod: PodSpec{
				Configuration: `{{invalid tag}`,
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceMemory: memoryLimit,
					},
				},
			},
			expectError: "parse template",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			err := tc.pod.executeConfigurationTemplate()
			if tc.expectError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.expectError)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tc.expected, tc.pod.Configuration)
			}
		})
	}
}

func TestBackupContainerOptionsValidateDefaultsFile(t *testing.T) {
	opts := func(args ...string) *BackupContainerOptions {
		return &BackupContainerOptions{Args: BackupContainerArgs{Xtrabackup: args}}
	}

	tests := map[string]struct {
		options *BackupContainerOptions
		wantErr string
	}{
		"no container options": {},
		"no options file": {
			options: opts("--parallel=2"),
		},
		"defaults file first": {
			options: opts("--defaults-file=/tmp/my.cnf", "--parallel=2"),
		},
		"defaults file after other arguments": {
			options: opts("--parallel=2", "--defaults-file=/tmp/my.cnf"),
		},
		"repeated defaults file": {
			options: opts("--defaults-file=/tmp/my.cnf", "--defaults-file=/tmp/another.cnf"),
		},
		"whitespace around defaults file": {
			options: opts(" --defaults-file=/tmp/my.cnf "),
		},
		"relative path": {
			options: opts("--defaults-file=my.cnf"),
			wantErr: "must be absolute",
		},
		"relative path with leading whitespace": {
			options: opts(" --defaults-file=./my.cnf"),
			wantErr: "must be absolute",
		},
		"empty path": {
			options: opts("--defaults-file="),
			wantErr: "--defaults-file must use --defaults-file=<path> syntax",
		},
		"blank path": {
			options: opts("--defaults-file= "),
			wantErr: "--defaults-file must use --defaults-file=<path> syntax",
		},
		"path in a separate argument": {
			options: opts("--defaults-file", "my.cnf"),
			wantErr: "--defaults-file must use --defaults-file=<path> syntax",
		},
		"path after a space": {
			options: opts("--parallel=2", "--defaults-file my.cnf"),
			wantErr: "--defaults-file must use --defaults-file=<path> syntax",
		},
		"path with whitespace": {
			options: opts("--defaults-file=my file.cnf"),
			wantErr: "--defaults-file must use --defaults-file=<path> syntax",
		},
		"defaults extra file": {
			options: opts("--defaults-extra-file=other.cnf"),
			wantErr: "--defaults-extra-file is not supported",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			err := tt.options.ValidateDefaultsFile()
			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			assert.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestAuditLogManaged(t *testing.T) {
	crWith := func(crVersion string, pxc *PXCSpec) *PerconaXtraDBCluster {
		return &PerconaXtraDBCluster{Spec: PerconaXtraDBClusterSpec{CRVersion: crVersion, PXC: pxc}}
	}
	pxcAudit := func(enabled bool) *PXCSpec {
		return &PXCSpec{AuditLog: &AuditLogSpec{Enabled: enabled}}
	}

	tests := []struct {
		name string
		cr   *PerconaXtraDBCluster
		want bool
	}{
		{"disabled", crWith("1.21.0", pxcAudit(false)), false},
		{"enabled", crWith("1.21.0", pxcAudit(true)), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.cr.AuditLogManaged())
		})
	}
}

func TestBackupStorageS3SpecBucketURLWithPrefix(t *testing.T) {
	tests := map[string]struct {
		spec     BackupStorageS3Spec
		expected string
	}{
		"no prefix":                         {spec: BackupStorageS3Spec{Bucket: "my-bucket"}, expected: "my-bucket"},
		"bucket path without prefix":        {spec: BackupStorageS3Spec{Bucket: "my-bucket/data/"}, expected: "my-bucket/data/"},
		"prefix":                            {spec: BackupStorageS3Spec{Bucket: "my-bucket", Prefix: "p3"}, expected: "my-bucket/p3"},
		"prefix with trailing slash":        {spec: BackupStorageS3Spec{Bucket: "my-bucket", Prefix: "p3/"}, expected: "my-bucket/p3"},
		"bucket path and prefix":            {spec: BackupStorageS3Spec{Bucket: "my-bucket/data", Prefix: "p3"}, expected: "my-bucket/data/p3"},
		"prefix with leading slash is kept": {spec: BackupStorageS3Spec{Bucket: "my-bucket/", Prefix: "/p3/"}, expected: "my-bucket//p3"},
		"bucket path with trailing slash and prefix with leading slash": {
			spec:     BackupStorageS3Spec{Bucket: "my-bucket/data/", Prefix: "/p3"},
			expected: "my-bucket/data/p3",
		},
		"prefix of only a slash": {spec: BackupStorageS3Spec{Bucket: "my-bucket", Prefix: "/"}, expected: "my-bucket"},
		"endpoint path with force path style": {
			spec:     BackupStorageS3Spec{Bucket: "ignored", Prefix: "p3", EndpointURL: "https://s3.example.com/my-bucket/data", ForcePathStyle: true},
			expected: "my-bucket/data/p3",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := tt.spec.BucketURLWithPrefix()
			require.NoError(t, err)
			assert.Equal(t, tt.expected, got)
		})
	}
}
