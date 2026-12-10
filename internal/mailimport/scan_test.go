package mailimport

import (
	"bytes"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// addInfectedMessage adds a message whose body is the EICAR test file.
func (f *fakeSource) addInfectedMessage(folder string) uint32 {
	const messageID = "virus"
	uid := f.addMessage(folder, messageID)
	index := int(uid) - 1
	body := rawMessage(messageID, eicarTestString)
	f.messages[folder][index].body = body
	f.messages[folder][index].meta.Size = int64(len(body))
	return uid
}

func TestImportScansEveryMessageBeforeAppending(t *testing.T) {
	t.Parallel()
	source := newFakeSource()
	source.addFolder("INBOX")
	source.addMessage("INBOX", "a")
	source.addMessage("INBOX", "b")
	scanner := &fakeScanner{}

	report, err := runImportScanned(t, scanner, source, newFakeDestination(), newTestState(t), Options{})

	require.NoError(t, err)
	assert.Equal(t, 2, scanner.calls)
	assert.Equal(t, 2, report.Totals().Copied)
	assert.Empty(t, report.Totals().Infected)
	assert.Empty(t, report.Totals().Unscanned)
}

func TestImportSkipsAndReportsInfectedMessages(t *testing.T) {
	t.Parallel()
	source := newFakeSource()
	source.addFolder("INBOX")
	source.addMessage("INBOX", "clean-before")
	virusUID := source.addInfectedMessage("INBOX")
	source.addMessage("INBOX", "clean-after")
	destination := newFakeDestination()
	state := newTestState(t)

	report, err := runImportScanned(t, &fakeScanner{}, source, destination, state, Options{})

	require.NoError(t, err)
	assert.Equal(t, []string{"clean-before", "clean-after"}, destination.storedIDs("INBOX"), "the infected message is never appended")
	assert.Equal(t, []InfectedMessage{{UID: virusUID, Signature: eicarSignature}}, report.Folders[0].Infected)
	assert.False(t, report.HasFailures(), "an infected message is skipped, not a failure")
	progress, _ := state.Progress(testSource, "INBOX")
	assert.Equal(t, []InfectedMessage{{UID: virusUID, Signature: eicarSignature}}, progress.Infected, "the state records it")

	var text bytes.Buffer
	report.Write(&text)
	assert.Contains(t, text.String(), "INFECTED, not copied: UID 2 (Eicar-Test-Signature)")
	assert.Contains(t, text.String(), "2 copied (")
	assert.Contains(t, text.String(), "1 infected (not copied)")
}

func TestImportDoesNotTreatAnInfectedMessageAsImportedForGmailLabels(t *testing.T) {
	t.Parallel()
	source := newFakeSource()
	source.addFolder("INBOX")
	source.addFolder("[Gmail]/All Mail", `\All`)
	source.addInfectedMessage("INBOX")
	source.addInfectedMessage("[Gmail]/All Mail")
	destination := newFakeDestination()
	scanner := &fakeScanner{}

	report, err := runImportScanned(t, scanner, source, destination, newTestState(t), Options{})

	require.NoError(t, err)
	assert.Empty(t, destination.stored, "no copy of the message is appended from any label")
	assert.Equal(t, 2, scanner.calls, "each folder's copy is scanned on its own")
	assert.Len(t, report.Totals().Infected, 2)
}

func TestImportResumesAfterAnInfectedMessageWithoutScanningItAgain(t *testing.T) {
	t.Parallel()
	source := newFakeSource()
	source.addFolder("INBOX")
	source.addInfectedMessage("INBOX")
	source.addMessage("INBOX", "a")
	destination := newFakeDestination()
	state := newTestState(t)
	_, err := runImportScanned(t, &fakeScanner{}, source, destination, state, Options{})
	require.NoError(t, err)

	source.addMessage("INBOX", "b")
	reloaded, err := OpenState(state.path)
	require.NoError(t, err)
	scanner := &fakeScanner{}
	report, err := runImportScanned(t, scanner, source, destination, reloaded, Options{})

	require.NoError(t, err)
	assert.Equal(t, 1, scanner.calls, "only the new message is scanned")
	assert.Equal(t, []string{"a", "b"}, destination.storedIDs("INBOX"))
	assert.Empty(t, report.Totals().Infected, "this run met no infected message")
	progress, _ := reloaded.Progress(testSource, "INBOX")
	assert.Equal(t, []InfectedMessage{{UID: 1, Signature: eicarSignature}}, progress.Infected, "the earlier finding is kept")
}

func TestImportFailsClosedWhenTheScanIsUnavailable(t *testing.T) {
	t.Parallel()
	source := newFakeSource()
	source.addFolder("INBOX")
	source.addMessage("INBOX", "a")
	source.addMessage("INBOX", "b")
	destination := newFakeDestination()
	state := newTestState(t)

	report, err := runImportScanned(t, &fakeScanner{unavailable: true}, source, destination, state, Options{})

	require.ErrorIs(t, err, ErrScanUnavailable)
	assert.Contains(t, err.Error(), "--allow-unscanned", "the error says what to do")
	assert.Empty(t, destination.stored, "nothing unscanned is copied")
	assert.True(t, report.HasFailures())
	progress, _ := state.Progress(testSource, "INBOX")
	assert.Zero(t, progress.LastUID, "the message is not marked as handled")

	// Once the scan works again, the same state continues from the start.
	report, err = runImportScanned(t, &fakeScanner{}, source, destination, state, Options{})
	require.NoError(t, err)
	assert.Equal(t, []string{"a", "b"}, destination.storedIDs("INBOX"))
	assert.Equal(t, 2, report.Totals().Copied)
}

func TestImportFailsClosedWithoutAScanner(t *testing.T) {
	t.Parallel()
	source := newFakeSource()
	source.addFolder("INBOX")
	source.addMessage("INBOX", "a")
	destination := newFakeDestination()

	_, err := runImportScanned(t, nil, source, destination, newTestState(t), Options{})

	require.ErrorIs(t, err, ErrScanUnavailable)
	assert.Empty(t, destination.stored)
}

func TestImportAllowUnscannedCopiesAndReportsLoudly(t *testing.T) {
	t.Parallel()
	source := newFakeSource()
	source.addFolder("INBOX")
	source.addMessage("INBOX", "a")
	source.addMessage("INBOX", "b")
	destination := newFakeDestination()

	report, err := runImportScanned(t, &fakeScanner{unavailable: true}, source, destination, newTestState(t), Options{AllowUnscanned: true})

	require.NoError(t, err)
	assert.Equal(t, []string{"a", "b"}, destination.storedIDs("INBOX"))
	assert.Equal(t, []uint32{1, 2}, report.Folders[0].Unscanned)
	var text bytes.Buffer
	report.Write(&text)
	assert.Contains(t, text.String(), "UNSCANNED, copied anyway: UID 1")
	assert.Contains(t, text.String(), "WARNING: 2 messages were copied WITHOUT a malware scan")
}

func TestImportAllowUnscannedWithoutAScannerCopiesEverything(t *testing.T) {
	t.Parallel()
	source := newFakeSource()
	source.addFolder("INBOX")
	source.addMessage("INBOX", "a")
	destination := newFakeDestination()

	report, err := runImportScanned(t, nil, source, destination, newTestState(t), Options{AllowUnscanned: true})

	require.NoError(t, err)
	assert.Len(t, report.Totals().Unscanned, 1)
	assert.Equal(t, []string{"a"}, destination.storedIDs("INBOX"))
}

func TestImportAllowUnscannedStillSkipsInfectedMessages(t *testing.T) {
	t.Parallel()
	source := newFakeSource()
	source.addFolder("INBOX")
	source.addInfectedMessage("INBOX")
	destination := newFakeDestination()

	report, err := runImportScanned(t, &fakeScanner{}, source, destination, newTestState(t), Options{AllowUnscanned: true})

	require.NoError(t, err)
	assert.Empty(t, destination.stored)
	assert.Len(t, report.Totals().Infected, 1)
}

func TestImportRetriesAThrottledScan(t *testing.T) {
	t.Parallel()
	source := newFakeSource()
	source.addFolder("INBOX")
	source.addMessage("INBOX", "a")
	destination := newFakeDestination()
	scanner := &fakeScanner{errors: []error{throttled()}}
	clock := newFakeClock()

	report, err := runImportScanned(t, scanner, source, destination, newTestState(t), Options{Clock: clock.clock()})

	require.NoError(t, err)
	assert.Equal(t, 2, scanner.calls)
	assert.Len(t, clock.sleeps, 1, "it waited before the second try")
	assert.Equal(t, 1, report.Totals().Copied)
}

func TestImportFailsOneMessageWhenTheCoreRefusesToScanIt(t *testing.T) {
	t.Parallel()
	source := newFakeSource()
	source.addFolder("INBOX")
	source.addMessage("INBOX", "refused")
	source.addMessage("INBOX", "b")
	destination := newFakeDestination()
	scanner := &fakeScanner{errors: []error{errors.New("the Mail Core refused to scan the message")}}

	report, err := runImportScanned(t, scanner, source, destination, newTestState(t), Options{})

	require.NoError(t, err, "a refused message does not stop the run")
	assert.Equal(t, []string{"b"}, destination.storedIDs("INBOX"))
	require.Len(t, report.Folders[0].Failed, 1)
	assert.Contains(t, report.Folders[0].Failed[0].Reason, "refused to scan")
}

func TestImportDryRunDoesNotScanAndSaysSo(t *testing.T) {
	t.Parallel()
	source := newFakeSource()
	source.addFolder("INBOX")
	source.addInfectedMessage("INBOX")
	scanner := &fakeScanner{}

	report, err := runImportScanned(t, scanner, source, newFakeDestination(), newTestState(t), Options{DryRun: true})

	require.NoError(t, err)
	assert.Zero(t, scanner.calls)
	var text bytes.Buffer
	report.Write(&text)
	assert.Contains(t, text.String(), "1 to copy")
	assert.Contains(t, text.String(), "each message copied is scanned for malware first")
}

func TestStateKeepsInfectedMessagesAcrossReloads(t *testing.T) {
	t.Parallel()
	state := newTestState(t)
	state.SetProgress(testSource, "INBOX", FolderProgress{
		UIDValidity: 1, LastUID: 5, Infected: []InfectedMessage{{UID: 3, Signature: eicarSignature}},
	})
	require.NoError(t, state.Save())

	reloaded, err := OpenState(state.path)

	require.NoError(t, err)
	progress, found := reloaded.Progress(testSource, "INBOX")
	require.True(t, found)
	assert.Equal(t, []InfectedMessage{{UID: 3, Signature: eicarSignature}}, progress.Infected)
}
