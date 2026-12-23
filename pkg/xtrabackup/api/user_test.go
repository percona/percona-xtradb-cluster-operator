package api

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestEncodeUser(t *testing.T) {
	value := EncodeUser("xtrabackup", "p:ä#1")

	assert.Regexp(t, "^[0-9a-f]{64}$", value)
	assert.Equal(t, value, EncodeUser("xtrabackup", "p:ä#1"))
	assert.NotEqual(t, value, EncodeUser("xtrabackup", "p:ä#2"))
	assert.NotEqual(t, value, EncodeUser("monitor", "p:ä#1"))
}
