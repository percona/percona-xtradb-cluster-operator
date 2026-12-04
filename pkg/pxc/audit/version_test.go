package audit

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestVersionSupported(t *testing.T) {
	tests := []struct {
		name    string
		version string
		want    bool
	}{
		{"first 8.0 release that replicates audit rules", "8.0.45-36.1", true},
		{"later 8.0 release", "8.0.46-37.1", true},
		{"8.0 floor without the build suffix", "8.0.45", true},
		{"last 8.0 release that does not replicate audit rules", "8.0.44-35.1", false},
		{"5.7", "5.7.44-31.65", false},
		{"first 8.4 release that replicates audit rules", "8.4.8-8.1", true},
		{"later 8.4 release", "8.4.11-11.1", true},
		{"8.4 floor without the build suffix", "8.4.8", true},
		{"last 8.4 release that does not replicate audit rules", "8.4.7-7.1", false},
		{"innovation release between 8.0 and 8.4", "8.3.0-1.1", false},
		{"first innovation release after 8.0", "8.1.0-1.1", false},
		{"9.x release that does not replicate audit rules", "9.4.0-1.1", false},
		{"series the operator does not run", "9.6.0-6.1", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := VersionSupported(tt.version)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestVersionSupported_UnknownVersionIsAnError(t *testing.T) {
	for _, version := range []string{"", "not-a-version"} {
		_, err := VersionSupported(version)
		assert.Error(t, err, "version %q", version)
	}
}
