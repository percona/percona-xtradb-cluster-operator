package autoconfig

import (
	"testing"

	mysqlcalc "github.com/Tusamarco/mysqloperatorcalculator/v2/calculator"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCalculate(t *testing.T) {
	valid := Request{Version: "8.4.7", CPUMillis: 2000, MemoryBytes: 4 << 30, LoadType: LoadTypeSomeWrites}

	tests := map[string]struct {
		modify     func(req *Request)
		check      func(t *testing.T, got map[string]string)
		wantErr    error
		wantErrMsg string
	}{
		"returns mysqld options only": {
			check: func(t *testing.T, got map[string]string) {
				assert.Contains(t, got, "innodb_buffer_pool_size")
				assert.Contains(t, got["wsrep-provider-options"], "gcache.size=")
				for _, name := range []string{"cpu", "memory", "timeoutSeconds"} {
					assert.NotContains(t, got, name)
				}
			},
		},
		"load type changes the result": {
			modify: func(req *Request) { req.LoadType = LoadTypeMostlyReads },
			check: func(t *testing.T, got map[string]string) {
				assert.Equal(t, "0", got["wsrep_sync_wait"])
			},
		},
		"version with a build suffix": {
			modify: func(req *Request) { req.Version = "8.4.7-7.1" },
			check: func(t *testing.T, got map[string]string) {
				assert.Contains(t, got, "innodb_buffer_pool_size")
			},
		},
		"version below the supported range": {
			modify:  func(req *Request) { req.Version = "8.0.32" },
			wantErr: ErrVersionUnsupported,
		},
		"version above the supported range": {
			modify:  func(req *Request) { req.Version = "12.0.0" },
			wantErr: ErrVersionUnsupported,
		},
		"no version": {
			modify:     func(req *Request) { req.Version = "" },
			wantErrMsg: `parse mysql version ""`,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			req := valid
			if tc.modify != nil {
				tc.modify(&req)
			}

			got, err := Calculate(req)
			switch {
			case tc.wantErr != nil:
				require.ErrorIs(t, err, tc.wantErr)
				assert.Nil(t, got)
				return
			case tc.wantErrMsg != "":
				require.ErrorContains(t, err, tc.wantErrMsg)
				assert.Nil(t, got)
				return
			}
			require.NoError(t, err)
			tc.check(t, got)
		})
	}
}

func TestParseVersionBounds(t *testing.T) {
	minVer := toVersion(mysqlcalc.MySQLMinSupported).String()
	maxVer := toVersion(mysqlcalc.MySQLMaxSupported).String()

	tests := map[string]struct {
		version string
		wantErr error
	}{
		"lowest supported":  {version: minVer},
		"highest supported": {version: maxVer},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := parseVersion(tc.version)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestLoadTypeCalculatorID(t *testing.T) {
	seen := make(map[int]LoadType)
	for _, lt := range []LoadType{LoadTypeSomeWrites, LoadTypeMostlyReads, LoadTypeEqualReadsWrites, LoadTypeHeavyWrites} {
		id := lt.calculatorID()
		assert.NotContains(t, seen, id, "%d maps to the same calculator load as %d", lt, seen[id])
		seen[id] = lt
	}
}
