package pxcbackup

import (
	"testing"
	"time"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"

	api "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"
)

func TestWaitForPassword(t *testing.T) {
	start := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	cr := new(api.PerconaXtraDBClusterBackup)

	assert.True(t, waitForPassword(cr, start), "the first mismatch starts the wait")
	cond := meta.FindStatusCondition(cr.Status.Conditions, api.BackupConditionPasswordMismatch)
	require.NotNil(t, cond)
	assert.Equal(t, start, cond.LastTransitionTime.Time.UTC())

	assert.True(t, waitForPassword(cr, start.Add(passwordMismatchTimeout-time.Second)),
		"the backup keeps waiting until the timeout")
	assert.False(t, waitForPassword(cr, start.Add(passwordMismatchTimeout)),
		"the backup stops waiting at the timeout")

	cond = meta.FindStatusCondition(cr.Status.Conditions, api.BackupConditionPasswordMismatch)
	require.NotNil(t, cond)
	assert.Equal(t, start, cond.LastTransitionTime.Time.UTC(), "later mismatches don't restart the wait")
}

func TestRetryBackupJob(t *testing.T) {
	start := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	late := start.Add(passwordMismatchTimeout)
	mismatch := errors.Wrap(errPasswordMismatch, "ask the sidecar")

	t.Run("a new backup gives up after the timeout", func(t *testing.T) {
		cr := new(api.PerconaXtraDBClusterBackup)

		retry, err := retryBackupJob(cr, mismatch, start)
		assert.True(t, retry)
		assert.ErrorIs(t, err, errPasswordMismatch)

		retry, err = retryBackupJob(cr, mismatch, late)
		assert.False(t, retry)
		assert.ErrorIs(t, err, errPasswordMismatch)
		assert.Contains(t, err.Error(), "delete this backup and create a new one")
	})

	t.Run("a running backup is never failed for it", func(t *testing.T) {
		cr := new(api.PerconaXtraDBClusterBackup)
		cr.Status.State = api.BackupRunning

		retry, _ := retryBackupJob(cr, mismatch, start)
		assert.True(t, retry)
		retry, _ = retryBackupJob(cr, mismatch, late)
		assert.True(t, retry)
	})

	t.Run("the wait starts over once the password matches", func(t *testing.T) {
		cr := new(api.PerconaXtraDBClusterBackup)

		retry, _ := retryBackupJob(cr, mismatch, start)
		require.True(t, retry)

		retry, err := retryBackupJob(cr, errors.Wrap(errTransient, "sidecar restarting"), start.Add(time.Minute))
		assert.True(t, retry)
		assert.ErrorIs(t, err, errTransient)
		assert.Nil(t, meta.FindStatusCondition(cr.Status.Conditions, api.BackupConditionPasswordMismatch))

		retry, _ = retryBackupJob(cr, mismatch, late)
		assert.True(t, retry, "a new mismatch gets the full wait")
	})

	t.Run("other errors fail the backup", func(t *testing.T) {
		cr := new(api.PerconaXtraDBClusterBackup)

		retry, _ := retryBackupJob(cr, mismatch, start)
		require.True(t, retry)

		refusal := errors.New("read backup-my.cnf: no such object")
		retry, err := retryBackupJob(cr, refusal, start.Add(time.Minute))
		assert.False(t, retry)
		assert.Equal(t, refusal, err)
		assert.Nil(t, meta.FindStatusCondition(cr.Status.Conditions, api.BackupConditionPasswordMismatch))
	})
}
