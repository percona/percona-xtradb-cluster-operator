package pxc

import (
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/naming"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/queries"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/users"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/version"
)

func TestNewExposedPXCService(t *testing.T) {
	customAnnotations := map[string]string{
		"test-annotation": "value",
	}
	sourceRanges := []string{"192.168.0.0/16"}
	loadBalancerClass := "custom-lb-class"

	tests := map[string]struct {
		crVersion                  string
		serviceType                corev1.ServiceType
		externalTrafficPolicy      corev1.ServiceExternalTrafficPolicy
		expectedExternalPolicy     corev1.ServiceExternalTrafficPolicy
		expectedServiceType        corev1.ServiceType
		expectLoadBalancerClassSet bool
	}{
		"LoadBalancer with LB class on version >= 1.18.0": {
			crVersion:                  "1.18.0",
			serviceType:                corev1.ServiceTypeLoadBalancer,
			externalTrafficPolicy:      corev1.ServiceExternalTrafficPolicyTypeCluster,
			expectedExternalPolicy:     corev1.ServiceExternalTrafficPolicyTypeCluster,
			expectedServiceType:        corev1.ServiceTypeLoadBalancer,
			expectLoadBalancerClassSet: true,
		},
		"LoadBalancer without LB class on version < 1.18.0": {
			crVersion:              "1.17.0",
			serviceType:            corev1.ServiceTypeLoadBalancer,
			externalTrafficPolicy:  corev1.ServiceExternalTrafficPolicyTypeCluster,
			expectedExternalPolicy: corev1.ServiceExternalTrafficPolicyTypeCluster,
			expectedServiceType:    corev1.ServiceTypeLoadBalancer,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cr := &api.PerconaXtraDBCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "my-cluster",
					Namespace: "my-namespace",
				},
				Spec: api.PerconaXtraDBClusterSpec{
					CRVersion: tt.crVersion,
					PXC: &api.PXCSpec{
						Expose: api.ServiceExpose{
							Type:                     tt.serviceType,
							ExternalTrafficPolicy:    tt.externalTrafficPolicy,
							Annotations:              customAnnotations,
							LoadBalancerSourceRanges: sourceRanges,
							LoadBalancerClass:        &loadBalancerClass,
						},
					},
				},
			}

			svc := NewExposedPXCService("pxc-0", cr)

			assert.Equal(t, tt.expectedServiceType, svc.Spec.Type)
			assert.Equal(t, tt.expectedExternalPolicy, svc.Spec.ExternalTrafficPolicy)
			assert.Equal(t, customAnnotations, svc.Annotations)
			assert.Equal(t, sourceRanges, svc.Spec.LoadBalancerSourceRanges)

			if tt.expectLoadBalancerClassSet {
				require.NotNil(t, svc.Spec.LoadBalancerClass)
			} else {
				assert.Nil(t, svc.Spec.LoadBalancerClass)
			}
		})
	}
}

func TestNewExposedPXCServiceInternalTrafficPolicy(t *testing.T) {
	tests := map[string]struct {
		serviceType    corev1.ServiceType
		internalPolicy corev1.ServiceInternalTrafficPolicy
		expectedPolicy corev1.ServiceInternalTrafficPolicy
	}{
		"ClusterIP defaults to Cluster": {
			serviceType:    corev1.ServiceTypeClusterIP,
			expectedPolicy: corev1.ServiceInternalTrafficPolicyCluster,
		},
		"NodePort uses Local when configured": {
			serviceType:    corev1.ServiceTypeNodePort,
			internalPolicy: corev1.ServiceInternalTrafficPolicyLocal,
			expectedPolicy: corev1.ServiceInternalTrafficPolicyLocal,
		},
		"LoadBalancer falls back to Cluster for invalid value": {
			serviceType:    corev1.ServiceTypeLoadBalancer,
			internalPolicy: corev1.ServiceInternalTrafficPolicy("invalid"),
			expectedPolicy: corev1.ServiceInternalTrafficPolicyCluster,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cr := &api.PerconaXtraDBCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "my-cluster",
					Namespace: "my-namespace",
				},
				Spec: api.PerconaXtraDBClusterSpec{
					CRVersion: version.Version(),
					PXC: &api.PXCSpec{
						Expose: api.ServiceExpose{
							Type:                  tt.serviceType,
							InternalTrafficPolicy: tt.internalPolicy,
						},
					},
				},
			}

			svc := NewExposedPXCService("pxc-0", cr)

			require.NotNil(t, svc.Spec.InternalTrafficPolicy)
			assert.Equal(t, tt.expectedPolicy, *svc.Spec.InternalTrafficPolicy)
		})
	}
}

func TestSyncReplicationChannelPassword(t *testing.T) {
	errChannelDoesNotExist := &mysql.MySQLError{Number: 3074, Message: "Channel does not exist"}

	expectChannels := func(mock sqlmock.Sqlmock, channels ...string) {
		rows := sqlmock.NewRows([]string{"Channel_name"})
		for _, channel := range channels {
			rows.AddRow(channel)
		}
		mock.ExpectQuery("SELECT DISTINCT(Channel_name) from replication_asynchronous_connection_failover").WillReturnRows(rows)
	}
	expectPasswordChange := func(mock sqlmock.Sqlmock, channel string) {
		ok := sqlmock.NewResult(0, 0)
		mock.ExpectBegin()
		mock.ExpectExec("STOP REPLICA IO_THREAD FOR CHANNEL ?").WithArgs(channel).WillReturnResult(ok)
		mock.ExpectExec("CHANGE REPLICATION SOURCE TO SOURCE_PASSWORD=? FOR CHANNEL ?").WithArgs("pass", channel).WillReturnResult(ok)
		mock.ExpectExec("START REPLICA IO_THREAD FOR CHANNEL ?").WithArgs(channel).WillReturnResult(ok)
		mock.ExpectCommit()
	}
	expectPasswordChangeFailure := func(mock sqlmock.Sqlmock, channel string, err error) {
		mock.ExpectBegin()
		mock.ExpectExec("STOP REPLICA IO_THREAD FOR CHANNEL ?").WithArgs(channel).WillReturnError(err)
		mock.ExpectRollback()
	}

	outdated := map[string]string{naming.AnnotationReplicationChannelPassOutdated: "true"}

	tests := map[string]struct {
		annotations     map[string]string
		expectQueries   func(sqlmock.Sqlmock)
		wantErr         error
		wantAnnotations map[string]string
	}{
		"nothing to do if password is not outdated": {
			expectQueries: func(sqlmock.Sqlmock) {},
		},
		"password is changed for all channels": {
			annotations: outdated,
			expectQueries: func(mock sqlmock.Sqlmock) {
				expectChannels(mock, "ch1", "ch2")
				expectPasswordChange(mock, "ch1")
				expectPasswordChange(mock, "ch2")
			},
		},
		"channel which doesn't exist is skipped": {
			annotations: outdated,
			expectQueries: func(mock sqlmock.Sqlmock) {
				expectChannels(mock, "ch1", "ch2")
				expectPasswordChangeFailure(mock, "ch1", errChannelDoesNotExist)
				expectPasswordChange(mock, "ch2")
			},
		},
		"annotation is kept on failure": {
			annotations: outdated,
			expectQueries: func(mock sqlmock.Sqlmock) {
				expectChannels(mock, "ch1", "ch2")
				expectPasswordChangeFailure(mock, "ch1", errMySQLUnreachable)
			},
			wantErr:         errMySQLUnreachable,
			wantAnnotations: outdated,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			internalSecrets := newReplicaInternalSecret(users.Replication, "pass")
			internalSecrets.Annotations = tt.annotations
			r := buildFakeClient([]runtime.Object{internalSecrets})

			db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
			require.NoError(t, err)
			tt.expectQueries(mock)

			err = r.syncReplicationChannelPassword(t.Context(), queries.NewFromDB(db), internalSecrets)
			require.ErrorIs(t, err, tt.wantErr)

			require.NoError(t, mock.ExpectationsWereMet())

			got := &corev1.Secret{}
			require.NoError(t, r.client.Get(t.Context(), client.ObjectKeyFromObject(internalSecrets), got))
			assert.Equal(t, tt.wantAnnotations, got.Annotations)
		})
	}
}
