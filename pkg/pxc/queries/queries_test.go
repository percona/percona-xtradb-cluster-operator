package queries

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGlobalVariableRejectsInvalidNames(t *testing.T) {
	var db Database

	for name, variable := range map[string]string{
		"injection":     "max_connections=1; DROP DATABASE mysql",
		"hyphen":        "max-connections",
		"empty":         "",
		"leading digit": "1max",
	} {
		t.Run(name, func(t *testing.T) {
			require.ErrorIs(t, db.SetGlobalVariable(variable, "1"), ErrInvalidVariableName)

			value, err := db.GlobalVariable(variable)
			require.ErrorIs(t, err, ErrInvalidVariableName)
			assert.Empty(t, value)
		})
	}
}
