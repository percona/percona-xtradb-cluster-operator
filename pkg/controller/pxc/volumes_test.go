package pxc

import (
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/percona/percona-xtradb-cluster-operator/pkg/apis"
	pxcv1 "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/naming"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/app/config"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/app/statefulset"
)

func TestReconcilePersistentVolumes(t *testing.T) {
	tests := []struct {
		name                string
		requested           string
		configured          string
		actual              string
		resizeInProgress    bool
		volumeExpansion     bool
		expectSTSDeleted    bool
		expectResizeCleared bool
		expectErrContains   string
		expectCRStorage     string
	}{
		{
			name:                "finishes resize when pvc exceeds requested size",
			requested:           "1200Mi",
			configured:          "1200Mi",
			actual:              "6G",
			resizeInProgress:    true,
			expectSTSDeleted:    true,
			expectResizeCleared: true,
		},
		{
			name:             "deletes statefulset when requested matches actual but template differs",
			requested:        "1200Mi",
			configured:       "6G",
			actual:           "1200Mi",
			expectSTSDeleted: true,
		},
		{
			name:             "deletes statefulset when actual exceeds requested and template is lower",
			requested:        "1200Mi",
			configured:       "1Gi",
			actual:           "6G",
			expectSTSDeleted: true,
		},
		{
			name:       "does nothing when requested configured and actual sizes are aligned",
			requested:  "1200Mi",
			configured: "1200Mi",
			actual:     "1200Mi",
		},
		{
			name:       "does nothing when requested and configured sizes are aligned",
			requested:  "1200Mi",
			configured: "1200Mi",
			actual:     "6G",
		},
		{
			name:              "rejects shrink when configured is higher than requested and actual is higher than requested",
			requested:         "1200Mi",
			configured:        "2Gi",
			actual:            "6G",
			volumeExpansion:   true,
			expectErrContains: "requested storage (1200Mi) is less than actual storage (6G)",
			expectCRStorage:   "2Gi",
		},
		{
			name:             "deletes statefulset when pvc already matches increased request but template is stale",
			requested:        "2Gi",
			configured:       "1200Mi",
			actual:           "2Gi",
			expectSTSDeleted: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requested := resource.MustParse(tt.requested)
			configured := resource.MustParse(tt.configured)
			actual := resource.MustParse(tt.actual)

			cr, err := readDefaultCR("some-cluster", "ns")
			require.NoError(t, err)

			cr.Spec.PXC.Size = 1
			cr.Spec.PXC.VolumeSpec.PersistentVolumeClaim.Resources.Requests = corev1.ResourceList{
				corev1.ResourceStorage: requested,
			}
			cr.Spec.StorageScaling = &pxcv1.StorageScalingSpec{
				EnableVolumeScaling: tt.volumeExpansion,
			}
			if tt.resizeInProgress {
				cr.Annotations = map[string]string{
					pxcv1.AnnotationPVCResizeInProgress: time.Now().Add(-time.Minute).Format(time.RFC3339),
				}
			}

			sts := statefulset.NewNode(cr).StatefulSet()
			sts.Spec.VolumeClaimTemplates = []corev1.PersistentVolumeClaim{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: naming.DataVolumeName,
					},
					Spec: corev1.PersistentVolumeClaimSpec{
						Resources: corev1.VolumeResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceStorage: configured,
							},
						},
					},
				},
			}

			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      sts.Name + "-0",
					Namespace: cr.Namespace,
					Labels:    naming.LabelsPXC(cr),
				},
			}
			pvc := &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      naming.DataVolumeName + "-" + sts.Name + "-0",
					Namespace: cr.Namespace,
					Labels:    naming.LabelsPXC(cr),
				},
				Spec: corev1.PersistentVolumeClaimSpec{
					Resources: corev1.VolumeResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceStorage: actual,
						},
					},
				},
				Status: corev1.PersistentVolumeClaimStatus{
					Capacity: corev1.ResourceList{
						corev1.ResourceStorage: actual,
					},
				},
			}

			s := runtime.NewScheme()
			require.NoError(t, clientgoscheme.AddToScheme(s))
			require.NoError(t, apis.AddToScheme(s))

			r := &ReconcilePerconaXtraDBCluster{
				client: fake.NewClientBuilder().WithScheme(s).WithRuntimeObjects(cr, sts, pod, pvc).Build(),
				scheme: s,
			}

			stsRecreated, err := r.reconcilePersistentVolumes(t.Context(), cr)
			if tt.expectErrContains != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectErrContains)
			} else if tt.expectSTSDeleted {
				require.NoError(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.expectSTSDeleted, stsRecreated)

			fetchedSTS := &appsv1.StatefulSet{}
			err = r.client.Get(t.Context(), client.ObjectKeyFromObject(sts), fetchedSTS)
			if tt.expectSTSDeleted {
				assert.Error(t, err)
				assert.True(t, client.IgnoreNotFound(err) == nil)
			} else {
				assert.NoError(t, err)
			}

			fetchedCR := &pxcv1.PerconaXtraDBCluster{}
			err = r.client.Get(t.Context(), client.ObjectKeyFromObject(cr), fetchedCR)
			require.NoError(t, err)
			if tt.expectResizeCleared {
				assert.NotContains(t, fetchedCR.GetAnnotations(), pxcv1.AnnotationPVCResizeInProgress)
			}
			if tt.expectCRStorage != "" {
				expected := resource.MustParse(tt.expectCRStorage)
				assert.Equal(t, expected, fetchedCR.Spec.PXC.VolumeSpec.PersistentVolumeClaim.Resources.Requests[corev1.ResourceStorage])
			}
		})
	}
}

func TestReconcilePersistentVolumesWarnsAboutInconsistentPVCSizes(t *testing.T) {
	const (
		namespace   = "test-ns"
		clusterName = "test-cluster"
	)

	tests := map[string]struct {
		resizeInProgress          bool
		volumeExternalAutoscaling bool
		enableVolumeScaling       bool
		expectWarning             bool
	}{
		"warns when PVC capacities differ with external autoscaling disabled and volume scaling enabled": {
			volumeExternalAutoscaling: false,
			enableVolumeScaling:       true,
			expectWarning:             true,
		},
		"warns when PVC capacities differ with external autoscaling disabled and volume scaling disabled": {
			volumeExternalAutoscaling: false,
			enableVolumeScaling:       false,
			expectWarning:             true,
		},
		"does not warn when external autoscaling is enabled and volume scaling is enabled": {
			volumeExternalAutoscaling: true,
			enableVolumeScaling:       true,
			expectWarning:             false,
		},
		"does not warn when external autoscaling is enabled and volume scaling is disabled": {
			volumeExternalAutoscaling: true,
			enableVolumeScaling:       false,
			expectWarning:             false,
		},
		"does not warn while operator PVC resize is in progress": {
			resizeInProgress:          true,
			volumeExternalAutoscaling: false,
			enableVolumeScaling:       true,
			expectWarning:             false,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()

			cr, err := readDefaultCR(clusterName, namespace)
			require.NoError(t, err)
			cr.Spec.PXC.Size = 3
			cr.Spec.StorageScaling = &pxcv1.StorageScalingSpec{
				VolumeExternalAutoscaling: tt.volumeExternalAutoscaling,
				EnableVolumeScaling:       tt.enableVolumeScaling,
			}
			cr.Spec.PXC.VolumeSpec.PersistentVolumeClaim.Resources.Requests = corev1.ResourceList{
				corev1.ResourceStorage: resource.MustParse("1200Mi"),
			}
			if tt.resizeInProgress {
				cr.Annotations = map[string]string{
					pxcv1.AnnotationPVCResizeInProgress: time.Now().Add(-time.Minute).Format(time.RFC3339),
				}
			}

			sts := statefulset.NewNode(cr).StatefulSet()
			sts.Spec.VolumeClaimTemplates = []corev1.PersistentVolumeClaim{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: naming.DataVolumeName,
					},
					Spec: corev1.PersistentVolumeClaimSpec{
						Resources: corev1.VolumeResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceStorage: resource.MustParse("1200Mi"),
							},
						},
					},
				},
			}

			objects := []client.Object{cr, sts}
			for i, size := range []string{"3Gi", "2Gi", "2Gi"} {
				podName := sts.Name + "-" + strconv.Itoa(i)
				objects = append(
					objects,
					&corev1.Pod{
						ObjectMeta: metav1.ObjectMeta{
							Name:      podName,
							Namespace: namespace,
							Labels:    naming.LabelsPXC(cr),
						},
					},
					&corev1.PersistentVolumeClaim{
						ObjectMeta: metav1.ObjectMeta{
							Name:      naming.DataVolumeName + "-" + podName,
							Namespace: namespace,
							Labels:    naming.LabelsPXC(cr),
						},
						Status: corev1.PersistentVolumeClaimStatus{
							Capacity: corev1.ResourceList{
								corev1.ResourceStorage: resource.MustParse(size),
							},
						},
					},
				)
			}

			scheme := runtime.NewScheme()
			require.NoError(t, clientgoscheme.AddToScheme(scheme))
			require.NoError(t, apis.AddToScheme(scheme))

			recorder := record.NewFakeRecorder(1)
			r := &ReconcilePerconaXtraDBCluster{
				client: fake.NewClientBuilder().
					WithScheme(scheme).
					WithObjects(objects...).
					Build(),
				scheme:   scheme,
				recorder: recorder,
			}

			_, err = r.reconcilePersistentVolumes(ctx, cr)
			require.NoError(t, err)

			if tt.expectWarning {
				select {
				case event := <-recorder.Events:
					assert.Contains(t, event, corev1.EventTypeWarning)
					assert.Contains(t, event, naming.EventPVCStorageSizeMismatch)
				case <-time.After(time.Second):
					t.Fatal("expected PVC size mismatch warning event")
				}
				return
			}

			select {
			case event := <-recorder.Events:
				t.Fatalf("expected no warning event, got %q", event)
			default:
			}
		})
	}
}

func TestReconcilePersistentVolumesVolumeExternalAutoscaling(t *testing.T) {
	const (
		namespace      = "test-ns"
		clusterName    = "test-cluster"
		configuredSize = "1Gi"
		requestedSize  = "2Gi"
	)

	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, apis.AddToScheme(scheme))

	labels := naming.LabelsPXC(&pxcv1.PerconaXtraDBCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      clusterName,
			Namespace: namespace,
		},
	})

	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      clusterName + "-pxc",
			Namespace: namespace,
		},
		Spec: appsv1.StatefulSetSpec{
			VolumeClaimTemplates: []corev1.PersistentVolumeClaim{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: naming.DataVolumeName,
					},
					Spec: corev1.PersistentVolumeClaimSpec{
						Resources: corev1.VolumeResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceStorage: resource.MustParse(configuredSize),
							},
						},
					},
				},
			},
		},
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster-pxc-0",
			Namespace: namespace,
			Labels:    labels,
		},
	}

	cr := &pxcv1.PerconaXtraDBCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      clusterName,
			Namespace: namespace,
		},
		Spec: pxcv1.PerconaXtraDBClusterSpec{
			PXC: &pxcv1.PXCSpec{
				PodSpec: &pxcv1.PodSpec{
					Size: 1,
					VolumeSpec: &pxcv1.VolumeSpec{
						PersistentVolumeClaim: &corev1.PersistentVolumeClaimSpec{
							Resources: corev1.VolumeResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceStorage: resource.MustParse(requestedSize),
								},
							},
						},
					},
				},
			},
		},
	}

	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      naming.DataVolumeName + "-test-cluster-pxc-0",
			Namespace: namespace,
			Labels:    labels,
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceStorage: resource.MustParse(configuredSize),
				},
			},
		},
		Status: corev1.PersistentVolumeClaimStatus{
			Capacity: corev1.ResourceList{
				corev1.ResourceStorage: resource.MustParse(configuredSize),
			},
		},
	}

	tests := map[string]struct {
		volumeExternalAutoscaling bool
		volumeExpansionEnabled    bool
		expectRequestedSize       string
		expectPVCSize             string
		expectResizeAnnotation    bool
	}{
		"external autoscaling enabled, volume expansion enabled": {
			volumeExternalAutoscaling: true,
			volumeExpansionEnabled:    true,
			expectRequestedSize:       requestedSize,
			expectPVCSize:             configuredSize,
			expectResizeAnnotation:    false,
		},
		"external autoscaling enabled, volume expansion disabled": {
			volumeExternalAutoscaling: true,
			volumeExpansionEnabled:    false,
			expectRequestedSize:       requestedSize,
			expectPVCSize:             configuredSize,
			expectResizeAnnotation:    false,
		},
		"external autoscaling disabled, volume expansion enabled": {
			volumeExternalAutoscaling: false,
			volumeExpansionEnabled:    true,
			expectRequestedSize:       requestedSize,
			expectPVCSize:             requestedSize,
			expectResizeAnnotation:    true,
		},
		"external autoscaling disabled, volume expansion disabled": {
			volumeExternalAutoscaling: false,
			volumeExpansionEnabled:    false,
			expectRequestedSize:       configuredSize,
			expectPVCSize:             configuredSize,
			expectResizeAnnotation:    false,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()

			cr := cr.DeepCopy()
			pvc := pvc.DeepCopy()

			cr.Spec.StorageScaling = &pxcv1.StorageScalingSpec{
				VolumeExternalAutoscaling: tt.volumeExternalAutoscaling,
				EnableVolumeScaling:       tt.volumeExpansionEnabled,
			}

			cl := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(cr, sts, pvc, pod).
				Build()

			r := &ReconcilePerconaXtraDBCluster{
				client:  cl,
				scheme:  scheme,
				lockers: newLockStore(),
			}

			_, err := r.reconcilePersistentVolumes(ctx, cr)
			require.NoError(t, err)

			gotCR := new(pxcv1.PerconaXtraDBCluster)
			require.NoError(t, cl.Get(ctx, client.ObjectKeyFromObject(cr), gotCR))
			assert.Equal(t, tt.expectResizeAnnotation, gotCR.PVCResizeInProgress())

			requestedSize := cr.Spec.PXC.VolumeSpec.PersistentVolumeClaim.Resources.Requests[corev1.ResourceStorage]
			assert.Zero(
				t,
				requestedSize.Cmp(resource.MustParse(tt.expectRequestedSize)),
			)

			gotPVC := new(corev1.PersistentVolumeClaim)
			require.NoError(t, cl.Get(ctx, client.ObjectKeyFromObject(pvc), gotPVC))
			pvcSize := gotPVC.Spec.Resources.Requests[corev1.ResourceStorage]
			assert.Zero(
				t,
				pvcSize.Cmp(resource.MustParse(tt.expectPVCSize)),
			)
		})
	}
}

func TestDataVolumeCapacity(t *testing.T) {
	pvc := func(name, capacity string) client.Object {
		cr := newMySQLConfigCR()
		claim := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: cr.Namespace, Labels: naming.LabelsPXC(cr)},
		}
		if capacity != "" {
			claim.Status.Capacity = corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(capacity)}
		}
		return claim
	}
	claimSpec := &pxcv1.VolumeSpec{PersistentVolumeClaim: &corev1.PersistentVolumeClaimSpec{
		Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("6G")}},
	}}

	tests := map[string]struct {
		volumeSpec *pxcv1.VolumeSpec
		objs       []client.Object
		want       int64
	}{
		"no volume spec": {},
		"host path": {
			volumeSpec: &pxcv1.VolumeSpec{HostPath: &corev1.HostPathVolumeSource{Path: "/data"}},
		},
		"empty dir without a limit": {
			volumeSpec: &pxcv1.VolumeSpec{EmptyDir: &corev1.EmptyDirVolumeSource{}},
		},
		"empty dir with a limit": {
			volumeSpec: &pxcv1.VolumeSpec{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: new(resource.MustParse("1G"))}},
			want:       1_000_000_000,
		},
		"claims not bound yet": {
			volumeSpec: claimSpec,
			objs:       []client.Object{pvc("datadir-cluster1-pxc-0", "")},
			want:       6_000_000_000,
		},
		"resize in progress counts the requested size": {
			volumeSpec: &pxcv1.VolumeSpec{PersistentVolumeClaim: &corev1.PersistentVolumeClaimSpec{
				Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("20G")}},
			}},
			objs: []client.Object{pvc("datadir-cluster1-pxc-0", "10G"), pvc("datadir-cluster1-pxc-1", "20G")},
			want: 20_000_000_000,
		},
		"smallest datadir claim": {
			volumeSpec: claimSpec,
			objs: []client.Object{
				pvc("datadir-cluster1-pxc-0", "10G"),
				pvc("datadir-cluster1-pxc-1", "8G"),
				pvc("extra-cluster1-pxc-0", "1G"),
			},
			want: 8_000_000_000,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cr := newMySQLConfigCR()
			cr.Spec.PXC.VolumeSpec = tc.volumeSpec
			r := newConfigReconciler(t, append([]client.Object{cr}, tc.objs...)...)

			got, err := r.dataVolumeCapacity(t.Context(), cr)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestDeleteStatefulSetForVolumeTemplateStashesRecord(t *testing.T) {
	cr := newMySQLConfigCR()
	sts := newMySQLConfigSts(cr, config.MySQLdConfig{"max_connections": "100"})
	r := newConfigReconciler(t, cr, sts)

	require.NoError(t, r.deleteStatefulSetForVolumeTemplate(t.Context(), cr, sts))

	err := r.client.Get(t.Context(), client.ObjectKeyFromObject(sts), new(appsv1.StatefulSet))
	require.True(t, k8serrors.IsNotFound(err), "statefulset must be deleted, got %v", err)

	gotCR := new(pxcv1.PerconaXtraDBCluster)
	require.NoError(t, r.client.Get(t.Context(), client.ObjectKeyFromObject(cr), gotCR))
	assert.Equal(t, sts.Annotations[lastAppliedMySQLConfigAnnotation], gotCR.Annotations[lastAppliedMySQLConfigAnnotation])

	require.NoError(t, r.deleteStatefulSetForVolumeTemplate(t.Context(), cr, sts), "already deleted")
}

func TestDeleteStatefulSetForVolumeTemplateClientErrors(t *testing.T) {
	tests := map[string]struct {
		funcs      interceptor.Funcs
		wantErrMsg string
	}{
		"stash the record": {
			funcs: interceptor.Funcs{
				Patch:  failPatch[*pxcv1.PerconaXtraDBCluster](),
				Update: failUpdate[*pxcv1.PerconaXtraDBCluster](),
			},
			wantErrMsg: "stash applied mysql config of statefulset/cluster1-pxc",
		},
		"delete the statefulset": {
			funcs:      interceptor.Funcs{Delete: failDelete[*appsv1.StatefulSet]()},
			wantErrMsg: "delete statefulset/cluster1-pxc",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cr := newMySQLConfigCR()
			sts := newMySQLConfigSts(cr, config.MySQLdConfig{"max_connections": "100"})
			r := newConfigReconcilerWithFuncs(t, tc.funcs, cr, sts)

			err := r.deleteStatefulSetForVolumeTemplate(t.Context(), cr, sts)
			require.ErrorIs(t, err, errAPI)
			assert.ErrorContains(t, err, tc.wantErrMsg)
		})
	}
}

func TestDataVolumeCapacityListError(t *testing.T) {
	cr := newMySQLConfigCR()
	cr.Spec.PXC.VolumeSpec = &pxcv1.VolumeSpec{PersistentVolumeClaim: &corev1.PersistentVolumeClaimSpec{}}
	r := newConfigReconcilerWithFuncs(t, interceptor.Funcs{List: failList[*corev1.PersistentVolumeClaimList]()}, cr)

	got, err := r.dataVolumeCapacity(t.Context(), cr)
	require.ErrorIs(t, err, errAPI)
	assert.ErrorContains(t, err, "list PVCs")
	assert.Zero(t, got)
}
