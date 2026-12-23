// +kubebuilder:validation:Optional

package v1

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path"
	"strings"
	"unicode"

	cmapi "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	cmmeta "github.com/cert-manager/cert-manager/pkg/apis/meta/v1"
	"github.com/flosch/pongo2/v6"
	"github.com/go-ini/ini"
	"github.com/go-logr/logr"
	v "github.com/hashicorp/go-version"
	"github.com/pkg/errors"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/users"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxctls"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/util"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/version"
)

// PerconaXtraDBClusterSpec defines the desired state of PerconaXtraDBCluster
type PerconaXtraDBClusterSpec struct {
	Platform                  version.Platform                     `json:"platform,omitempty"`
	CRVersion                 string                               `json:"crVersion,omitempty"`
	Pause                     bool                                 `json:"pause,omitempty"`
	SecretsName               string                               `json:"secretsName,omitempty"`
	PasswordGenerationOptions *PasswordGenerationOptions           `json:"passwordGenerationOptions,omitempty"`
	VaultSecretName           string                               `json:"vaultSecretName,omitempty"`
	SSLSecretName             string                               `json:"sslSecretName,omitempty"`
	SSLInternalSecretName     string                               `json:"sslInternalSecretName,omitempty"`
	LogCollectorSecretName    string                               `json:"logCollectorSecretName,omitempty"`
	TLS                       *TLSSpec                             `json:"tls,omitempty"`
	PXC                       *PXCSpec                             `json:"pxc,omitempty"`
	ProxySQL                  *ProxySQLSpec                        `json:"proxysql,omitempty"`
	HAProxy                   *HAProxySpec                         `json:"haproxy,omitempty"`
	PMM                       *PMMSpec                             `json:"pmm,omitempty"`
	LogCollector              *LogCollectorSpec                    `json:"logcollector,omitempty"`
	Backup                    *BackupSpec                          `json:"backup,omitempty"`
	UpdateStrategy            appsv1.StatefulSetUpdateStrategyType `json:"updateStrategy,omitempty"`
	UpgradeOptions            UpgradeOptions                       `json:"upgradeOptions,omitempty"`
	AllowUnsafeConfig         bool                                 `json:"allowUnsafeConfigurations,omitempty"`
	Unsafe                    UnsafeFlags                          `json:"unsafeFlags,omitempty"`
	// Deprecated: use `.spec.storageScaling.enableVolumeScaling` instead.
	// This field will be removed in v1.23.0.
	VolumeExpansionEnabled bool                `json:"enableVolumeExpansion,omitempty"`
	StorageScaling         *StorageScalingSpec `json:"storageScaling,omitempty"`

	// Deprecated, should be removed in the future. Use InitContainer.Image instead
	InitImage string `json:"initImage,omitempty"`

	InitContainer             InitContainerSpec `json:"initContainer,omitempty"`
	EnableCRValidationWebhook *bool             `json:"enableCRValidationWebhook,omitempty"`
	IgnoreAnnotations         []string          `json:"ignoreAnnotations,omitempty"`
	IgnoreLabels              []string          `json:"ignoreLabels,omitempty"`

	Users []User `json:"users,omitempty"`
}

func (spec *PerconaXtraDBClusterSpec) StorageAutoscaling() *AutoscalingSpec {
	if spec.StorageScaling == nil {
		return nil
	}
	return spec.StorageScaling.Autoscaling
}

// IsVolumeExpansionEnabled returns whether volume expansion is enabled.
func (spec *PerconaXtraDBClusterSpec) IsVolumeExpansionEnabled() bool {
	if spec.StorageScaling != nil {
		return spec.StorageScaling.EnableVolumeScaling
	}
	return spec.VolumeExpansionEnabled
}

// validateStorageAutoscaling validates the storage autoscaling configuration
func (cr *PerconaXtraDBCluster) validateStorageAutoscaling() error {
	spec := cr.Spec.StorageAutoscaling()
	if spec == nil || !spec.Enabled {
		return nil
	}

	if !spec.MaxSize.IsZero() {
		minSize := resource.MustParse("1Gi")
		if spec.MaxSize.Cmp(minSize) < 0 {
			return errors.Errorf("maxSize must be at least 1Gi")
		}
	}

	return nil
}

// setStorageAutoscalingDefaults sets default values for storage autoscaling configuration
func (cr *PerconaXtraDBCluster) setStorageAutoscalingDefaults() {
	spec := cr.Spec.StorageAutoscaling()
	if spec == nil {
		return
	}

	if spec.TriggerThresholdPercent == 0 {
		spec.TriggerThresholdPercent = 80
	}

	if spec.GrowthStep.IsZero() {
		spec.GrowthStep = resource.MustParse("2Gi")
	}
}

// StorageScalingSpec defines the configuration for storage scaling behavior
// +kubebuilder:validation:XValidation:rule="!has(self.autoscaling) || !has(self.autoscaling.enabled) || !self.autoscaling.enabled || self.enableVolumeScaling",message="autoscaling cannot be enabled when enableVolumeScaling is disabled"
type StorageScalingSpec struct {
	// EnableVolumeScaling allows volume expansion/resizing operations
	// When disabled, PVC sizes will not be modified even if storage changes in the spec
	EnableVolumeScaling bool `json:"enableVolumeScaling,omitempty"`

	// Autoscaling configures automatic storage expansion based on disk usage
	Autoscaling *AutoscalingSpec `json:"autoscaling,omitempty"`

	VolumeExternalAutoscaling bool `json:"enableExternalAutoscaling,omitempty"`
}

// AutoscalingSpec defines the configuration for automatic storage expansion
type AutoscalingSpec struct {
	// Enabled enables storage autoscaling for all replica sets
	Enabled bool `json:"enabled,omitempty"`

	// TriggerThresholdPercent is the percentage of disk usage that triggers automatic storage expansion
	// +kubebuilder:validation:Minimum=50
	// +kubebuilder:validation:Maximum=95
	// +kubebuilder:default=80
	TriggerThresholdPercent int `json:"triggerThresholdPercent,omitempty"`

	// GrowthStep is the amount to add to storage when the threshold is exceeded (e.g., "2Gi")
	// +kubebuilder:default="2Gi"
	GrowthStep resource.Quantity `json:"growthStep,omitempty"`

	// MaxSize is the maximum size for PVCs (e.g., "100Gi")
	// If set, autoscaling will not increase storage beyond this limit
	MaxSize resource.Quantity `json:"maxSize,omitempty"`
}

// StorageAutoscalingStatus tracks the autoscaling state for a specific PVC
type StorageAutoscalingStatus struct {
	CurrentSize    string      `json:"currentSize,omitempty"`
	LastResizeTime metav1.Time `json:"lastResizeTime,omitempty"`
	ResizeCount    int32       `json:"resizeCount,omitempty"`
	LastError      string      `json:"lastError,omitempty"`
}

// +kubebuilder:validation:XValidation:rule="self.maxLength >= self.minLength"
type PasswordGenerationOptions struct {
	// Special symbols to include in password generation
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:default="!#$%&()*+,-.<=>?@[]^_{}~"
	Symbols string `json:"symbols"`
	// Max password length
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Maximum=32
	// +kubebuilder:validation:Minimum=8
	// +kubebuilder:default=20
	MaxLength int `json:"maxLength"`
	// Min password length
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Maximum=32
	// +kubebuilder:validation:Minimum=8
	// +kubebuilder:default=16
	MinLength int `json:"minLength"`
}

func (cr *PerconaXtraDBCluster) setPasswordGenerationOptionsDefaults() {
	if cr.Spec.PasswordGenerationOptions == nil {
		cr.Spec.PasswordGenerationOptions = &PasswordGenerationOptions{
			Symbols:   "!#$%&()*+,-.<=>?@[]^_{}~",
			MaxLength: 20,
			MinLength: 16,
		}
	}
}

type SecretKeySelector struct {
	Name string `json:"name"`
	Key  string `json:"key,omitempty"`
}

type User struct {
	Name              string             `json:"name"`
	PasswordSecretRef *SecretKeySelector `json:"passwordSecretRef"`
	DBs               []string           `json:"dbs,omitempty"`
	Hosts             []string           `json:"hosts,omitempty"`
	Grants            []string           `json:"grants,omitempty"`
	WithGrantOption   bool               `json:"withGrantOption,omitempty"`
}

type UnsafeFlags struct {
	TLS               bool `json:"tls,omitempty"`
	PXCSize           bool `json:"pxcSize,omitempty"`
	ProxySize         bool `json:"proxySize,omitempty"`
	BackupIfUnhealthy bool `json:"backupIfUnhealthy,omitempty"`
}

type InitContainerSpec struct {
	Image                    string                       `json:"image,omitempty"`
	Resources                *corev1.ResourceRequirements `json:"resources,omitempty"`
	ContainerSecurityContext *corev1.SecurityContext      `json:"containerSecurityContext,omitempty"`
}

// +kubebuilder:validation:XValidation:rule="!(self.?autoConfig.?enabled.orValue(false)) || (has(self.resources) && ((has(self.resources.limits) && 'cpu' in self.resources.limits) || (has(self.resources.requests) && 'cpu' in self.resources.requests)) && ((has(self.resources.limits) && 'memory' in self.resources.limits) || (has(self.resources.requests) && 'memory' in self.resources.requests)))",message="pxc.resources must set cpu and memory (via limits or requests) when pxc.autoConfig.enabled is true"
// +kubebuilder:validation:XValidation:rule="!(self.?autoConfig.?enabled.orValue(false)) || sign(quantity(string(has(self.resources.limits) && 'cpu' in self.resources.limits ? self.resources.limits['cpu'] : self.resources.requests['cpu']))) == 1",message="pxc.resources cpu must be greater than 0 when pxc.autoConfig.enabled is true"
// +kubebuilder:validation:XValidation:rule="!(self.?autoConfig.?enabled.orValue(false)) || quantity(string(has(self.resources.limits) && 'memory' in self.resources.limits ? self.resources.limits['memory'] : self.resources.requests['memory'])).compareTo(quantity('12Mi')) >= 0",message="pxc.resources memory must be at least 12Mi when pxc.autoConfig.enabled is true"
// +kubebuilder:validation:XValidation:rule="!(self.?autoConfig.?enabled.orValue(false)) || (has(self.autoConfig.version) && size(self.autoConfig.version) > 0)",message="pxc.autoConfig.version is required when pxc.autoConfig.enabled is true"
type PXCSpec struct {
	AutoRecovery        *bool                `json:"autoRecovery,omitempty"`
	AutoConfig          AutoConfigSpec       `json:"autoConfig,omitempty"`
	ReplicationChannels []ReplicationChannel `json:"replicationChannels,omitempty"`
	Expose              ServiceExpose        `json:"expose,omitempty"`
	// +kubebuilder:validation:Minimum=1
	SSTRetryCount *int32 `json:"sstRetryCount,omitempty"`

	// +kubebuilder:validation:Enum={jemalloc,tcmalloc}
	MySQLAllocator string `json:"mysqlAllocator,omitempty"`

	AuditLog *AuditLogSpec `json:"auditLog,omitempty"`

	*PodSpec `json:",inline"`
}

type AuditLogSpec struct {
	Enabled bool `json:"enabled,omitempty"`
	// +kubebuilder:validation:MaxLength=16384
	Filter string `json:"filter,omitempty"`
	// +listType=map
	// +listMapKey=user
	UserFilters []AuditLogUserFilter `json:"userFilters,omitempty"`
}

type AuditLogUserFilter struct {
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Pattern=`^[^@*|%]{1,32}@[^@*|]{1,255}$`
	User string `json:"user"`
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=16384
	Filter string `json:"filter"`
}

type AutoConfigLoadType string

const (
	AutoConfigLoadTypeMostlyReads      AutoConfigLoadType = "mostlyReads"
	AutoConfigLoadTypeSomeWrites       AutoConfigLoadType = "someWrites"
	AutoConfigLoadTypeEqualReadsWrites AutoConfigLoadType = "equalReadsWrites"
	AutoConfigLoadTypeHeavyWrites      AutoConfigLoadType = "heavyWrites"
)

type AutoConfigSpec struct {
	Enabled *bool `json:"enabled,omitempty"`
	// LoadType is the workload profile the configuration is calculated for.
	// It is one of mostlyReads, someWrites, equalReadsWrites or heavyWrites and defaults to someWrites.
	// +kubebuilder:validation:Enum=mostlyReads;someWrites;equalReadsWrites;heavyWrites
	// +kubebuilder:default=someWrites
	LoadType AutoConfigLoadType `json:"loadType,omitempty"`
	// Version is the MySQL version the configuration is calculated for. It does
	// not change which server is deployed. It must be MAJOR.MINOR.PATCH and is
	// required when autoConfig is enabled.
	// +kubebuilder:validation:Pattern=`^\d+\.\d+\.\d+$`
	Version string `json:"version,omitempty"`
}

func (s AutoConfigSpec) IsEnabled() bool {
	return s.Enabled != nil && *s.Enabled
}

// ServiceExpose defines the configuration options for exposing a k8s Service.
// +kubebuilder:validation:XValidation:rule="!(has(self.loadBalancerClass)) || self.type == 'LoadBalancer'",message="'loadBalancerClass' can only be set when service type is 'LoadBalancer'"
type ServiceExpose struct {
	// Deprecated: for ExposePrimary you don't need to specify this flag.
	Enabled bool               `json:"enabled,omitempty"`
	Type    corev1.ServiceType `json:"type,omitempty"`
	// LoadBalancerClass enables to use a load balancer implementation other than the cloud provider default.
	// This field can only be set when the Service type is 'LoadBalancer', and only when creating or updating
	// a Service to type 'LoadBalancer'. Once set, it can not be changed.
	LoadBalancerClass        *string  `json:"loadBalancerClass,omitempty"`
	LoadBalancerSourceRanges []string `json:"loadBalancerSourceRanges,omitempty"`
	// Deprecated: in Kubernetes v1.24+ and should be removed in 1.21.0 operator version
	LoadBalancerIP        string                              `json:"loadBalancerIP,omitempty"`
	Annotations           map[string]string                   `json:"annotations,omitempty"`
	Labels                map[string]string                   `json:"labels,omitempty"`
	ExternalTrafficPolicy corev1.ServiceExternalTrafficPolicy `json:"externalTrafficPolicy,omitempty"`
	InternalTrafficPolicy corev1.ServiceInternalTrafficPolicy `json:"internalTrafficPolicy,omitempty"`
}

// GetLoadBalancerClass returns the configured LoadBalancer class.
func (s *ServiceExpose) GetLoadBalancerClass() (*string, error) {
	if s.Type != corev1.ServiceTypeLoadBalancer {
		return nil, fmt.Errorf("expose type %s is not LoadBalancer", s.Type)
	}
	if s.LoadBalancerClass != nil && *s.LoadBalancerClass == "" {
		return nil, errors.New("load balancer class not provided or is empty")
	}
	return s.LoadBalancerClass, nil
}

type ReplicationChannel struct {
	Name        string                    `json:"name,omitempty"`
	IsSource    bool                      `json:"isSource,omitempty"`
	SourcesList []ReplicationSource       `json:"sourcesList,omitempty"`
	Config      *ReplicationChannelConfig `json:"configuration,omitempty"`
}

type ReplicationChannelConfig struct {
	SourceRetryCount   uint   `json:"sourceRetryCount,omitempty"`
	SourceConnectRetry uint   `json:"sourceConnectRetry,omitempty"`
	SSL                bool   `json:"ssl,omitempty"`
	SSLSkipVerify      bool   `json:"sslSkipVerify,omitempty"`
	CA                 string `json:"ca,omitempty"`
}

type ReplicationSource struct {
	Host   string `json:"host,omitempty"`
	Port   int    `json:"port,omitempty"`
	Weight int    `json:"weight,omitempty"`
}

type TLSSpec struct {
	Enabled    *bool                   `json:"enabled,omitempty"`
	SANs       []string                `json:"SANs,omitempty"`
	IssuerConf *cmmeta.IssuerReference `json:"issuerConf,omitempty"`
	Duration   *metav1.Duration        `json:"certValidityDuration,omitempty"`
	CADuration *metav1.Duration        `json:"caValidityDuration,omitempty"`
}

const (
	UpgradeStrategyDisabled       = "disabled"
	UpgradeStrategyNever          = "never"
	DefaultVersionServiceEndpoint = "https://check.percona.com"
)

func GetDefaultVersionServiceEndpoint() string {
	if endpoint := os.Getenv("PERCONA_VS_FALLBACK_URI"); len(endpoint) > 0 {
		return endpoint
	}

	return DefaultVersionServiceEndpoint
}

type UpgradeOptions struct {
	VersionServiceEndpoint string `json:"versionServiceEndpoint,omitempty"`
	Apply                  string `json:"apply,omitempty"`
	Schedule               string `json:"schedule,omitempty"`
}

const (
	SmartUpdateStatefulSetStrategyType appsv1.StatefulSetUpdateStrategyType = "SmartUpdate"
)

type BackupSpec struct {
	AllowParallel            *bool                         `json:"allowParallel,omitempty"`
	Image                    string                        `json:"image,omitempty"`
	ImagePullSecrets         []corev1.LocalObjectReference `json:"imagePullSecrets,omitempty"`
	ImagePullPolicy          corev1.PullPolicy             `json:"imagePullPolicy,omitempty"`
	Schedule                 []PXCScheduledBackupSchedule  `json:"schedule,omitempty"`
	Storages                 map[string]*BackupStorageSpec `json:"storages,omitempty"`
	ServiceAccountName       string                        `json:"serviceAccountName,omitempty"`
	Annotations              map[string]string             `json:"annotations,omitempty"`
	PITR                     PITRSpec                      `json:"pitr,omitempty"`
	BackoffLimit             *int32                        `json:"backoffLimit,omitempty"`
	ActiveDeadlineSeconds    *int64                        `json:"activeDeadlineSeconds,omitempty"`
	StartingDeadlineSeconds  *int64                        `json:"startingDeadlineSeconds,omitempty"`
	SuspendedDeadlineSeconds *int64                        `json:"suspendedDeadlineSeconds,omitempty"`
	TTLSecondsAfterFinished  *int32                        `json:"ttlSecondsAfterFinished,omitempty"`
	// RunningDeadlineSeconds is the number of seconds to wait for the backup to transition to the 'Running' state.
	// Once this threshold is reached, the backup will be marked as failed. Default is 300 seconds (20m).
	// +kubebuilder:default:=1200
	RunningDeadlineSeconds *int64 `json:"runningDeadlineSeconds,omitempty"`
}

func (b *BackupSpec) GetAllowParallel() bool {
	if b.AllowParallel == nil {
		return true
	}
	return *b.AllowParallel
}

type PITRSpec struct {
	Enabled            bool                        `json:"enabled"`
	StorageName        string                      `json:"storageName"`
	Resources          corev1.ResourceRequirements `json:"resources,omitempty"`
	TimeBetweenUploads float64                     `json:"timeBetweenUploads,omitempty"`
	TimeoutSeconds     float64                     `json:"timeoutSeconds,omitempty"`
}

type PXCScheduledBackupSchedule struct {
	// +kubebuilder:validation:Required
	Name string `json:"name,omitempty"`
	// +kubebuilder:validation:Required
	Schedule string `json:"schedule,omitempty"`
	// Deprecated: Use Retention instead. This field will be removed after version 1.21.
	Keep int `json:"keep,omitempty"`
	// +optional
	Retention *PXCScheduledBackupRetention `json:"retention,omitempty"`
	// +kubebuilder:validation:Required
	StorageName string `json:"storageName,omitempty"`
	// Type selects what the backups produced by this schedule copy: "full"
	// copies the whole dataset, "incremental" copies only the pages changed
	// since the previous backup in the chain.
	// Must be one of "full" or "incremental". Defaults to "full".
	// +kubebuilder:validation:Enum=full;incremental
	// +kubebuilder:default:=full
	Type PXCBackupType `json:"type,omitempty"`
}

func (cr *PerconaXtraDBCluster) setScheduledBackupTypeDefaults() {
	if cr.Spec.Backup == nil || cr.CompareVersionWith("1.21.0") < 0 {
		return
	}

	for i := range cr.Spec.Backup.Schedule {
		if cr.Spec.Backup.Schedule[i].Type == "" {
			cr.Spec.Backup.Schedule[i].Type = BackupTypeFull
		}
	}
}

type PXCScheduledBackupRetentionType string

const (
	pxcScheduledBackupRetentionCount PXCScheduledBackupRetentionType = "count"
)

// PXCScheduledBackupRetention defines how backups are retained.
type PXCScheduledBackupRetention struct {
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Enum=count
	Type PXCScheduledBackupRetentionType `json:"type,omitempty"`

	// +kubebuilder:validation:Minimum=0
	Count int `json:"count,omitempty"`

	// When set to true (the default), backups will be deleted from storage.
	// +kubebuilder:validation:Required
	// +kubebuilder:default=true
	DeleteFromStorage bool `json:"deleteFromStorage"`
}

// GetRetention resolves the retention configuration of the PXCScheduledBackupSchedule spec.
func (s PXCScheduledBackupSchedule) GetRetention() PXCScheduledBackupRetention {
	if s.Retention != nil {
		return *s.Retention
	}
	return PXCScheduledBackupRetention{
		Type:  pxcScheduledBackupRetentionCount,
		Count: s.Keep,
		// with the legacy configuration, we always deleted old backups through the finalizers
		DeleteFromStorage: true,
	}
}

// IsValidCountRetention checks if the retention is of type count and the count has a non-zero value.
func (s PXCScheduledBackupRetention) IsValidCountRetention() bool {
	return s.Type == pxcScheduledBackupRetentionCount && s.Count > 0
}

type AppState string

const (
	AppStateInit     AppState = "initializing"
	AppStatePaused   AppState = "paused"
	AppStateStopping AppState = "stopping"
	AppStateReady    AppState = "ready"
	AppStateError    AppState = "error"
)

// PerconaXtraDBClusterStatus defines the observed state of PerconaXtraDBCluster
type PerconaXtraDBClusterStatus struct {
	PXC                AppStatus                           `json:"pxc,omitempty"`
	PXCReplication     *ReplicationStatus                  `json:"pxcReplication,omitempty"`
	ProxySQL           AppStatus                           `json:"proxysql,omitempty"`
	HAProxy            AppStatus                           `json:"haproxy,omitempty"`
	Backup             ComponentStatus                     `json:"backup,omitempty"`
	PMM                ComponentStatus                     `json:"pmm,omitempty"`
	LogCollector       ComponentStatus                     `json:"logcollector,omitempty"`
	Recovery           *RecoveryStatus                     `json:"recovery,omitempty"`
	Host               string                              `json:"host,omitempty"`
	Messages           []string                            `json:"message,omitempty"`
	Status             AppState                            `json:"state,omitempty"`
	Conditions         []ClusterCondition                  `json:"conditions,omitempty"`
	ObservedGeneration int64                               `json:"observedGeneration,omitempty"`
	Size               int32                               `json:"size"`
	Ready              int32                               `json:"ready"`
	StorageAutoscaling map[string]StorageAutoscalingStatus `json:"storageAutoscaling,omitempty"`
	AuditLog           *AuditLogStatus                     `json:"auditLog,omitempty"`
}

type AuditLogState string

const (
	AuditLogStateDisabled  AuditLogState = "disabled"
	AuditLogStateEnabling  AuditLogState = "enabling"
	AuditLogStateEnabled   AuditLogState = "enabled"
	AuditLogStateDisabling AuditLogState = "disabling"
	AuditLogStateError     AuditLogState = "error"
)

type AuditLogStatus struct {
	State   AuditLogState `json:"state,omitempty"`
	Ready   int32         `json:"ready"`
	Size    int32         `json:"size"`
	Message string        `json:"message,omitempty"`
}

// TODO: add replication status(error,active and etc)
type ReplicationStatus struct {
	Channels []ReplicationChannelStatus `json:"replicationChannels,omitempty"`
}

type ReplicationChannelStatus struct {
	Name                     string `json:"name,omitempty"`
	ReplicationChannelConfig `json:",inline"`
}

type ConditionStatus string

const (
	ConditionTrue ConditionStatus = "True"
)

type ClusterCondition struct {
	Status             ConditionStatus `json:"status,omitempty"`
	Type               AppState        `json:"type,omitempty"`
	LastTransitionTime metav1.Time     `json:"lastTransitionTime,omitempty"`
	Reason             string          `json:"reason,omitempty"`
	Message            string          `json:"message,omitempty"`
}

type ComponentStatus struct {
	Status            AppState `json:"status,omitempty"`
	Message           string   `json:"message,omitempty"`
	Version           string   `json:"version,omitempty"`
	Image             string   `json:"image,omitempty"`
	LabelSelectorPath string   `json:"labelSelectorPath,omitempty"`
}

type AppStatus struct {
	ComponentStatus `json:",inline"`

	Size  int32 `json:"size,omitempty"`
	Ready int32 `json:"ready,omitempty"`
}

// RecoveryStatus records the outcome of the most recent full-cluster-crash
// recovery. It is consulted on subsequent crashes to decide whether automatic
// recovery is safe: a UUID change or seqno regression indicates the operator
// would be bootstrapping from a node with stale or unrelated data, so manual
// intervention is required.
type RecoveryStatus struct {
	// ClusterUUID is the Galera cluster UUID reported by the pod the operator
	// recovered from. The all-zeros UUID means the pod's grastate.dat had no
	// recoverable UUID (uninitialized or reset). An empty value means the log
	// line did not include a UUID (PXC entrypoint <1.20.0).
	ClusterUUID string `json:"clusterUUID,omitempty"`
	// LastRecoveryTime is when the operator triggered the most recent
	// full-cluster-crash recovery.
	LastRecoveryTime metav1.Time `json:"lastRecoveryTime,omitempty"`
	// LastRecoveryPod is the pod the operator picked to bootstrap from
	// (the one with the highest reported seqno).
	LastRecoveryPod string `json:"lastRecoveryPod,omitempty"`
	// LastRecoverySeqNo is the wsrep sequence number of the pod that was
	// used to bootstrap. A subsequent recovery with a lower seqno is refused
	// automatically, since proceeding would discard committed transactions.
	LastRecoverySeqNo int64 `json:"lastRecoverySeqNo,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// PerconaXtraDBCluster is the Schema for the perconaxtradbclusters API
// +k8s:openapi-gen=true
// +kubebuilder:subresource:status
// +kubebuilder:subresource:scale:specpath=.spec.pxc.size,statuspath=.status.pxc.size,selectorpath=.status.pxc.labelSelectorPath
// +kubebuilder:pruning:PreserveUnknownFields
// +kubebuilder:resource:shortName="pxc";"pxcs"
// +kubebuilder:printcolumn:name="Endpoint",type="string",JSONPath=".status.host"
// +kubebuilder:printcolumn:name="Status",type="string",JSONPath=".status.state"
// +kubebuilder:printcolumn:name="PXC",type="string",JSONPath=".status.pxc.ready",description="Ready pxc nodes"
// +kubebuilder:printcolumn:name="proxysql",type="string",JSONPath=".status.proxysql.ready",description="Ready proxysql nodes"
// +kubebuilder:printcolumn:name="haproxy",type="string",JSONPath=".status.haproxy.ready",description="Ready haproxy nodes"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
type PerconaXtraDBCluster struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   PerconaXtraDBClusterSpec   `json:"spec,omitempty"`
	Status PerconaXtraDBClusterStatus `json:"status,omitempty"`
}

func (cr *PerconaXtraDBCluster) Validate() error {
	if len(cr.Name) > clusterNameMaxLen {
		return errors.Errorf("cluster name (%s) too long, must be no more than %d characters", cr.Name, clusterNameMaxLen)
	}

	err := cr.validateVersion()
	if err != nil {
		return errors.Wrap(err, "invalid cr version")
	}

	c := cr.Spec

	if c.PXC == nil {
		return errors.Errorf("spec.pxc section is not specified. Please check %s cluster settings", cr.Name)
	}
	if c.PXC.AutoRecovery == nil {
		boolVar := true
		c.PXC.AutoRecovery = &boolVar
	}

	if c.PXC.Image == "" {
		return errors.New("pxc.Image can't be empty")
	}
	if c.PXC.SSTRetryCount != nil && *c.PXC.SSTRetryCount < 1 {
		return errors.New("pxc.sstRetryCount should be greater than or equal to 1")
	}

	if len(c.PXC.ReplicationChannels) > 0 {
		// since we do not allow multimaster
		// isSource field should be equal everywhere
		isSrc := c.PXC.ReplicationChannels[0].IsSource
		for _, channel := range c.PXC.ReplicationChannels {
			// this restrictions coming from mysql itself
			if len(channel.Name) > 64 || channel.Name == "" || channel.Name == "group_replication_applier" || channel.Name == "group_replication_recovery" {
				return errors.Errorf("invalid replication channel name %s, please see channel naming conventions", channel.Name)
			}

			if isSrc != channel.IsSource {
				return errors.New("you can specify only one type of replication please specify equal values for isSource field")
			}

			if channel.IsSource {
				continue
			}

			if len(channel.SourcesList) == 0 {
				return errors.Errorf("sources list for replication channel %s should be empty, because it's replica", channel.Name)
			}

			if channel.Config != nil {
				if channel.Config.SSL && channel.Config.CA == "" {
					return errors.Errorf("if you set ssl for channel %s, you have to indicate a path to a CA file to verify the server certificate", channel.Name)
				}
			}
		}
	}

	if c.PMM != nil && c.PMM.Enabled {
		if c.PMM.Image == "" {
			return errors.New("pmm.Image can't be empty")
		}
	}

	if c.PXC.VolumeSpec == nil {
		return errors.New("PXC: volumeSpec should be specified")
	}

	if err := c.PXC.VolumeSpec.validate(); err != nil {
		return errors.Wrap(err, "PXC: validate volume spec")
	}

	if c.HAProxyEnabled() && c.ProxySQLEnabled() {
		return errors.New("can't enable both HAProxy and ProxySQL please only select one of them")
	}

	if c.HAProxyEnabled() {
		if c.HAProxy.Image == "" {
			return errors.New("haproxy.Image can't be empty")
		}
	}

	if c.ProxySQLEnabled() {
		if c.ProxySQL.Image == "" {
			return errors.New("proxysql.Image can't be empty")
		}
		if c.ProxySQL.VolumeSpec == nil {
			return errors.New("ProxySQL: volumeSpec should be specified")
		}

		if err := c.ProxySQL.VolumeSpec.validate(); err != nil {
			return errors.Wrap(err, "ProxySQL: validate volume spec")
		}
	}

	if c.Backup != nil {
		if c.Backup.Image == "" {
			return errors.New("backup.Image can't be empty")
		}
		if cr.Spec.Backup.PITR.Enabled {
			if len(cr.Spec.Backup.PITR.StorageName) == 0 {
				return errors.Errorf("backup.PITR.StorageName can't be empty")
			}
			_, ok := cr.Spec.Backup.Storages[cr.Spec.Backup.PITR.StorageName]
			if !ok {
				return errors.Errorf("pitr storage %s doesn't exist", cr.Spec.Backup.PITR.StorageName)
			}
		}
		for _, sch := range c.Backup.Schedule {
			strg, ok := cr.Spec.Backup.Storages[sch.StorageName]
			if !ok {
				return errors.Errorf("storage %s doesn't exist", sch.StorageName)
			}
			if strg.Type == BackupStorageFilesystem {
				if strg.Volume == nil {
					return errors.Errorf("backup storage %s: volume should be specified", sch.StorageName)
				}

				if err := strg.Volume.validate(); err != nil {
					return errors.Wrap(err, "Backup: validate volume spec")
				}
			}
		}
	}

	if c.UpdateStrategy == SmartUpdateStatefulSetStrategyType &&
		!c.ProxySQLEnabled() &&
		!c.HAProxyEnabled() {
		return errors.Errorf("ProxySQL or HAProxy should be enabled if SmartUpdate set")
	}

	customUsers := make(map[string]int8, len(c.Users))
	for _, user := range c.Users {
		customUsers[user.Name]++
		if customUsers[user.Name] > 1 {
			return errors.Errorf("user %s is duplicated", user.Name)
		}
	}

	if c.PXC != nil && len(c.PXC.ExtraPVCs) > 0 {
		if err := validateExtraPVCs(c.PXC.ExtraPVCs); err != nil {
			return errors.Wrap(err, "PXC: validate extraPVCs")
		}
	}

	return nil
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// PerconaXtraDBClusterList contains a list of PerconaXtraDBCluster
type PerconaXtraDBClusterList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []PerconaXtraDBCluster `json:"items"`
}

func (list *PerconaXtraDBClusterList) HasUnfinishedFinalizers() bool {
	for _, v := range list.Items {
		if v.ObjectMeta.DeletionTimestamp != nil && len(v.Finalizers) != 0 {
			return true
		}
	}

	return false
}

type PodSpec struct {
	Enabled                       bool                          `json:"enabled,omitempty"`
	Size                          int32                         `json:"size,omitempty"`
	Image                         string                        `json:"image,omitempty"`
	Resources                     corev1.ResourceRequirements   `json:"resources,omitempty"`
	SidecarResources              corev1.ResourceRequirements   `json:"sidecarResources,omitempty"`
	VolumeSpec                    *VolumeSpec                   `json:"volumeSpec,omitempty"`
	Affinity                      *PodAffinity                  `json:"affinity,omitempty"`
	NodeSelector                  map[string]string             `json:"nodeSelector,omitempty"`
	Tolerations                   []corev1.Toleration           `json:"tolerations,omitempty"`
	PriorityClassName             string                        `json:"priorityClassName,omitempty"`
	Annotations                   map[string]string             `json:"annotations,omitempty"`
	Labels                        map[string]string             `json:"labels,omitempty"`
	ImagePullSecrets              []corev1.LocalObjectReference `json:"imagePullSecrets,omitempty"`
	Configuration                 string                        `json:"configuration,omitempty"`
	PodDisruptionBudget           *PodDisruptionBudgetSpec      `json:"podDisruptionBudget,omitempty"`
	VaultSecretName               string                        `json:"vaultSecretName,omitempty"`
	SSLSecretName                 string                        `json:"sslSecretName,omitempty"`
	SSLInternalSecretName         string                        `json:"sslInternalSecretName,omitempty"`
	EnvVarsSecretName             string                        `json:"envVarsSecret,omitempty"`
	TerminationGracePeriodSeconds *int64                        `json:"gracePeriod,omitempty"`

	SchedulerName string `json:"schedulerName,omitempty"`
	// Deprecated: Unsupported from version 1.19.0 and will be deleted in 1.22.0. Use ReadinessProbe.initialDelaySeconds instead
	ReadinessInitialDelaySeconds *int32 `json:"readinessDelaySec,omitempty"`
	// Deprecated: Use readinessProbe instead. This field will be removed in 1.24.0.
	ReadinessProbes corev1.Probe `json:"readinessProbes,omitempty"`
	ReadinessProbe  corev1.Probe `json:"readinessProbe,omitempty"`
	// Deprecated: Unsupported from version 1.19.0 and will be deleted in 1.22.0. Use LivenessProbe.initialDelaySeconds instead
	LivenessInitialDelaySeconds *int32 `json:"livenessDelaySec,omitempty"`
	// Deprecated: Use livenessProbe instead. This field will be removed in 1.24.0.
	LivenessProbes            corev1.Probe                      `json:"livenessProbes,omitempty"`
	LivenessProbe             corev1.Probe                      `json:"livenessProbe,omitempty"`
	PodSecurityContext        *corev1.PodSecurityContext        `json:"podSecurityContext,omitempty"`
	ContainerSecurityContext  *corev1.SecurityContext           `json:"containerSecurityContext,omitempty"`
	ServiceAccountName        string                            `json:"serviceAccountName,omitempty"`
	ImagePullPolicy           corev1.PullPolicy                 `json:"imagePullPolicy,omitempty"`
	Sidecars                  []corev1.Container                `json:"sidecars,omitempty"`
	SidecarVolumes            []corev1.Volume                   `json:"sidecarVolumes,omitempty"`
	SidecarPVCs               []corev1.PersistentVolumeClaim    `json:"sidecarPVCs,omitempty"`
	ExtraPVCs                 []ExtraPVC                        `json:"extraPVCs,omitempty"`
	RuntimeClassName          *string                           `json:"runtimeClassName,omitempty"`
	HookScript                string                            `json:"hookScript,omitempty"`
	Lifecycle                 corev1.Lifecycle                  `json:"lifecycle,omitempty"`
	TopologySpreadConstraints []corev1.TopologySpreadConstraint `json:"topologySpreadConstraints,omitempty"`
}

func (spec *PodSpec) HasSidecarInternalSecret(secret *corev1.Secret) bool {
	if spec.Sidecars != nil {
		for _, container := range spec.Sidecars {
			for _, env := range container.Env {
				if env.ValueFrom != nil && env.ValueFrom.SecretKeyRef != nil {
					if env.ValueFrom.SecretKeyRef.Name == secret.Name {
						return true
					}
				}
			}
		}
	}
	if spec.SidecarVolumes != nil {
		for _, volume := range spec.SidecarVolumes {
			if volume.Secret != nil && volume.Secret.SecretName == secret.Name {
				return true
			}
			if volume.Projected != nil {
				for _, source := range volume.Projected.Sources {
					if source.Secret != nil && source.Secret.Name == secret.Name {
						return true
					}
				}
			}
		}
	}
	return false
}

type ProxySQLSpec struct {
	PodSpec `json:",inline"`

	Expose ServiceExpose `json:"expose,omitempty"`

	Scheduler ProxySQLSchedulerSpec `json:"scheduler"`
}

type ProxySQLSchedulerSpec struct {
	Enabled bool `json:"enabled,omitempty"`

	// If checking a backend node (PXC) exceeds this timeout, it won't be processed.
	// +kubebuilder:default=2000
	CheckTimeoutMilliseconds int32 `json:"checkTimeoutMilliseconds,omitempty"`

	// If you want to exclude the writer from read set it to false.
	// When the cluster will lose its last reader, the writer will be elected as Reader, no matter what.
	// +kubebuilder:default=true
	WriterIsAlsoReader bool `json:"writerIsAlsoReader,omitempty"`

	// Number of retries the application should do before restoring a failed node.
	// +kubebuilder:default=1
	SuccessThreshold int32 `json:"successThreshold,omitempty"`

	// Number of retries the application should do to put DOWN a failing node.
	// +kubebuilder:default=3
	FailureThreshold int32 `json:"failureThreshold,omitempty"`

	// The connection timeout (milliseconds) used to test the connection towards the PXC server.
	// +kubebuilder:default=1000
	PingTimeoutMilliseconds int32 `json:"pingTimeoutMilliseconds,omitempty"`

	// How frequently the scheduler must run.
	// +kubebuilder:default=2000
	NodeCheckIntervalMilliseconds int32 `json:"nodeCheckIntervalMilliseconds,omitempty"`

	// Max number of connections from ProxySQL to the backend servers.
	// +kubebuilder:default=1000
	MaxConnections int32 `json:"maxConnections,omitempty"`
}

type HAProxySpec struct {
	PodSpec        `json:",inline"`
	ExposePrimary  ServiceExpose           `json:"exposePrimary,omitempty"`
	ExposeReplicas *ReplicasServiceExpose  `json:"exposeReplicas,omitempty"`
	HealthCheck    *HAProxyHealthCheckSpec `json:"healthCheck,omitempty"`

	// Deprecated: Use ExposeReplica.Enabled instead
	ReplicasServiceEnabled *bool `json:"replicasServiceEnabled,omitempty"`
	// Deprecated: Use ExposeReplicas.LoadBalancerSourceRanges instead
	ReplicasLoadBalancerSourceRanges []string `json:"replicasLoadBalancerSourceRanges,omitempty"`
}

type HAProxyHealthCheckSpec struct {
	// Interval in milliseconds between health checks (default: 10000)
	// +kubebuilder:validation:Minimum=1000
	// +optional
	Interval *int32 `json:"interval,omitempty"`
	// Fall is the number of consecutive failed checks before marking server down (default: 2)
	// +kubebuilder:validation:Minimum=1
	// +optional
	Fall *int32 `json:"fall,omitempty"`
	// Rise is the number of consecutive successful checks before marking server up (default: 1)
	// +kubebuilder:validation:Minimum=1
	// +optional
	Rise *int32 `json:"rise,omitempty"`
}

type ReplicasServiceExpose struct {
	ServiceExpose `json:",inline"`
	OnlyReaders   bool `json:"onlyReaders,omitempty"`
}

type PodDisruptionBudgetSpec struct {
	MinAvailable   *intstr.IntOrString `json:"minAvailable,omitempty"`
	MaxUnavailable *intstr.IntOrString `json:"maxUnavailable,omitempty"`
}

type PodAffinity struct {
	TopologyKey *string          `json:"antiAffinityTopologyKey,omitempty"`
	Advanced    *corev1.Affinity `json:"advanced,omitempty"`
}

type LogCollectorSpec struct {
	Enabled                  bool                        `json:"enabled,omitempty"`
	Image                    string                      `json:"image,omitempty"`
	Resources                corev1.ResourceRequirements `json:"resources,omitempty"`
	Configuration            string                      `json:"configuration,omitempty"`
	ContainerSecurityContext *corev1.SecurityContext     `json:"containerSecurityContext,omitempty"`
	ImagePullPolicy          corev1.PullPolicy           `json:"imagePullPolicy,omitempty"`
	RuntimeClassName         *string                     `json:"runtimeClassName,omitempty"`
	HookScript               string                      `json:"hookScript,omitempty"`
	LogRotate                *LogRotateSpec              `json:"logRotate,omitempty"`
}

// LogRotateSpec defines the configuration for the logrotate container.
type LogRotateSpec struct {
	// Configuration allows overriding the default logrotate configuration.
	Configuration string `json:"configuration,omitempty"`
	// ExtraConfig allows specifying logrotate configuration file in addition to the main configuration file.
	// This should be a reference to a ConfigMap in the same namespace.
	// Key must contain the .conf extension to be processed correctly.
	ExtraConfig corev1.LocalObjectReference `json:"extraConfig,omitempty"`
	// Schedule allows specifying the schedule for logrotate.
	// This should be a valid cron expression.
	//+kubebuilder:default:="0 0 * * *"
	Schedule string `json:"schedule,omitempty"`
}

type PMMSpec struct {
	Enabled                  bool                        `json:"enabled,omitempty"`
	ServerHost               string                      `json:"serverHost,omitempty"`
	Image                    string                      `json:"image,omitempty"`
	CustomClusterName        string                      `json:"customClusterName,omitempty"`
	PxcParams                string                      `json:"pxcParams,omitempty"`
	ProxysqlParams           string                      `json:"proxysqlParams,omitempty"`
	Resources                corev1.ResourceRequirements `json:"resources,omitempty"`
	ContainerSecurityContext *corev1.SecurityContext     `json:"containerSecurityContext,omitempty"`
	ImagePullPolicy          corev1.PullPolicy           `json:"imagePullPolicy,omitempty"`
	RuntimeClassName         *string                     `json:"runtimeClassName,omitempty"`
	// Deprecated: Use livenessProbe instead. This field will be removed in 1.24.0.
	LivenessProbes *corev1.Probe `json:"livenessProbes,omitempty"`
	LivenessProbe  *corev1.Probe `json:"livenessProbe,omitempty"`
	// Deprecated: Use readinessProbe instead. This field will be removed in 1.24.0.
	ReadinessProbes *corev1.Probe `json:"readinessProbes,omitempty"`
	ReadinessProbe  *corev1.Probe `json:"readinessProbe,omitempty"`
}

// IsEnabled reports whether PMM is enabled and the secret holds the PMM
// server token the pmm-client sidecar needs.
func (spec *PMMSpec) IsEnabled(secret *corev1.Secret) bool {
	return spec.Enabled && spec.HasToken(secret)
}

// HasToken reports whether the secret holds a non-empty PMM server token.
func (spec *PMMSpec) HasToken(secret *corev1.Secret) bool {
	return len(secret.Data[users.PMMServerToken]) > 0
}

type BackupStorageSpec struct {
	Type                      BackupStorageType                 `json:"type"`
	S3                        *BackupStorageS3Spec              `json:"s3,omitempty"`
	Azure                     *BackupStorageAzureSpec           `json:"azure,omitempty"`
	Volume                    *VolumeSpec                       `json:"volume,omitempty"`
	NodeSelector              map[string]string                 `json:"nodeSelector,omitempty"`
	Resources                 corev1.ResourceRequirements       `json:"resources,omitempty"`
	Affinity                  *corev1.Affinity                  `json:"affinity,omitempty"`
	TopologySpreadConstraints []corev1.TopologySpreadConstraint `json:"topologySpreadConstraints,omitempty"`
	Tolerations               []corev1.Toleration               `json:"tolerations,omitempty"`
	Annotations               map[string]string                 `json:"annotations,omitempty"`
	Labels                    map[string]string                 `json:"labels,omitempty"`
	SchedulerName             string                            `json:"schedulerName,omitempty"`
	PriorityClassName         string                            `json:"priorityClassName,omitempty"`
	PodSecurityContext        *corev1.PodSecurityContext        `json:"podSecurityContext,omitempty"`
	ContainerSecurityContext  *corev1.SecurityContext           `json:"containerSecurityContext,omitempty"`
	RuntimeClassName          *string                           `json:"runtimeClassName,omitempty"`
	VerifyTLS                 *bool                             `json:"verifyTLS,omitempty"`
	ContainerOptions          *BackupContainerOptions           `json:"containerOptions,omitempty"`
}

// Equals reports whether two storage specs refer to the same backup destination.
// This compares only the CRD fields, if you need to actually resolve the storage accounts,
// use IsUsingSameStorage instead.
func (s *BackupStorageSpec) Equals(other *BackupStorageSpec) bool {
	if s == nil || other == nil {
		return s == other
	}

	if s.Type != other.Type {
		return false
	}

	switch s.Type {
	case BackupStorageS3:
		// Bucket names are unique within an endpoint, so the CRD fields already
		// identify the destination and no secret has to be read.
		return s.S3.equals(other.S3)
	case BackupStorageAzure:
		return s.Azure.equals(other.Azure)
	default:
		return false
	}
}

func (b *BackupStorageS3Spec) equals(other *BackupStorageS3Spec) bool {
	if b == nil || other == nil {
		return b == other
	}

	return b.Bucket == other.Bucket &&
		b.Prefix == other.Prefix &&
		b.Region == other.Region &&
		b.EndpointURL == other.EndpointURL
}

func (b *BackupStorageAzureSpec) equals(other *BackupStorageAzureSpec) bool {
	if b == nil || other == nil {
		return b == other
	}

	return b.ContainerPath == other.ContainerPath &&
		b.Prefix == other.Prefix &&
		b.Endpoint == other.Endpoint &&
		b.azureStorageAccount == other.azureStorageAccount
}

type BackupContainerOptions struct {
	Env  []corev1.EnvVar     `json:"env,omitempty"`
	Args BackupContainerArgs `json:"args,omitempty"`
}

func (b *BackupContainerOptions) GetEnv() []corev1.EnvVar {
	return util.MergeEnvLists(b.Env, b.Args.Env())
}

func (b *BackupContainerOptions) GetEnvVar(cluster *PerconaXtraDBCluster, storageName string) []corev1.EnvVar {
	if b != nil {
		return util.MergeEnvLists(b.Args.Env(), b.Env)
	}

	if cluster == nil || cluster.Spec.Backup == nil {
		return nil
	}

	storage, ok := cluster.Spec.Backup.Storages[storageName]
	if !ok || storage.ContainerOptions == nil {
		return nil
	}
	return storage.ContainerOptions.GetEnvVar(nil, "")
}

func (b *BackupContainerOptions) ValidateDefaultsFile() error {
	if b == nil {
		return nil
	}
	optionName := func(arg string) string {
		name, _, _ := strings.Cut(arg, "=")
		if fields := strings.Fields(name); len(fields) > 0 {
			return fields[0]
		}
		return ""
	}
	for _, arg := range b.Args.Xtrabackup {
		arg = strings.TrimSpace(arg)
		switch optionName(arg) {
		case "--defaults-extra-file":
			return errors.New("--defaults-extra-file is not supported, use --defaults-file")
		case "--defaults-file":
			path, ok := strings.CutPrefix(arg, "--defaults-file=")
			if !ok || path == "" || strings.ContainsFunc(path, unicode.IsSpace) {
				return errors.New("--defaults-file must use --defaults-file=<path> syntax with a non-empty path without whitespace")
			}
			if !strings.HasPrefix(path, "/") {
				return errors.Errorf("--defaults-file path %q must be absolute", path)
			}
		}
	}
	return nil
}

type BackupContainerArgs struct {
	Xtrabackup []string `json:"xtrabackup,omitempty"`
	Xbcloud    []string `json:"xbcloud,omitempty"`
	Xbstream   []string `json:"xbstream,omitempty"`
}

func (b *BackupContainerArgs) Env() []corev1.EnvVar {
	envs := []corev1.EnvVar{}
	if len(b.Xtrabackup) > 0 {
		envs = append(envs, corev1.EnvVar{
			Name:  "XB_EXTRA_ARGS",
			Value: strings.Join(b.Xtrabackup, " "),
		})
	}
	if len(b.Xbcloud) > 0 {
		envs = append(envs, corev1.EnvVar{
			Name:  "XBCLOUD_EXTRA_ARGS",
			Value: strings.Join(b.Xbcloud, " "),
		})
	}
	if len(b.Xbstream) > 0 {
		envs = append(envs, corev1.EnvVar{
			Name:  "XBSTREAM_EXTRA_ARGS",
			Value: strings.Join(b.Xbstream, " "),
		})
	}
	return envs
}

type BackupStorageType string

const (
	BackupStorageFilesystem BackupStorageType = "filesystem"
	BackupStorageS3         BackupStorageType = "s3"
	BackupStorageAzure      BackupStorageType = "azure"
)

type S3ChecksumAlgorithmType string

const (
	S3ChecksumAlgorithmCRC64NVME S3ChecksumAlgorithmType = "CRC64NVME"
	S3ChecksumAlgorithmCRC32     S3ChecksumAlgorithmType = "CRC32"
	S3ChecksumAlgorithmCRC32C    S3ChecksumAlgorithmType = "CRC32C"
	S3ChecksumAlgorithmSHA1      S3ChecksumAlgorithmType = "SHA1"
	S3ChecksumAlgorithmSHA256    S3ChecksumAlgorithmType = "SHA256"
	S3ChecksumAlgorithmMD5       S3ChecksumAlgorithmType = "MD5"
)

type BackupStorageS3Spec struct {
	Bucket            string                    `json:"bucket"`
	Prefix            string                    `json:"prefix"`
	CredentialsSecret string                    `json:"credentialsSecret"`
	Region            string                    `json:"region,omitempty"`
	EndpointURL       string                    `json:"endpointUrl,omitempty"`
	CABundle          *corev1.SecretKeySelector `json:"caBundle,omitempty"`
	ForcePathStyle    bool                      `json:"forcePathStyle,omitempty"`
	// +kubebuilder:validation:Enum={CRC64NVME,CRC32,CRC32C,SHA1,SHA256,MD5}
	ChecksumAlgorithm     S3ChecksumAlgorithmType `json:"checksumAlgorithm,omitempty"`
	SkipBucketExistsCheck bool                    `json:"skipBucketExistsCheck,omitempty"`
}

func (b *BackupStorageS3Spec) endpointAndPath() (string, string, error) {
	if b.EndpointURL == "" {
		return "", "", nil
	}

	if !b.ForcePathStyle {
		return b.EndpointURL, "", nil
	}

	if strings.Contains(b.EndpointURL, "://") {
		u, err := url.Parse(b.EndpointURL)
		if err != nil {
			return "", "", errors.Wrap(err, "failed to parse endpointUrl")
		}

		path := strings.TrimPrefix(u.Path, "/")
		u.Path = ""
		u.RawPath = ""
		u.RawQuery = ""
		u.Fragment = ""

		return strings.TrimRight(u.String(), "/"), path, nil
	}

	endpoint, path, _ := strings.Cut(b.EndpointURL, "/")
	path = strings.TrimPrefix(path, "/")

	return endpoint, path, nil
}

func (b *BackupStorageS3Spec) Endpoint() (string, error) {
	endpoint, _, err := b.endpointAndPath()
	if err != nil {
		return "", err
	}

	return endpoint, nil
}

func (b *BackupStorageS3Spec) BucketURL() (string, error) {
	_, path, err := b.endpointAndPath()
	if err != nil {
		return "", err
	}
	if path != "" {
		return path, nil
	}

	return b.Bucket, nil
}

// BucketURLWithPrefix returns BucketURL with Prefix appended, in the format
// `<bucket-name>[/<path>]/<prefix>`. A leading slash in Prefix is kept when
// BucketURL has no path, as BucketAndPrefix does, so binlogs are stored under
// the same key prefix as the backups. If Prefix is empty, BucketURL is
// returned unchanged.
func (b *BackupStorageS3Spec) BucketURLWithPrefix() (string, error) {
	bucketURL, err := b.BucketURL()
	if err != nil {
		return "", err
	}

	p := strings.TrimRight(b.Prefix, "/")
	if p == "" {
		return bucketURL, nil
	}

	bucket, bucketPath, _ := strings.Cut(bucketURL, "/")
	bucketPath = strings.TrimSuffix(bucketPath, "/")
	if bucketPath != "" {
		p = path.Clean(bucketPath + "/" + p)
	}

	return bucket + "/" + p, nil
}

// BucketAndPrefix returns bucket name and backup prefix from Bucket or EndpointURL if ForcePathStyle is set to true.
// BackupStorageS3Spec.Bucket can contain backup path in format `<bucket-name>/<backup-prefix>`.
func (b *BackupStorageS3Spec) BucketAndPrefix() (string, string, error) {
	path, err := b.BucketURL()
	if err != nil {
		return "", "", errors.Wrap(err, "failed to parse endpointUrl")
	}

	bucket, prefix, _ := strings.Cut(path, "/")

	if prefix != "" {
		prefix = strings.TrimSuffix(prefix, "/")
		prefix += "/"
	}

	if b.Prefix != "" {
		prefix += strings.TrimSuffix(b.Prefix, "/")
	}

	return bucket, prefix, nil
}

type BackupStorageAzureSpec struct {
	CredentialsSecret string `json:"credentialsSecret"`
	ContainerPath     string `json:"container"`
	Prefix            string `json:"prefix"`
	Endpoint          string `json:"endpointUrl"`
	StorageClass      string `json:"storageClass"`
	BlockSize         int64  `json:"blockSize"`
	Concurrency       int    `json:"concurrency"`

	// Internal fields, used for verification purposes only during runtime.
	// Not part of the CRD.
	azureStorageAccount string `json:"-"`
}

// AzureStorageAccountNameKey is the key the Azure storage account name is held
// under in a backup storage's credentials secret.
const AzureStorageAccountNameKey = "AZURE_STORAGE_ACCOUNT_NAME"

const (
	AzureBlobStoragePrefix string = "azure://"
	AwsBlobStoragePrefix   string = "s3://"
	PVCStoragePrefix       string = "pvc/"
)

// ContainerAndPrefix returns container name and backup prefix from ContainerPath.
// BackupStorageAzureSpec.ContainerPath can contain backup path in format `<container-name>/<backup-prefix>`.
func (b *BackupStorageAzureSpec) ContainerAndPrefix() (string, string) {
	container, prefix, _ := strings.Cut(b.ContainerPath, "/")

	if prefix != "" {
		prefix = strings.TrimSuffix(prefix, "/")
		prefix += "/"
	}

	if p := strings.TrimSuffix(b.Prefix, "/"); p != "" {
		prefix = path.Clean(prefix + p)
	}

	return container, prefix
}

func (b *BackupStorageAzureSpec) ContainerPathWithPrefix() string {
	if b.Prefix == "" {
		return b.ContainerPath
	}
	container, prefix := b.ContainerAndPrefix()
	if prefix == "" {
		return container
	}
	return container + "/" + prefix
}

type VolumeSpec struct {
	// EmptyDir to use as data volume for mysql. EmptyDir represents a temporary
	// directory that shares a pod's lifetime.
	// +optional
	EmptyDir *corev1.EmptyDirVolumeSource `json:"emptyDir,omitempty"`

	// HostPath to use as data volume for mysql. HostPath represents a
	// pre-existing file or directory on the host machine that is directly
	// exposed to the container.
	// +optional
	HostPath *corev1.HostPathVolumeSource `json:"hostPath,omitempty"`

	// PersistentVolumeClaim to specify PVC spec for the volume for mysql data.
	// It has the highest level of precedence, followed by HostPath and
	// EmptyDir. And represents the PVC specification.
	// +optional
	PersistentVolumeClaim *corev1.PersistentVolumeClaimSpec `json:"persistentVolumeClaim,omitempty"`
}

// ExtraPVC allows mounting an existing PersistentVolumeClaim to the PXC container.
type ExtraPVC struct {
	// Name of the volume as it will be referenced in the pod
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// ClaimName is the name of the existing PersistentVolumeClaim to mount
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	ClaimName string `json:"claimName"`

	// MountPath is the path inside the container where the volume will be mounted
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	MountPath string `json:"mountPath"`

	// SubPath within the volume from which the container's volume should be mounted
	// +optional
	SubPath string `json:"subPath,omitempty"`

	// ReadOnly specifies whether the volume should be mounted as read-only
	// +optional
	ReadOnly bool `json:"readOnly,omitempty"`
}

type Volume struct {
	PVCs    []corev1.PersistentVolumeClaim
	Volumes []corev1.Volume
}

func ContainsVolume(vs []corev1.Volume, name string) bool {
	for _, v := range vs {
		if v.Name == name {
			return true
		}
	}
	return false
}

// +kubebuilder:object:generate=false
type CustomVolumeGetter func(ctx context.Context, nsName, cvName, cmName string, useDefaultVolume bool) (corev1.Volume, error)

var NoCustomVolumeErr = errors.New("no custom volume found")

// +kubebuilder:object:generate=false
type App interface {
	InitContainers(cr *PerconaXtraDBCluster, initImageName string) []corev1.Container
	AppContainer(ctx context.Context, cl client.Client, spec *PodSpec, secrets string, cr *PerconaXtraDBCluster, availableVolumes []corev1.Volume) (corev1.Container, error)
	SidecarContainers(ctx context.Context, cl client.Client, spec *PodSpec, secrets string, cr *PerconaXtraDBCluster) ([]corev1.Container, error)
	PMMContainer(ctx context.Context, cl client.Client, spec *PMMSpec, secret *corev1.Secret, cr *PerconaXtraDBCluster) (*corev1.Container, error)
	LogCollectorContainer(cr *PerconaXtraDBCluster, logPsecrets string, logRsecrets string) ([]corev1.Container, error)
	XtrabackupContainer(ctx context.Context, cr *PerconaXtraDBCluster) (*corev1.Container, error)
	Volumes(ctx context.Context, podSpec *PodSpec, cr *PerconaXtraDBCluster, vg CustomVolumeGetter) (*Volume, error)
	Labels() map[string]string
}

// +kubebuilder:object:generate=false
type StatefulApp interface {
	App
	Name() string
	StatefulSet() *appsv1.StatefulSet
	Service() string
	UpdateStrategy(cr *PerconaXtraDBCluster) appsv1.StatefulSetUpdateStrategy
}

const clusterNameMaxLen = 22

var defaultPXCGracePeriodSec int64 = 600

func (cr *PerconaXtraDBCluster) setPodSecurityContext() {
	var fsgroup *int64
	if cr.Spec.Platform != version.PlatformOpenshift {
		var tp int64 = 1001
		fsgroup = &tp
	}
	sc := &corev1.PodSecurityContext{
		SupplementalGroups: []int64{1001},
		FSGroup:            fsgroup,
	}

	if cr.Spec.PXC.PodSecurityContext == nil {
		cr.Spec.PXC.PodSecurityContext = sc
	}
	if cr.Spec.ProxySQL != nil && cr.Spec.ProxySQL.PodSecurityContext == nil {
		cr.Spec.ProxySQL.PodSecurityContext = sc
	}
	if cr.Spec.Backup != nil {
		for k := range cr.Spec.Backup.Storages {
			if cr.Spec.Backup.Storages[k].PodSecurityContext == nil {
				cr.Spec.Backup.Storages[k].PodSecurityContext = sc
			}
		}
	}
}

func (cr *PerconaXtraDBCluster) ShouldWaitForTokenIssue() bool {
	_, ok := cr.Annotations["percona.com/issue-vault-token"]
	return ok
}

func (cr *PerconaXtraDBCluster) TLSEnabled() bool {
	return !(cr.Spec.Unsafe.TLS && !*cr.Spec.TLS.Enabled)
}

// CheckNSetDefaults sets defaults options and overwrites wrong settings
// and checks if other options' values are allowable
// returned "changed" means CR should be updated on cluster
func (cr *PerconaXtraDBCluster) CheckNSetDefaults(serverVersion *version.ServerVersion, logger logr.Logger) (err error) {
	err = cr.Validate()
	if err != nil {
		return errors.Wrap(err, "validate cr")
	}
	workloadSA := "percona-xtradb-cluster-operator-workload"
	if cr.CompareVersionWith("1.6.0") >= 0 {
		workloadSA = "default"
	}

	c := &cr.Spec

	if c.PXC != nil {
		c.PXC.VolumeSpec.reconcileOpts()

		if len(c.PXC.ImagePullPolicy) == 0 {
			c.PXC.ImagePullPolicy = corev1.PullAlways
		}

		c.PXC.VaultSecretName = c.VaultSecretName
		if len(c.PXC.VaultSecretName) == 0 {
			c.PXC.VaultSecretName = cr.Name + "-vault"
		}

		if len(c.SecretsName) == 0 {
			c.SecretsName = cr.Name + "-secrets"
		}

		if len(c.SSLSecretName) > 0 {
			c.PXC.SSLSecretName = c.SSLSecretName
		} else {
			c.PXC.SSLSecretName = cr.Name + "-ssl"
		}

		if len(c.SSLInternalSecretName) > 0 {
			c.PXC.SSLInternalSecretName = c.SSLInternalSecretName
		} else {
			c.PXC.SSLInternalSecretName = cr.Name + "-ssl-internal"
		}

		for chIdx, channel := range c.PXC.ReplicationChannels {
			for srcIdx, src := range channel.SourcesList {
				if src.Weight == 0 {
					c.PXC.ReplicationChannels[chIdx].SourcesList[srcIdx].Weight = 100
				}
				if src.Port == 0 {
					c.PXC.ReplicationChannels[chIdx].SourcesList[srcIdx].Port = 3306
				}
			}
			if !channel.IsSource && channel.Config == nil {
				c.PXC.ReplicationChannels[chIdx].Config = &ReplicationChannelConfig{
					SourceRetryCount:   cr.defaultSourceRetryCount(),
					SourceConnectRetry: defaultSourceConnectRetry,
				}
			}
		}

		t := true
		f := false
		if c.TLS == nil {
			c.TLS = &TLSSpec{Enabled: &t}
		}

		if c.AllowUnsafeConfig {
			c.TLS.Enabled = &f

			c.Unsafe = UnsafeFlags{
				TLS:               true,
				PXCSize:           true,
				ProxySize:         true,
				BackupIfUnhealthy: true,
			}
		}

		if c.TLS.Enabled == nil {
			c.TLS.Enabled = &t
		}

		if cr.DeletionTimestamp == nil && !cr.Spec.Pause {
			if cr.CompareVersionWith("1.15.0") < 0 {
				setSafeDefaults(c, logger)
			} else {
				if err := cr.checkSafeDefaults(); err != nil {
					return errors.Wrap(err, "check safe defaults")
				}
			}
		}

		// Set maxUnavailable = 1 by default for PodDisruptionBudget-PXC.
		// It's a description of the number of pods from that set that can be unavailable after the eviction.
		if c.PXC.PodDisruptionBudget == nil {
			defaultMaxUnavailable := intstr.FromInt(1)
			c.PXC.PodDisruptionBudget = &PodDisruptionBudgetSpec{MaxUnavailable: &defaultMaxUnavailable}
		}

		if c.PXC.TerminationGracePeriodSeconds == nil {
			c.PXC.TerminationGracePeriodSeconds = &defaultPXCGracePeriodSec
		}

		if len(c.PXC.ServiceAccountName) == 0 {
			c.PXC.ServiceAccountName = workloadSA
		}

		if len(c.PXC.EnvVarsSecretName) == 0 {
			c.PXC.EnvVarsSecretName = cr.Name + "-env-vars-pxc"
		}

		c.PXC.reconcileAffinityOpts()

		if c.Pause {
			c.PXC.Size = 0
		}

		if err = c.PXC.executeConfigurationTemplate(); err != nil {
			return errors.Wrap(err, "pxc config")
		}

		if cr.CompareVersionWith("1.10.0") < 0 {
			if c.PMM != nil && c.PMM.Resources.Size() == 0 {
				c.PMM.Resources = c.PXC.Resources
			}

			if c.LogCollector != nil && c.LogCollector.Resources.Size() == 0 {
				c.LogCollector.Resources = c.PXC.Resources
			}
		}

		if len(c.LogCollectorSecretName) == 0 {
			c.LogCollectorSecretName = cr.Name + "-log-collector"
		}
	}

	if err := cr.validateStorageAutoscaling(); err != nil {
		return errors.Wrap(err, "validate storage autoscaling")
	}
	cr.setStorageAutoscalingDefaults()
	if c.PMM != nil && c.PMM.Enabled {
		if len(c.PMM.ImagePullPolicy) == 0 {
			c.PMM.ImagePullPolicy = corev1.PullAlways
		}
	}

	if c.LogCollector != nil && c.LogCollector.Enabled {
		if len(c.LogCollector.ImagePullPolicy) == 0 {
			c.LogCollector.ImagePullPolicy = corev1.PullAlways
		}
	}

	if c.HAProxyEnabled() {
		if cr.CompareVersionWith("1.14.0") >= 0 {
			if c.HAProxy.ExposeReplicas == nil {
				c.HAProxy.ExposeReplicas = &ReplicasServiceExpose{
					ServiceExpose: ServiceExpose{
						Enabled: true,
					},
				}
			}
		} else {
			if c.HAProxy.ReplicasServiceEnabled == nil {
				t := true
				c.HAProxy.ReplicasServiceEnabled = &t
			}
		}

		if len(c.HAProxy.ImagePullPolicy) == 0 {
			c.HAProxy.ImagePullPolicy = corev1.PullAlways
		}

		// Set maxUnavailable = 1 by default for PodDisruptionBudget-HAProxy.
		if c.HAProxy.PodDisruptionBudget == nil {
			defaultMaxUnavailable := intstr.FromInt(1)
			c.HAProxy.PodDisruptionBudget = &PodDisruptionBudgetSpec{MaxUnavailable: &defaultMaxUnavailable}
		}

		if c.HAProxy.TerminationGracePeriodSeconds == nil {
			graceSec := int64(30)
			c.HAProxy.TerminationGracePeriodSeconds = &graceSec
		}

		if len(c.HAProxy.ServiceAccountName) == 0 {
			c.HAProxy.ServiceAccountName = workloadSA
		}

		if len(c.HAProxy.EnvVarsSecretName) == 0 {
			c.HAProxy.EnvVarsSecretName = cr.Name + "-env-vars-haproxy"
		}

		c.HAProxy.reconcileAffinityOpts()

		if err = c.HAProxy.executeConfigurationTemplate(); err != nil {
			return errors.Wrap(err, "haproxy config")
		}

		if c.Pause {
			c.HAProxy.Size = 0
		}
	}

	if c.ProxySQLEnabled() {
		if len(c.ProxySQL.ImagePullPolicy) == 0 {
			c.ProxySQL.ImagePullPolicy = corev1.PullAlways
		}

		c.ProxySQL.VolumeSpec.reconcileOpts()

		if len(c.SSLSecretName) > 0 {
			c.ProxySQL.SSLSecretName = c.SSLSecretName
		} else {
			c.ProxySQL.SSLSecretName = cr.Name + "-ssl"
		}

		if len(c.SSLInternalSecretName) > 0 {
			c.ProxySQL.SSLInternalSecretName = c.SSLInternalSecretName
		} else {
			c.ProxySQL.SSLInternalSecretName = cr.Name + "-ssl-internal"
		}

		// Set maxUnavailable = 1 by default for PodDisruptionBudget-ProxySQL.
		if c.ProxySQL.PodDisruptionBudget == nil {
			defaultMaxUnavailable := intstr.FromInt(1)
			c.ProxySQL.PodDisruptionBudget = &PodDisruptionBudgetSpec{MaxUnavailable: &defaultMaxUnavailable}
		}

		if c.ProxySQL.TerminationGracePeriodSeconds == nil {
			graceSec := int64(30)
			c.ProxySQL.TerminationGracePeriodSeconds = &graceSec
		}

		if len(c.ProxySQL.EnvVarsSecretName) == 0 {
			c.ProxySQL.EnvVarsSecretName = cr.Name + "-env-vars-proxysql"
		}

		if len(c.ProxySQL.ServiceAccountName) == 0 {
			c.ProxySQL.ServiceAccountName = workloadSA
		}

		c.ProxySQL.reconcileAffinityOpts()

		if err = c.ProxySQL.executeConfigurationTemplate(); err != nil {
			return errors.Wrap(err, "proxySQL config")
		}

		if c.Pause {
			c.ProxySQL.Size = 0
		}
	}

	if c.Backup != nil {

		if len(c.Backup.ImagePullPolicy) == 0 {
			c.Backup.ImagePullPolicy = corev1.PullAlways
		}
		if cr.Spec.Backup.PITR.Enabled {
			if cr.Spec.Backup.PITR.TimeBetweenUploads == 0 {
				cr.Spec.Backup.PITR.TimeBetweenUploads = 60
			}

			if cr.Spec.Backup.PITR.TimeoutSeconds == 0 {
				cr.Spec.Backup.PITR.TimeoutSeconds = 3600
			}
		}

		for _, sch := range c.Backup.Schedule {
			strg := c.Backup.Storages[sch.StorageName]
			switch strg.Type {
			case BackupStorageS3:
				// TODO what should we check here?
			case BackupStorageFilesystem:
				strg.Volume.reconcileOpts()
			}
		}

		cr.setScheduledBackupTypeDefaults()
	}

	if len(c.Platform) == 0 {
		if serverVersion != nil && len(serverVersion.Platform) > 0 {
			c.Platform = serverVersion.Platform
		} else {
			c.Platform = version.PlatformKubernetes
		}
	}

	cr.resolveDeprecatedProbes()
	cr.setProbesDefaults()
	cr.setPodSecurityContext()
	cr.setPasswordGenerationOptionsDefaults()

	if cr.Spec.EnableCRValidationWebhook == nil {
		falseVal := false
		cr.Spec.EnableCRValidationWebhook = &falseVal
	}

	if cr.Spec.UpgradeOptions.Apply == "" {
		cr.Spec.UpgradeOptions.Apply = UpgradeStrategyDisabled
	}

	if cr.Spec.UpgradeOptions.VersionServiceEndpoint == "" {
		cr.Spec.UpgradeOptions.VersionServiceEndpoint = DefaultVersionServiceEndpoint
	}

	if cr.CompareVersionWith("1.14.0") >= 0 {
		if cr.Spec.InitContainer.Resources == nil {
			cr.Spec.InitContainer.Resources = &corev1.ResourceRequirements{
				Limits: corev1.ResourceList{
					corev1.ResourceMemory: resource.MustParse("50M"),
					corev1.ResourceCPU:    resource.MustParse("50m"),
				},
			}
		}
	}

	if tls := cr.Spec.TLS; cr.TLSEnabled() {
		if tls.Duration == nil {
			tls.Duration = &metav1.Duration{Duration: pxctls.DefaultCertValidity}
		}
		if tls.CADuration == nil {
			tls.CADuration = &metav1.Duration{Duration: pxctls.DefaultCAValidity}
		}
		if tls.Duration.Duration < cmapi.MinimumCertificateDuration {
			return errors.Errorf(".spec.tls.certValidityDuration shouldn't be smaller than %d hours", int(cmapi.MinimumCertificateDuration.Hours()))
		}
		if tls.CADuration.Duration < tls.Duration.Duration {
			return errors.New(".spec.tls.caValidityDuration shouldn't be smaller than .spec.tls.certValidityDuration")
		}
		if tls.CADuration.Duration <= pxctls.DefaultRenewBefore {
			return errors.Errorf(".spec.tls.caValidityDuration should be greater than %d hours", int(pxctls.DefaultRenewBefore.Hours()))
		}
	}

	return nil
}

const (
	maxSafePXCSize             = 5
	minSafeProxySize           = 2
	DefaultInitialDelaySeconds = 300
)

func (cr *PerconaXtraDBCluster) resolveDeprecatedProbes() {
	resolvePodSpecProbes(cr.Spec.PXC.PodSpec)
	if cr.Spec.HAProxy != nil {
		resolvePodSpecProbes(&cr.Spec.HAProxy.PodSpec)
	}
	if cr.Spec.ProxySQL != nil {
		resolvePodSpecProbes(&cr.Spec.ProxySQL.PodSpec)
	}
	if pmm := cr.Spec.PMM; pmm != nil {
		if pmm.LivenessProbes != nil && pmm.LivenessProbe == nil {
			pmm.LivenessProbe = pmm.LivenessProbes.DeepCopy()
		}
		if pmm.ReadinessProbes != nil && pmm.ReadinessProbe == nil {
			pmm.ReadinessProbe = pmm.ReadinessProbes.DeepCopy()
		}
	}
}

func resolvePodSpecProbes(pod *PodSpec) {
	if pod.LivenessProbes != (corev1.Probe{}) && pod.LivenessProbe == (corev1.Probe{}) {
		pod.LivenessProbe = *pod.LivenessProbes.DeepCopy()
	}
	if pod.ReadinessProbes != (corev1.Probe{}) && pod.ReadinessProbe == (corev1.Probe{}) {
		pod.ReadinessProbe = *pod.ReadinessProbes.DeepCopy()
	}
}

func (cr *PerconaXtraDBCluster) setProbesDefaults() {
	applyProbeDefaults(&cr.Spec.PXC.LivenessProbe, probeDefaults{
		InitialDelaySeconds: DefaultInitialDelaySeconds,
		TimeoutSeconds:      5,
		SuccessThreshold:    1,
		FailureThreshold:    3,
	}, cr.Spec.PXC.LivenessInitialDelaySeconds)

	applyProbeDefaults(&cr.Spec.PXC.ReadinessProbe, probeDefaults{
		InitialDelaySeconds: 15,
		PeriodSeconds:       30,
		TimeoutSeconds:      15,
		SuccessThreshold:    1,
		FailureThreshold:    5,
	}, cr.Spec.PXC.ReadinessInitialDelaySeconds)

	if cr.Spec.HAProxyEnabled() {
		applyProbeDefaults(&cr.Spec.HAProxy.ReadinessProbe, probeDefaults{
			InitialDelaySeconds: 15,
			PeriodSeconds:       5,
			TimeoutSeconds:      1,
			SuccessThreshold:    1,
			FailureThreshold:    3,
		}, cr.Spec.HAProxy.ReadinessInitialDelaySeconds)

		applyProbeDefaults(&cr.Spec.HAProxy.LivenessProbe, probeDefaults{
			InitialDelaySeconds: 60,
			PeriodSeconds:       30,
			TimeoutSeconds:      5,
			SuccessThreshold:    1,
			FailureThreshold:    4,
		}, cr.Spec.HAProxy.LivenessInitialDelaySeconds)
	}

	if cr.Spec.ProxySQLEnabled() && cr.CompareVersionWith("1.21.0") >= 0 {
		applyProbeDefaults(&cr.Spec.ProxySQL.ReadinessProbe, probeDefaults{
			InitialDelaySeconds: 15,
			PeriodSeconds:       5,
			TimeoutSeconds:      5,
			SuccessThreshold:    1,
			FailureThreshold:    3,
		}, nil)

		applyProbeDefaults(&cr.Spec.ProxySQL.LivenessProbe, probeDefaults{
			InitialDelaySeconds: 60,
			PeriodSeconds:       30,
			TimeoutSeconds:      5,
			SuccessThreshold:    1,
			FailureThreshold:    4,
		}, nil)
	}
}

type probeDefaults struct {
	InitialDelaySeconds int32
	PeriodSeconds       int32
	TimeoutSeconds      int32
	SuccessThreshold    int32
	FailureThreshold    int32
}

func applyProbeDefaults(probe *corev1.Probe, d probeDefaults, legacyInitialDelaySeconds *int32) {
	if legacyInitialDelaySeconds != nil {
		probe.InitialDelaySeconds = *legacyInitialDelaySeconds
	} else if probe.InitialDelaySeconds == 0 {
		probe.InitialDelaySeconds = d.InitialDelaySeconds
	}
	if probe.PeriodSeconds == 0 {
		probe.PeriodSeconds = d.PeriodSeconds
	}
	if probe.TimeoutSeconds == 0 {
		probe.TimeoutSeconds = d.TimeoutSeconds
	}
	if probe.SuccessThreshold == 0 {
		probe.SuccessThreshold = d.SuccessThreshold
	}
	if probe.FailureThreshold == 0 {
		probe.FailureThreshold = d.FailureThreshold
	}
}

func (cr *PerconaXtraDBCluster) checkSafeDefaults() error {
	if !cr.Spec.Unsafe.TLS && !*cr.Spec.TLS.Enabled {
		return errors.New("TLS must be enabled. Set spec.unsafeFlags.tls to true to disable this check")
	}

	if !cr.Spec.Unsafe.PXCSize {
		if cr.Spec.PXC.Size < 3 {
			return errors.New("PXC size must be at least 3. Set spec.unsafeFlags.pxcSize to true to disable this check")
		} else if cr.Spec.PXC.Size > maxSafePXCSize {
			return errors.Errorf("PXC size must be at most %d. Set spec.unsafeFlags.pxcSize to true to disable this check", maxSafePXCSize)
		}

		if cr.Spec.PXC.Size%2 == 0 {
			return errors.New("PXC size must be an odd number. Set spec.unsafeFlags.pxcSize to true to disable this check")
		}
	}

	if cr.Spec.ProxySQLEnabled() && !cr.Spec.Unsafe.ProxySize {
		if cr.Spec.ProxySQL.Size < minSafeProxySize {
			return errors.Errorf("ProxySQL size must be at least %d. Set spec.unsafeFlags.proxySize to true to disable this check", minSafeProxySize)
		}
	}

	if cr.Spec.HAProxyEnabled() && !cr.Spec.Unsafe.ProxySize {
		if cr.Spec.HAProxy.Size < minSafeProxySize {
			return errors.Errorf("HAProxy size must be at least %d. Set spec.unsafeFlags.proxySize to true to disable this check", minSafeProxySize)
		}
	}

	return nil
}

func setSafeDefaults(spec *PerconaXtraDBClusterSpec, log logr.Logger) {
	if spec.AllowUnsafeConfig {
		return
	}

	if spec.PXC.Size < 3 {
		log.Info("Setting safe defaults, updating cluster size",
			"oldSize", spec.PXC.Size, "newSize", 3)
		spec.PXC.Size = 3
	} else if spec.PXC.Size > maxSafePXCSize {
		log.Info("Setting safe defaults, updating cluster size",
			"oldSize", spec.PXC.Size, "newSize", maxSafePXCSize)
		spec.PXC.Size = maxSafePXCSize
	}

	if spec.PXC.Size%2 == 0 {
		log.Info("Setting safe defaults, increasing cluster size to have a odd number of replicas",
			"oldSize", spec.PXC.Size, "newSize", spec.PXC.Size+1)
		spec.PXC.Size++
	}

	if spec.ProxySQLEnabled() {
		if spec.ProxySQL.Size < minSafeProxySize {
			log.Info("Setting safe defaults, updating ProxySQL size",
				"oldSize", spec.ProxySQL.Size, "newSize", minSafeProxySize)
			spec.ProxySQL.Size = minSafeProxySize
		}
	}

	if spec.HAProxyEnabled() {
		if spec.HAProxy.Size < minSafeProxySize {
			log.Info("Setting safe defaults, updating HAProxy size",
				"oldSize", spec.HAProxy.Size, "newSize", minSafeProxySize)
			spec.HAProxy.Size = minSafeProxySize
		}
	}
}

func (cr *PerconaXtraDBCluster) validateVersion() error {
	if len(cr.Spec.CRVersion) == 0 {
		return nil
	}
	_, err := v.NewVersion(cr.Spec.CRVersion)
	return err
}

func (cr *PerconaXtraDBCluster) Version() *v.Version {
	return v.Must(v.NewVersion(cr.Spec.CRVersion))
}

// CompareVersionWith compares given version to current version.
// Returns -1, 0, or 1 if given version is smaller, equal, or larger than the current version, respectively.
func (cr *PerconaXtraDBCluster) CompareVersionWith(ver string) int {
	return cr.Version().Compare(v.Must(v.NewVersion(ver)))
}

func (cr *PerconaXtraDBCluster) AuditLogManaged() bool {
	auditLog := cr.Spec.PXC.AuditLog
	return auditLog != nil && auditLog.Enabled
}

// MySQL defaults for SOURCE_RETRY_COUNT and SOURCE_CONNECT_RETRY. The
// SOURCE_RETRY_COUNT default is 10 starting from MySQL 8.4 and 86400 in 8.0:
// https://dev.mysql.com/doc/refman/8.4/en/change-replication-source-to.html#crs-opt-source_retry_count
const (
	defaultSourceRetryCount   uint = 10
	defaultSourceRetryCount80 uint = 86400
	defaultSourceConnectRetry uint = 60
)

// defaultSourceRetryCount returns the MySQL default of SOURCE_RETRY_COUNT for
// the current MySQL version. It uses the 8.4 default unless the cluster is
// known to run a version older than 8.4.
func (cr *PerconaXtraDBCluster) defaultSourceRetryCount() uint {
	compare840, err := cr.CompareMySQLVersion("8.4.0")
	if err == nil && compare840 < 0 {
		return defaultSourceRetryCount80
	}
	return defaultSourceRetryCount
}

// CompareMySQLVersion compares given version to current MySQL version.
// Returns -1, 0, or 1 if given version is smaller, equal, or larger than the current version, respectively.
func (cr *PerconaXtraDBCluster) CompareMySQLVersion(ver string) (int, error) {
	if cr.Status.PXC.Version == "" {
		return -1, errors.New("pxc version is empty")
	}
	statusVer, err := v.NewVersion(cr.Status.PXC.Version)
	if err != nil {
		return -1, errors.Wrap(err, "failed to parse pxc version")
	}
	return statusVer.Compare(v.Must(v.NewVersion(ver))), nil
}

// ConfigHasKey check if cr.Spec.PXC.Configuration has given key in given section
func (cr *PerconaXtraDBCluster) ConfigHasKey(section, key string) (bool, error) {
	file, err := ini.LoadSources(ini.LoadOptions{AllowBooleanKeys: true}, []byte(cr.Spec.PXC.Configuration))
	if err != nil {
		return false, errors.Wrap(err, "load configuration")
	}
	s, err := file.GetSection(section)
	if err != nil && strings.Contains(err.Error(), "does not exist") {
		return false, nil
	} else if err != nil {
		return false, errors.Wrap(err, "get section")
	}

	return s.HasKey(key), nil
}

const AffinityTopologyKeyOff = "none"

var affinityValidTopologyKeys = map[string]struct{}{
	AffinityTopologyKeyOff:                     {},
	"kubernetes.io/hostname":                   {},
	"failure-domain.beta.kubernetes.io/zone":   {},
	"failure-domain.beta.kubernetes.io/region": {},
	"topology.kubernetes.io/zone":              {},
	"topology.kubernetes.io/region":            {},
}

var DefaultAffinityTopologyKey = "kubernetes.io/hostname"

// reconcileAffinityOpts ensures that the affinity is set to the valid values.
// - if the affinity doesn't set at all - set topology key to `defaultAffinityTopologyKey`
// - if topology key is set and the value not the one of `affinityValidTopologyKeys` - set to `defaultAffinityTopologyKey`
// - if topology key set to valuse of `affinityOff` - disable the affinity at all
// - if `Advanced` affinity is set - leave everything as it is and set topology key to nil (Advanced options has a higher priority)
func (p *PodSpec) reconcileAffinityOpts() {
	switch {
	case p.Affinity == nil:
		p.Affinity = &PodAffinity{
			TopologyKey: &DefaultAffinityTopologyKey,
		}

	case p.Affinity.TopologyKey == nil:
		p.Affinity.TopologyKey = &DefaultAffinityTopologyKey

	case p.Affinity.Advanced != nil:
		p.Affinity.TopologyKey = nil

	case p.Affinity != nil && p.Affinity.TopologyKey != nil:
		if _, ok := affinityValidTopologyKeys[*p.Affinity.TopologyKey]; !ok {
			p.Affinity.TopologyKey = &DefaultAffinityTopologyKey
		}
	}
}

// sandboxedTemplateSet returns pongo2 TemplateSet some file-access tags banned
// to prevent server-side template injection from user-controlled .spec.*.configuration fields.
func sandboxedTemplateSet() (*pongo2.TemplateSet, error) {
	set := pongo2.NewSet("sandbox", pongo2.MustNewLocalFileSystemLoader(os.TempDir()))
	for _, tag := range []string{"ssi", "include", "import", "extends"} {
		if err := set.BanTag(tag); err != nil {
			return nil, errors.Wrapf(err, "ban tag %q", tag)
		}
	}
	return set, nil
}

func (p *PodSpec) executeConfigurationTemplate() error {
	if _, ok := p.Resources.Limits[corev1.ResourceMemory]; !ok {
		if strings.Contains(p.Configuration, "{{") {
			return errors.New("resources.limits[memory] should be specified for template usage in configuration")
		}
		return nil
	}

	set, err := sandboxedTemplateSet()
	if err != nil {
		return errors.Wrap(err, "create sandboxed template set")
	}

	tmpl, err := set.FromString(p.Configuration)
	if err != nil {
		return errors.Wrap(err, "parse template")
	}

	memory := p.Resources.Limits.Memory()
	p.Configuration, err = tmpl.Execute(pongo2.Context{"containerMemoryLimit": memory.Value()})
	if err != nil {
		return errors.Wrap(err, "execute template")
	}
	return nil
}

func (v *VolumeSpec) reconcileOpts() {
	if v.EmptyDir == nil && v.HostPath == nil && v.PersistentVolumeClaim == nil {
		v.PersistentVolumeClaim = &corev1.PersistentVolumeClaimSpec{}
	}

	if v.PersistentVolumeClaim != nil {
		if len(v.PersistentVolumeClaim.AccessModes) == 0 {
			v.PersistentVolumeClaim.AccessModes = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}
		}
	}
}

func (v *VolumeSpec) validate() error {
	if v.EmptyDir == nil && v.HostPath == nil && v.PersistentVolumeClaim == nil {
		v.PersistentVolumeClaim = &corev1.PersistentVolumeClaimSpec{}
	}

	if v.PersistentVolumeClaim != nil {
		_, ok := v.PersistentVolumeClaim.Resources.Requests[corev1.ResourceStorage]
		if !ok {
			return errors.New("volume.resources.storage can't be empty")
		}
	}
	return nil
}

func AddSidecarContainers(log logr.Logger, existing, sidecars []corev1.Container) []corev1.Container {
	if len(sidecars) == 0 {
		return existing
	}

	names := make(map[string]struct{}, len(existing))
	for _, c := range existing {
		names[c.Name] = struct{}{}
	}

	for _, c := range sidecars {
		if _, ok := names[c.Name]; ok {
			log.Info("Wrong sidecar container name, it is skipped", "containerName", c.Name)
			continue
		}

		existing = append(existing, c)
	}

	return existing
}

func AddSidecarVolumes(log logr.Logger, existing, sidecarVolumes []corev1.Volume) []corev1.Volume {
	if len(sidecarVolumes) == 0 {
		return existing
	}

	names := make(map[string]struct{}, len(existing))
	for _, v := range existing {
		names[v.Name] = struct{}{}
	}

	for _, v := range sidecarVolumes {
		if _, ok := names[v.Name]; ok {
			log.Info("Wrong sidecar volume name, it is skipped", "volumeName", v.Name)
			continue
		}

		existing = append(existing, v)
	}

	return existing
}

func AddSidecarPVCs(log logr.Logger, existing, sidecarPVCs []corev1.PersistentVolumeClaim) []corev1.PersistentVolumeClaim {
	if len(sidecarPVCs) == 0 {
		return existing
	}

	names := make(map[string]struct{}, len(existing))
	for _, p := range existing {
		names[p.Name] = struct{}{}
	}

	for _, p := range sidecarPVCs {
		if _, ok := names[p.Name]; ok {
			log.Info("Wrong sidecar PVC name, it is skipped", "PVCName", p.Name)
			continue
		}

		existing = append(existing, p)
	}

	return existing
}

// ExtraPVCVolumes generates Kubernetes volumes from ExtraPVC configurations.
// Each ExtraPVC references an existing PersistentVolumeClaim by name.
func ExtraPVCVolumes(ctx context.Context, extraPVCs []ExtraPVC) []corev1.Volume {
	logger := log.FromContext(ctx)

	if len(extraPVCs) == 0 {
		return nil
	}

	volumes := make([]corev1.Volume, 0, len(extraPVCs))
	names := make(map[string]struct{}, len(extraPVCs))

	for _, epvc := range extraPVCs {
		if _, ok := names[epvc.Name]; ok {
			logger.Info("Duplicate extra PVC volume name, skipping", "volumeName", epvc.Name)
			continue
		}
		names[epvc.Name] = struct{}{}

		volumes = append(volumes, corev1.Volume{
			Name: epvc.Name,
			VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
					ClaimName: epvc.ClaimName,
					ReadOnly:  epvc.ReadOnly,
				},
			},
		})
	}

	return volumes
}

// ExtraPVCVolumeMounts generates volume mounts from ExtraPVC configurations.
func ExtraPVCVolumeMounts(ctx context.Context, extraPVCs []ExtraPVC) []corev1.VolumeMount {
	logger := log.FromContext(ctx)

	if len(extraPVCs) == 0 {
		return nil
	}

	mounts := make([]corev1.VolumeMount, 0, len(extraPVCs))
	names := make(map[string]struct{}, len(extraPVCs))

	for _, epvc := range extraPVCs {
		if _, ok := names[epvc.Name]; ok {
			logger.Info("Duplicate extra PVC volume mount name, skipping", "volumeName", epvc.Name)
			continue
		}
		names[epvc.Name] = struct{}{}

		mounts = append(mounts, corev1.VolumeMount{
			Name:      epvc.Name,
			MountPath: epvc.MountPath,
			SubPath:   epvc.SubPath,
			ReadOnly:  epvc.ReadOnly,
		})
	}

	return mounts
}

// validateExtraPVCs validates the extraPVCs configuration.
func validateExtraPVCs(extraPVCs []ExtraPVC) error {
	if len(extraPVCs) == 0 {
		return nil
	}

	names := make(map[string]struct{}, len(extraPVCs))
	claimNames := make(map[string]struct{}, len(extraPVCs))
	mountPaths := make(map[string]struct{}, len(extraPVCs))

	for _, epvc := range extraPVCs {
		if _, ok := names[epvc.Name]; ok {
			return errors.Errorf("extraPVC: duplicate volume name %s", epvc.Name)
		}
		names[epvc.Name] = struct{}{}

		if _, ok := mountPaths[epvc.MountPath]; ok {
			return errors.Errorf("extraPVC %s: duplicate mount path %s", epvc.Name, epvc.MountPath)
		}
		mountPaths[epvc.MountPath] = struct{}{}

		if _, ok := claimNames[epvc.ClaimName]; ok {
			return errors.Errorf("extraPVC %s: duplicate claim name %s", epvc.Name, epvc.ClaimName)
		}
		claimNames[epvc.ClaimName] = struct{}{}
	}

	return nil
}

func (cr *PerconaXtraDBCluster) ProxySQLUnreadyServiceNamespacedName() types.NamespacedName {
	return types.NamespacedName{
		Name:      cr.Name + "-proxysql-unready",
		Namespace: cr.Namespace,
	}
}

func (cr *PerconaXtraDBCluster) ProxySQLServiceNamespacedName() types.NamespacedName {
	return types.NamespacedName{
		Name:      cr.Name + "-proxysql",
		Namespace: cr.Namespace,
	}
}

func (cr *PerconaXtraDBCluster) HaproxyServiceNamespacedName() types.NamespacedName {
	return types.NamespacedName{
		Name:      cr.Name + "-haproxy",
		Namespace: cr.Namespace,
	}
}

func (cr *PerconaXtraDBCluster) HAProxyReplicasNamespacedName() types.NamespacedName {
	return types.NamespacedName{
		Name:      cr.Name + "-haproxy-replicas",
		Namespace: cr.Namespace,
	}
}

func (cr *PerconaXtraDBCluster) HAProxyEnabled() bool {
	return cr.Spec.HAProxy != nil && cr.Spec.HAProxy.Enabled
}

func (cr *PerconaXtraDBCluster) HAProxyReplicasServiceEnabled() bool {
	if cr.CompareVersionWith("1.14.0") < 0 {
		return *cr.Spec.HAProxy.ReplicasServiceEnabled
	}

	return cr.Spec.HAProxy.ExposeReplicas.ServiceExpose.Enabled
}

func (cr *PerconaXtraDBCluster) ProxySQLEnabled() bool {
	return cr.Spec.ProxySQL != nil && cr.Spec.ProxySQL.Enabled
}

func (s *PerconaXtraDBClusterStatus) ClusterStatus(inProgress, deleted bool) AppState {
	switch {
	case deleted || s.PXC.Status == AppStateStopping || s.ProxySQL.Status == AppStateStopping || s.HAProxy.Status == AppStateStopping:
		return AppStateStopping
	case s.PXC.Status == AppStatePaused, !inProgress && s.PXC.Status == AppStateReady && s.Host != "":
		if s.HAProxy.Status != "" && s.HAProxy.Status != s.PXC.Status {
			return s.HAProxy.Status
		}

		if s.ProxySQL.Status != "" && s.ProxySQL.Status != s.PXC.Status {
			return s.ProxySQL.Status
		}

		return s.PXC.Status
	default:
		return AppStateInit
	}
}

const maxStatusesQuantity = 20

func (s *PerconaXtraDBClusterStatus) AddCondition(c ClusterCondition) {
	if len(s.Conditions) == 0 {
		s.Conditions = append(s.Conditions, c)
		return
	}

	if s.Conditions[len(s.Conditions)-1].Type != c.Type {
		s.Conditions = append(s.Conditions, c)
	}

	if len(s.Conditions) > maxStatusesQuantity {
		s.Conditions = s.Conditions[len(s.Conditions)-maxStatusesQuantity:]
	}
}

// FindCondition finds the conditionType in conditions.
func (s *PerconaXtraDBClusterStatus) FindCondition(conditionType AppState) *ClusterCondition {
	for i := range s.Conditions {
		if s.Conditions[i].Type == conditionType {
			return &s.Conditions[i]
		}
	}

	return nil
}

func (cr *PerconaXtraDBCluster) CanBackup() error {
	if cr.Status.Status == AppStateReady {
		return nil
	}

	if !cr.Spec.Unsafe.BackupIfUnhealthy {
		return errors.Errorf("unsafe.backupIfUnhealthy must be true to run backup on cluster with status %s", cr.Status.Status)
	}

	if cr.Status.PXC.Ready < int32(1) {
		return errors.New("there are no ready PXC nodes")
	}

	return nil
}

func (cr *PerconaXtraDBCluster) PITREnabled() bool {
	return cr.Spec.Backup != nil && cr.Spec.Backup.PITR.Enabled
}

func (s *PerconaXtraDBClusterSpec) HAProxyEnabled() bool {
	return s.HAProxy != nil && s.HAProxy.Enabled
}

func (s *PerconaXtraDBClusterSpec) ProxySQLEnabled() bool {
	return s.ProxySQL != nil && s.ProxySQL.Enabled
}

const AnnotationPVCResizeInProgress = "percona.com/pvc-resize-in-progress"

func (cr *PerconaXtraDBCluster) PVCResizeInProgress() bool {
	_, ok := cr.Annotations[AnnotationPVCResizeInProgress]
	return ok
}

// IsReadOnly returns true if the cluster is configured as a replication
// replica (has replication channels with IsSource=false).
func (cr *PerconaXtraDBCluster) IsReadOnly() bool {
	channels := cr.Spec.PXC.ReplicationChannels
	if len(channels) < 1 {
		return false
	}

	for _, channel := range channels {
		if !channel.IsSource {
			return true
		}
	}

	return false
}
