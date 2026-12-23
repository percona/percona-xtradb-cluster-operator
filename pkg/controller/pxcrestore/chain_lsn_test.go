package pxcrestore

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	api "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/features"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/naming"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/app/statefulset"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/users"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/xtrabackup"
	xbscapi "github.com/percona/percona-xtradb-cluster-operator/pkg/xtrabackup/api"
)

// chainSidecar stands in for the xtrabackup sidecar. It answers GetBackupInfo
// from infos, keyed by destination, or fails every call with err.
type chainSidecar struct {
	infos    map[string]*xbscapi.BackupInfo
	err      error
	requests []*xbscapi.GetBackupInfoRequest
}

func (s *chainSidecar) GetBackupInfo(_ context.Context, in *xbscapi.GetBackupInfoRequest, _ ...grpc.CallOption) (*xbscapi.BackupInfo, error) {
	s.requests = append(s.requests, in)
	if s.err != nil {
		return nil, s.err
	}
	info, ok := s.infos[in.GetBackupConfig().GetDestination()]
	if !ok {
		return nil, status.Errorf(codes.Unknown, "read xtrabackup_checkpoints from %s: not found", in.GetBackupConfig().GetDestination())
	}
	return info, nil
}

func TestValidateIncrementalChainLSNs(t *testing.T) {
	const (
		namespace = "namespace"
		baseName  = "c1-2026-11-03-10:00:00-full"
		incr1     = "c1-2026-11-03-11:00:00-incr"
		incr2     = "c1-2026-11-03-12:00:00-incr"
		incr3     = "c1-2026-11-03-13:00:00-incr"
	)
	basePath := "pfx/" + baseName
	incrPath := func(leaf string) string { return "pfx/" + baseName + ".incr/" + leaf }
	lsns := func(from, to string) *xbscapi.BackupInfo { return &xbscapi.BackupInfo{FromLsn: from, ToLsn: to} }

	// The chain as it should be: each backup starts where the one before ended.
	continuous := map[string]*xbscapi.BackupInfo{
		basePath:        lsns("0", "100"),
		incrPath(incr1): lsns("100", "200"),
		incrPath(incr2): lsns("200", "300"),
		incrPath(incr3): lsns("300", "400"),
	}
	chainOf := func(leaves ...string) *api.RestoreIncrementalChain {
		chain := &api.RestoreIncrementalChain{Base: api.PXCBackupDestination("s3://my-bucket/" + basePath)}
		for _, leaf := range leaves {
			chain.Incrementals = append(chain.Incrementals, incrPath(leaf))
		}
		return chain
	}
	fullChain := chainOf(incr1, incr2, incr3)

	cluster := &api.PerconaXtraDBCluster{ObjectMeta: metav1.ObjectMeta{Name: "c1", Namespace: namespace}}

	pxcPod := func(sidecarRunning bool) *corev1.Pod {
		state := corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}}
		if sidecarRunning {
			state = corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
		}
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "c1-pxc-0", Namespace: namespace, Labels: statefulset.NewNode(cluster).Labels()},
			Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
				{Name: "pxc", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}},
				{Name: xtrabackupSidecarContainer, State: state},
			}},
		}
	}

	restoreArgs := []string{"--encrypt=AES256", "--encrypt-key-file=/etc/restore-key"}

	const xtrabackupPassword = "xb-pass"
	internalSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: naming.InternalSecretName(cluster), Namespace: namespace},
		Data:       map[string][]byte{users.Xtrabackup: []byte(xtrabackupPassword)},
	}

	tests := map[string]struct {
		gateDisabled bool
		pods         []runtime.Object
		chain        *api.RestoreIncrementalChain
		sidecar      *chainSidecar
		// wantAsked are the destinations the sidecar must be asked about, in
		// order; nil means it must not be asked at all.
		wantAsked []string
		wantErr   string
	}{
		"a continuous chain passes, read with the restore's options and without mysqld": {
			pods:      []runtime.Object{pxcPod(true)},
			chain:     fullChain,
			sidecar:   &chainSidecar{infos: continuous},
			wantAsked: []string{basePath, incrPath(incr1), incrPath(incr2), incrPath(incr3)},
		},
		"a missing middle incremental is refused": {
			pods: []runtime.Object{pxcPod(true)},
			// incr2 is gone, so the chain resolved to base, incr1, incr3.
			chain:     chainOf(incr1, incr3),
			sidecar:   &chainSidecar{infos: continuous},
			wantAsked: []string{basePath, incrPath(incr1), incrPath(incr3)},
			wantErr: "incremental backup " + incrPath(incr3) + " starts at LSN 300, but " + incrPath(incr1) +
				" before it in the chain ends at LSN 200: a backup between them is missing or incomplete",
		},
		"a backup the sidecar cannot read is refused": {
			pods:      []runtime.Object{pxcPod(true)},
			chain:     fullChain,
			sidecar:   &chainSidecar{err: status.Error(codes.Unknown, "xbstream failed: decryption failed")},
			wantAsked: []string{basePath},
			wantErr:   "read backup info of " + basePath,
		},
		"an unreachable sidecar skips the check": {
			pods:      []runtime.Object{pxcPod(true)},
			chain:     fullChain,
			sidecar:   &chainSidecar{err: status.Error(codes.Unavailable, "connection refused")},
			wantAsked: []string{basePath},
		},
		"a sidecar too old to answer skips the check": {
			pods:      []runtime.Object{pxcPod(true)},
			chain:     fullChain,
			sidecar:   &chainSidecar{err: status.Error(codes.Unimplemented, "unknown method GetBackupInfo")},
			wantAsked: []string{basePath},
		},
		"no running sidecar skips the check": {
			pods:    []runtime.Object{pxcPod(false)},
			chain:   fullChain,
			sidecar: &chainSidecar{infos: continuous},
		},
		"no PXC pods at all skips the check": {
			chain:   fullChain,
			sidecar: &chainSidecar{infos: continuous},
		},
		"the sidecar feature gate off skips the check": {
			gateDisabled: true,
			pods:         []runtime.Object{pxcPod(true)},
			chain:        fullChain,
			sidecar:      &chainSidecar{infos: continuous},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			gate := features.NewGate()
			if !tt.gateDisabled {
				require.NoError(t, gate.Set(string(features.XtrabackupSidecar)+"=true"))
			}
			ctx := features.NewContextWithGate(t.Context(), gate)

			bcp := &api.PerconaXtraDBClusterBackup{
				ObjectMeta: metav1.ObjectMeta{Name: "target-backup", Namespace: namespace},
				Spec:       api.PXCBackupSpec{PXCCluster: "c1", StorageName: "s3-us-west"},
				Status: api.PXCBackupStatus{
					State:       api.BackupSucceeded,
					Type:        api.BackupTypeIncremental,
					Destination: api.PXCBackupDestination("s3://my-bucket/" + incrPath(incr3)),
					S3:          &api.BackupStorageS3Spec{CredentialsSecret: "s3-secret"},
				},
			}

			var dialed, passwords []string
			opts := &restorerOptions{
				cr: &api.PerconaXtraDBClusterRestore{
					ObjectMeta: metav1.ObjectMeta{Name: "r", Namespace: namespace},
					Spec: api.PerconaXtraDBClusterRestoreSpec{
						ContainerOptions: &api.BackupContainerOptions{Args: api.BackupContainerArgs{Xtrabackup: restoreArgs}},
					},
				},
				bcp:       bcp,
				cluster:   cluster,
				k8sClient: buildFakeClient(append(tt.pods, bcp, internalSecret)...),
				newXtrabackupClient: func(_ context.Context, host, password string) (xtrabackup.Client, func() error, error) {
					dialed = append(dialed, host)
					passwords = append(passwords, password)
					return tt.sidecar, func() error { return nil }, nil
				},
			}

			err := opts.validateIncrementalChainLSNs(ctx, tt.chain)

			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
			} else {
				require.NoError(t, err)
			}

			var asked []string
			for _, req := range tt.sidecar.requests {
				asked = append(asked, req.GetBackupConfig().GetDestination())
				assert.True(t, req.GetSkipNodeServerUuid(), "mysqld may be down on a cluster being restored")
				assert.Equal(t, restoreArgs, req.GetBackupConfig().GetContainerOptions().GetArgs().GetXtrabackup(),
					"the chain must be read with the options the restore job will use")
			}
			assert.Equal(t, tt.wantAsked, asked)

			if tt.wantAsked != nil {
				assert.Equal(t, []string{"c1-pxc-0.c1-pxc." + namespace}, dialed)
				assert.Equal(t, []string{xtrabackupPassword}, passwords)
			}
		})
	}
}
