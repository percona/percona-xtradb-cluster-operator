package server

import (
	"os/exec"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSanitizeCmd(t *testing.T) {
	cmd := exec.Command("xbcloud", "put",
		"--s3-bucket=bucket",
		"--s3-access-key=value1",
		"--s3-secret-key=value2",
		"--s3-session-token=value3",
		"--azure-access-key=value4",
		"--password=value5",
		"--encrypt-key=value6",
		"dest",
	)

	out := sanitizeCmd(cmd)

	assert.NotContains(t, out, "value")
	assert.Contains(t, out, "--s3-bucket=bucket")
	assert.Contains(t, out, "dest")
}
