package pxc

import (
	"testing"

	"github.com/stretchr/testify/assert"

	api "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/users"
)

func TestXtrabackupGrants(t *testing.T) {
	tests := map[string]struct {
		crVersion string
		want      []string
	}{
		"1.15.0 keeps legacy grants": {
			crVersion: "1.15.0",
			want:      users.XtrabackupLegacyGrants(),
		},
		"1.20.0 keeps legacy grants": {
			crVersion: "1.20.0",
			want:      users.XtrabackupLegacyGrants(),
		},
		"1.21.0 uses reduced grants": {
			crVersion: "1.21.0",
			want:      users.XtrabackupGrants(),
		},
		"1.22.0 uses reduced grants": {
			crVersion: "1.22.0",
			want:      users.XtrabackupGrants(),
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cr := &api.PerconaXtraDBCluster{Spec: api.PerconaXtraDBClusterSpec{CRVersion: tt.crVersion}}
			assert.Equal(t, tt.want, xtrabackupGrants(cr))
		})
	}
}
