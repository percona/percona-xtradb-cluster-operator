package pxc

import (
	"testing"

	"github.com/hashicorp/go-version"
	"github.com/stretchr/testify/assert"
)

func TestMonitorAuditAdminAnnotation(t *testing.T) {
	tests := []struct {
		name      string
		crVersion string
		mysql     string
		want      string
	}{
		{"8.4 keeps the 1.20.0 annotation", "1.20.0", "8.4.11-11.1", "grant-for-1.20.0-audit-admin"},
		{"8.4 at 1.21.0 keeps the 1.20.0 annotation", "1.21.0", "8.4.11-11.1", "grant-for-1.20.0-audit-admin"},
		{"8.0 at 1.21.0", "1.21.0", "8.0.46-37.1", "grant-for-1.21.0-audit-admin"},
		{"8.0 below 1.21.0", "1.20.0", "8.0.46-37.1", ""},
		{"5.7 at 1.21.0", "1.21.0", "5.7.44-31.65", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cr := newCR("c", "ns")
			cr.Spec.CRVersion = tt.crVersion
			assert.Equal(t, tt.want, monitorAuditAdminAnnotation(cr, version.Must(version.NewVersion(tt.mysql))))
		})
	}
}
