package mailimport

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestImportContinuesAfterAFolderCannotBeCreated(t *testing.T) {
	t.Parallel()
	source := newFakeSource()
	source.addFolder("INBOX")
	source.addMessage("INBOX", "a")
	destination := newFakeDestination()
	destination.createErr = errors.New("NO [CANNOT] folder name not allowed")

	report, err := runImport(t, source, destination, newTestState(t), Options{})

	require.NoError(t, err, "one bad folder does not stop the run")
	assert.True(t, report.HasFailures())
	assert.Contains(t, report.Folders[0].Error, "create destination folder")
	assert.Empty(t, destination.stored)
}

func TestImportStopsWhenCreatingAFolderIsThrottledPastTheBackoff(t *testing.T) {
	t.Parallel()
	source := newFakeSource()
	source.addFolder("INBOX")
	source.addMessage("INBOX", "a")
	destination := newFakeDestination()
	destination.createErr = throttled()

	_, err := runImport(t, source, destination, newTestState(t), Options{Clock: newFakeClock().clock()})

	var transient *TransientError
	require.ErrorAs(t, err, &transient)
}
