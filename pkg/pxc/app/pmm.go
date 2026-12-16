package app

import (
	"fmt"
	"reflect"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	api "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/naming"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/users"
)

// pmmConfigFile returns the path of the config file pmm-agent writes on startup.
// The file is placed directly in /tmp because pmm-agent doesn't create the parent directory.
func pmmConfigFile(cr *api.PerconaXtraDBCluster) string {
	if cr.CompareVersionWith("1.21.0") >= 0 {
		return "/tmp/pmm-agent.yaml"
	}
	return "/usr/local/percona/pmm/config/pmm-agent.yaml"
}

// pmmTmpVolumeRequired reports whether the PMM container needs a writable /tmp volume
// because it runs with a read-only root filesystem.
func pmmTmpVolumeRequired(cr *api.PerconaXtraDBCluster) bool {
	if cr.CompareVersionWith("1.21.0") < 0 {
		return false
	}
	sc := cr.Spec.PMM.ContainerSecurityContext
	return sc != nil && sc.ReadOnlyRootFilesystem != nil && *sc.ReadOnlyRootFilesystem
}

// AddPMMTmpVolume mounts a writable /tmp volume into the PMM container if it runs with
// a read-only root filesystem. It returns the pod volumes, including the PMM tmp volume.
// The volume is not shared with other containers because pmm-agent stores credentials in it.
func AddPMMTmpVolume(cr *api.PerconaXtraDBCluster, pmmC *corev1.Container, volumes []corev1.Volume) []corev1.Volume {
	if !pmmTmpVolumeRequired(cr) {
		return volumes
	}

	pmmC.VolumeMounts = append(pmmC.VolumeMounts, corev1.VolumeMount{
		Name:      naming.PMMTmpVolumeName,
		MountPath: "/tmp",
	})

	return append(volumes, GetTmpVolume(naming.PMMTmpVolumeName))
}

func PMMClient(cr *api.PerconaXtraDBCluster, secret *corev1.Secret, envVarsSecret *corev1.Secret) (corev1.Container, error) {
	if secret == nil {
		return corev1.Container{}, fmt.Errorf("secret is nil")
	}
	if envVarsSecret == nil {
		return corev1.Container{}, fmt.Errorf("envVarsSecret is nil")
	}

	pmmSpec := cr.Spec.PMM

	ports := []corev1.ContainerPort{{ContainerPort: 7777}}
	for i := 30100; i <= 30105; i++ {
		ports = append(ports, corev1.ContainerPort{ContainerPort: int32(i)})
	}

	clusterName := cr.Name
	if cr.Spec.PMM.CustomClusterName != "" {
		clusterName = cr.Spec.PMM.CustomClusterName
	}

	envs := []corev1.EnvVar{
		{
			Name: "POD_NAME",
			ValueFrom: &corev1.EnvVarSource{
				FieldRef: &corev1.ObjectFieldSelector{
					FieldPath: "metadata.name",
				},
			},
		},
		{
			Name: "POD_NAMESPACE",
			ValueFrom: &corev1.EnvVarSource{
				FieldRef: &corev1.ObjectFieldSelector{
					FieldPath: "metadata.namespace",
				},
			},
		},
		{
			Name:  "PMM_AGENT_SERVER_ADDRESS",
			Value: pmmSpec.ServerHost,
		},
		{
			Name:  "PMM_AGENT_SERVER_USERNAME",
			Value: "service_token",
		},
		{
			Name: "PMM_AGENT_SERVER_PASSWORD",
			ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: SecretKeySelector(secret.Name, users.PMMServerToken),
			},
		},
		{
			Name:  "PMM_AGENT_LISTEN_PORT",
			Value: "7777",
		},
		{
			Name:  "PMM_AGENT_PORTS_MIN",
			Value: "30100",
		},
		{
			Name:  "PMM_AGENT_PORTS_MAX",
			Value: "30105",
		},
		{
			Name:  "PMM_AGENT_CONFIG_FILE",
			Value: pmmConfigFile(cr),
		},
		{
			Name:  "PMM_AGENT_SERVER_INSECURE_TLS",
			Value: "1",
		},
		{
			Name:  "PMM_AGENT_LISTEN_ADDRESS",
			Value: "0.0.0.0",
		},
		{
			Name:  "PMM_AGENT_SETUP_METRICS_MODE",
			Value: "push",
		},
		{
			Name:  "PMM_AGENT_SETUP",
			Value: "1",
		},
		{
			Name:  "PMM_AGENT_SETUP_FORCE",
			Value: "1",
		},
		{
			Name:  "PMM_AGENT_SETUP_NODE_TYPE",
			Value: "container",
		},
		{
			Name:  "PMM_AGENT_SIDECAR",
			Value: "true",
		},
		{
			Name:  "PMM_AGENT_SIDECAR_SLEEP",
			Value: "5",
		},
		{
			Name:  "PMM_AGENT_PATHS_TEMPDIR",
			Value: "/tmp/pmm",
		},
		{
			Name:  "PMM_AGENT_PRERUN_SCRIPT",
			Value: "/var/lib/mysql/pmm-prerun.sh",
		},
		{
			Name:  "DB_CLUSTER",
			Value: naming.ComponentPXC,
		},
		{
			Name:  "DB_USER",
			Value: users.Monitor,
		},
		{
			Name: "DB_PASSWORD",
			ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: SecretKeySelector(secret.Name, users.Monitor),
			},
		},
		{
			Name:  "DB_HOST",
			Value: "localhost",
		},
		{
			Name:  "CLUSTER_NAME",
			Value: clusterName,
		},
	}

	pmmAgentSetupNodeName := "$(POD_NAMESPACE)-$(POD_NAME)"
	if len(envVarsSecret.Data["PMM_PREFIX"]) > 0 {
		pmmAgentSetupNodeName = "$(PMM_PREFIX)$(POD_NAMESPACE)-$(POD_NAME)"
	}
	envs = append(envs, corev1.EnvVar{
		Name:  "PMM_AGENT_SETUP_NODE_NAME",
		Value: pmmAgentSetupNodeName,
	})

	container := corev1.Container{
		Name:            "pmm-client",
		Image:           pmmSpec.Image,
		ImagePullPolicy: pmmSpec.ImagePullPolicy,
		Env:             envs,
		SecurityContext: pmmSpec.ContainerSecurityContext,
		Ports:           ports,
		Lifecycle: &corev1.Lifecycle{
			PreStop: &corev1.LifecycleHandler{
				Exec: &corev1.ExecAction{
					Command: []string{
						"bash",
						"-c",
						"pmm-admin unregister --force",
					},
				},
			},
		},
		LivenessProbe: &corev1.Probe{
			InitialDelaySeconds: 60,
			TimeoutSeconds:      5,
			PeriodSeconds:       10,
			ProbeHandler: corev1.ProbeHandler{
				HTTPGet: &corev1.HTTPGetAction{
					Port: intstr.FromInt32(7777),
					Path: "/local/Status",
				},
			},
		},
		VolumeMounts: []corev1.VolumeMount{
			{
				Name:      naming.BinVolumeName,
				MountPath: "/var/lib/mysql",
			},
		},
		Resources: pmmSpec.Resources,
	}

	if pmmSpec.LivenessProbe != nil {
		container.LivenessProbe = pmmSpec.LivenessProbe
		if reflect.DeepEqual(container.LivenessProbe.ProbeHandler, corev1.ProbeHandler{}) {
			container.LivenessProbe.ProbeHandler.HTTPGet = &corev1.HTTPGetAction{
				Port: intstr.FromInt32(7777),
				Path: "/local/Status",
			}
		}
	}

	if pmmSpec.ReadinessProbe != nil {
		container.ReadinessProbe = pmmSpec.ReadinessProbe
		if reflect.DeepEqual(container.ReadinessProbe.ProbeHandler, corev1.ProbeHandler{}) {
			container.ReadinessProbe.ProbeHandler.HTTPGet = &corev1.HTTPGetAction{
				Port: intstr.FromInt32(7777),
				Path: "/local/Status",
			}
		}
	}

	return container, nil
}
