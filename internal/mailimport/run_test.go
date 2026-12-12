package mailimport

import (
	"bytes"
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func throttled() error {
	return &TransientError{Err: errors.New("NO [THROTTLED] slow down"), Throttled: true}
}

func TestImportCopiesMessagesWithFlagsAndDates(t *testing.T) {
	t.Parallel()
	source := newFakeSource()
	source.addFolder("INBOX")
	source.addFolder("Sent Items")
	source.addMessage("INBOX", "a", `\Seen`, `\Flagged`, `\Deleted`, "$Forwarded")
	source.addMessage("INBOX", "b", `\Answered`, `\Draft`)
	source.addMessage("Sent Items", "c")
	destination := newFakeDestination(FolderInfo{Name: "INBOX", Delimiter: '/'})

	report, err := runImport(t, source, destination, newTestState(t), Options{})

	require.NoError(t, err)
	assert.False(t, report.HasFailures())
	assert.Equal(t, []string{"a", "b"}, destination.storedIDs("INBOX"))
	assert.Equal(t, []string{"c"}, destination.storedIDs("Sent"), "Sent Items maps to the canonical Sent folder")
	assert.Equal(t, []string{"Sent"}, destination.created, "INBOX exists; Sent is created")

	first, second := destination.stored["INBOX"][0], destination.stored["INBOX"][1]
	assert.Equal(t, []string{`\Seen`, `\Flagged`}, first.Flags, "\\Deleted and keywords are not copied")
	assert.Equal(t, []string{`\Answered`, `\Draft`}, second.Flags)
	assert.True(t, first.InternalDate.Equal(time.Date(2025, 3, 1, 12, 0, 0, 0, time.UTC)), "INTERNALDATE is preserved")
	assert.True(t, second.InternalDate.Equal(time.Date(2025, 3, 2, 12, 0, 0, 0, time.UTC)))
	assert.Equal(t, rawMessage("a", "body of a"), first.Body, "the message is copied byte for byte")
	assert.Equal(t, 3, report.Totals().Copied)
}

func TestImportSavesProgressAfterEveryMessage(t *testing.T) {
	t.Parallel()
	source := newFakeSource()
	source.addFolder("INBOX")
	source.addMessage("INBOX", "a")
	source.addMessage("INBOX", "b")
	state := newTestState(t)

	_, err := runImport(t, source, newFakeDestination(), state, Options{})
	require.NoError(t, err)

	progress, found := state.Progress(testSource, "INBOX")
	require.True(t, found)
	assert.Equal(t, uint32(2), progress.LastUID)
	assert.Equal(t, uint32(1), progress.UIDValidity)
	info, err := os.Stat(state.path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

func TestImportResumesAfterAnInterruption(t *testing.T) {
	t.Parallel()
	source := newFakeSource()
	source.addFolder("INBOX")
	for _, id := range []string{"a", "b", "c", "d"} {
		source.addMessage("INBOX", id)
	}
	destination := newFakeDestination()
	state := newTestState(t)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	source.afterFetch = func(fetches int) {
		if fetches == 2 {
			cancel() // Ctrl-C after the second message
		}
	}
	first := New(source, destination, &fakeScanner{}, state, Options{Source: testSource, MaxMessageBytes: DefaultMaxMessageBytes})
	report, err := first.Run(ctx)
	require.ErrorIs(t, err, context.Canceled)
	assert.True(t, report.HasFailures(), "an interrupted folder is reported")
	assert.Equal(t, []string{"a", "b"}, destination.storedIDs("INBOX"))

	// A new process reads the saved state and continues after UID 2.
	reloaded, err := OpenState(state.path)
	require.NoError(t, err)
	source.afterFetch = nil
	fetchesBefore := source.fetchCount
	report, err = runImport(t, source, destination, reloaded, Options{})

	require.NoError(t, err)
	assert.Equal(t, []string{"a", "b", "c", "d"}, destination.storedIDs("INBOX"), "no message is copied twice")
	assert.Equal(t, 2, source.fetchCount-fetchesBefore, "only the remaining messages are fetched")
	assert.Equal(t, 2, report.Totals().Copied)
}

func TestImportResumeChecksTheMessageThatMayHaveBeenStoredBeforeACrash(t *testing.T) {
	t.Parallel()
	source := newFakeSource()
	source.addFolder("INBOX")
	source.addMessage("INBOX", "a")
	source.addMessage("INBOX", "b")
	source.addMessage("INBOX", "c")
	destination := newFakeDestination()
	// The previous run stored "b" and crashed before saving that it did.
	destination.stored["INBOX"] = []AppendMessage{{Body: rawMessage("a", "")}, {Body: rawMessage("b", "")}}
	state := newTestState(t)
	state.SetProgress(testSource, "INBOX", FolderProgress{UIDValidity: 1, LastUID: 1})

	report, err := runImport(t, source, destination, state, Options{})

	require.NoError(t, err)
	assert.Equal(t, []string{"a", "b", "c"}, destination.storedIDs("INBOX"))
	assert.Equal(t, 1, report.Totals().Duplicates, "b was found at the destination")
	assert.Equal(t, 1, report.Totals().Copied)
}

func TestImportRestartsAFolderWhenUIDValidityChangesAndDedupes(t *testing.T) {
	t.Parallel()
	source := newFakeSource()
	source.addFolder("INBOX")
	// The server renumbered the folder: the same mail has new UIDs.
	source.validity["INBOX"] = 2
	for _, id := range []string{"a", "b", "c", "d"} {
		source.addMessage("INBOX", id)
	}
	destination := newFakeDestination()
	destination.stored["INBOX"] = []AppendMessage{{Body: rawMessage("a", "")}, {Body: rawMessage("b", "")}, {Body: rawMessage("c", "")}}
	state := newTestState(t)
	state.SetProgress(testSource, "INBOX", FolderProgress{UIDValidity: 1, LastUID: 3})

	report, err := runImport(t, source, destination, state, Options{})

	require.NoError(t, err)
	assert.Equal(t, []string{"a", "b", "c", "d"}, destination.storedIDs("INBOX"), "only d is new")
	folder := report.Folders[0]
	assert.True(t, folder.UIDValidityReset)
	assert.Equal(t, 3, folder.Duplicates)
	assert.Equal(t, 1, folder.Copied)
	progress, _ := state.Progress(testSource, "INBOX")
	assert.Equal(t, FolderProgress{UIDValidity: 2, LastUID: 4}, progress, "the folder is keyed to the new UIDVALIDITY and the dedupe flag is cleared")

	var text bytes.Buffer
	report.Write(&text)
	assert.Contains(t, text.String(), "UIDVALIDITY changed")
}

func TestImportKeepsDedupingWhenARestartedFolderIsInterrupted(t *testing.T) {
	t.Parallel()
	source := newFakeSource()
	source.addFolder("INBOX")
	source.validity["INBOX"] = 2
	source.addMessage("INBOX", "a")
	source.addMessage("INBOX", "b")
	source.addMessage("INBOX", "c")
	destination := newFakeDestination()
	destination.stored["INBOX"] = []AppendMessage{{Body: rawMessage("a", "")}}
	state := newTestState(t)
	state.SetProgress(testSource, "INBOX", FolderProgress{UIDValidity: 1, LastUID: 1})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	source.afterFetch = func(int) { cancel() }
	_, err := New(source, destination, &fakeScanner{}, state, Options{Source: testSource, MaxMessageBytes: DefaultMaxMessageBytes}).Run(ctx)
	require.ErrorIs(t, err, context.Canceled)
	progress, _ := state.Progress(testSource, "INBOX")
	assert.True(t, progress.DedupeByMessageID, "the flag survives the interruption")
	assert.Equal(t, []string{"a", "b"}, destination.storedIDs("INBOX"))

	source.afterFetch = nil
	_, err = runImport(t, source, destination, state, Options{})
	require.NoError(t, err)
	assert.Equal(t, []string{"a", "b", "c"}, destination.storedIDs("INBOX"), "b was not copied twice")
}

func TestImportSkipsAndReportsOversizeMessages(t *testing.T) {
	t.Parallel()
	source := newFakeSource()
	source.addFolder("INBOX")
	source.addMessage("INBOX", "small")
	bigUID := source.addMessage("INBOX", "big")
	source.messages["INBOX"][bigUID-1].meta.Size = 30 << 20
	destination := newFakeDestination()
	state := newTestState(t)

	report, err := runImport(t, source, destination, state, Options{})

	require.NoError(t, err)
	assert.Equal(t, []string{"small"}, destination.storedIDs("INBOX"))
	assert.False(t, report.HasFailures(), "a skipped message is not a failure")
	assert.Equal(t, []OversizeMessage{{UID: bigUID, Size: 30 << 20}}, report.Folders[0].Oversize)
	assert.Equal(t, 1, source.fetchCount, "an oversize message is not downloaded")
	progress, _ := state.Progress(testSource, "INBOX")
	assert.Equal(t, bigUID, progress.LastUID, "it is not retried on the next run")

	var text bytes.Buffer
	report.Write(&text)
	assert.Contains(t, text.String(), "too large: UID 2 (30.0 MiB)")
}

func TestImportEnforcesTheSizeCapOnTheRealSize(t *testing.T) {
	t.Parallel()
	source := newFakeSource()
	source.addFolder("INBOX")
	source.addMessage("INBOX", "liar")
	source.messages["INBOX"][0].meta.Size = 1 // the server under-reports the size
	destination := newFakeDestination()

	report, err := runImport(t, source, destination, newTestState(t), Options{MaxMessageBytes: 10})

	require.NoError(t, err)
	assert.Empty(t, destination.stored["INBOX"])
	assert.Len(t, report.Folders[0].Oversize, 1)
	assert.Empty(t, report.Folders[0].Failed, "counted once, as too large")
}

func TestImportPacesMessagesAndBytes(t *testing.T) {
	t.Parallel()
	source := newFakeSource()
	source.addFolder("INBOX")
	for _, id := range []string{"a", "b", "c"} {
		source.addMessage("INBOX", id)
	}
	size := float64(source.messages["INBOX"][0].meta.Size)
	fake := newFakeClock()

	_, err := runImport(t, source, newFakeDestination(), newTestState(t), Options{
		MessagesPerSecond: 2,
		BytesPerSecond:    int64(size), // one message per second by size
		Clock:             fake.clock(),
	})

	require.NoError(t, err)
	// After the first message, each wait covers the slower of the two limits:
	// 500 ms for the message rate, then the byte limiter's remaining 500 ms,
	// then a full second of bytes.
	assert.Equal(t, []time.Duration{500 * time.Millisecond, 500 * time.Millisecond, time.Second}, fake.sleeps)
}

func TestImportMessageRateAlone(t *testing.T) {
	t.Parallel()
	source := newFakeSource()
	source.addFolder("INBOX")
	for _, id := range []string{"a", "b", "c"} {
		source.addMessage("INBOX", id)
	}
	fake := newFakeClock()

	_, err := runImport(t, source, newFakeDestination(), newTestState(t), Options{MessagesPerSecond: 2, Clock: fake.clock()})

	require.NoError(t, err)
	assert.Equal(t, []time.Duration{500 * time.Millisecond, 500 * time.Millisecond}, fake.sleeps)
}

func TestImportBacksOffWhenThrottledAndRetries(t *testing.T) {
	t.Parallel()
	source := newFakeSource()
	source.addFolder("INBOX")
	uid := source.addMessage("INBOX", "a")
	source.fetchErrors[uid] = []error{throttled(), throttled()}
	destination := newFakeDestination()
	fake := newFakeClock()
	var progress bytes.Buffer

	report, err := runImport(t, source, destination, newTestState(t), Options{Clock: fake.clock(), Progress: &progress})

	require.NoError(t, err)
	assert.Equal(t, []string{"a"}, destination.storedIDs("INBOX"))
	assert.Equal(t, []time.Duration{2 * time.Second, 4 * time.Second}, fake.sleeps)
	assert.Contains(t, progress.String(), "server asked to slow down; retrying in 2s")
	assert.False(t, report.HasFailures())
}

func TestImportBackoffAlsoCoversListingAndAppend(t *testing.T) {
	t.Parallel()
	source := newFakeSource()
	source.addFolder("INBOX")
	source.addMessage("INBOX", "a")
	destination := newFakeDestination()
	destination.appendErrors = []error{&TransientError{Err: errors.New("BYE")}}
	fake := newFakeClock()
	var progress bytes.Buffer

	_, err := runImport(t, source, destination, newTestState(t), Options{Clock: fake.clock(), Progress: &progress})

	require.NoError(t, err)
	assert.Equal(t, []string{"a"}, destination.storedIDs("INBOX"))
	assert.Contains(t, progress.String(), "connection problem; retrying")
}

func TestImportDoesNotDuplicateAMessageStoredBeforeTheConnectionBroke(t *testing.T) {
	t.Parallel()
	source := newFakeSource()
	source.addFolder("INBOX")
	source.addMessage("INBOX", "a")
	destination := newFakeDestination()
	destination.appendErrors = []error{&TransientError{Err: errors.New("connection reset")}}
	destination.storeBeforeFailing = true

	report, err := runImport(t, source, destination, newTestState(t), Options{Clock: newFakeClock().clock()})

	require.NoError(t, err)
	assert.Equal(t, []string{"a"}, destination.storedIDs("INBOX"), "the retry saw it was already stored")
	assert.Equal(t, 1, destination.appendCalls)
	assert.Equal(t, 1, report.Totals().Copied)
}

func TestImportGivesUpWhenThrottlingOutlastsTheBackoff(t *testing.T) {
	t.Parallel()
	source := newFakeSource()
	source.addFolder("INBOX")
	source.addFolder("Sent")
	uid := source.addMessage("INBOX", "a")
	source.addMessage("Sent", "b")
	source.fetchErrors[uid] = []error{throttled(), throttled(), throttled(), throttled(), throttled(), throttled(), throttled()}
	state := newTestState(t)

	report, err := runImport(t, source, newFakeDestination(), state, Options{Clock: newFakeClock().clock()})

	var transient *TransientError
	require.ErrorAs(t, err, &transient)
	require.Len(t, report.Folders, 1, "the run stops instead of hammering the server with the next folder")
	assert.True(t, report.HasFailures())
	progress, _ := state.Progress(testSource, "INBOX")
	assert.Equal(t, uint32(0), progress.LastUID, "nothing is marked as copied")
}

func TestImportReportsFailedMessagesAndRetriesThemNextRun(t *testing.T) {
	t.Parallel()
	source := newFakeSource()
	source.addFolder("INBOX")
	for _, id := range []string{"a", "b", "c"} {
		source.addMessage("INBOX", id)
	}
	destination := newFakeDestination()
	destination.appendErrors = []error{nil, errors.New("NO [OVERQUOTA] mailbox full")}
	state := newTestState(t)

	report, err := runImport(t, source, destination, state, Options{})

	require.NoError(t, err)
	assert.True(t, report.HasFailures())
	assert.Equal(t, []string{"a", "c"}, destination.storedIDs("INBOX"))
	require.Len(t, report.Folders[0].Failed, 1)
	assert.Equal(t, uint32(2), report.Folders[0].Failed[0].UID)
	progress, _ := state.Progress(testSource, "INBOX")
	assert.Equal(t, FolderProgress{UIDValidity: 1, LastUID: 3, FailedUIDs: []uint32{2}}, progress)

	var text bytes.Buffer
	report.Write(&text)
	assert.Contains(t, text.String(), "failed: UID 2: append")

	// Next run: the failed message is retried; the others are not touched.
	second, err := runImport(t, source, destination, state, Options{})
	require.NoError(t, err)
	assert.False(t, second.HasFailures())
	assert.Equal(t, []string{"a", "c", "b"}, destination.storedIDs("INBOX"))
	progress, _ = state.Progress(testSource, "INBOX")
	assert.Empty(t, progress.FailedUIDs)
}

func TestImportReportsAFailedFetchAndContinues(t *testing.T) {
	t.Parallel()
	source := newFakeSource()
	source.addFolder("INBOX")
	badUID := source.addMessage("INBOX", "a")
	source.addMessage("INBOX", "b")
	source.fetchErrors[badUID] = []error{errors.New("NO message expunged")}
	destination := newFakeDestination()

	report, err := runImport(t, source, destination, newTestState(t), Options{})

	require.NoError(t, err)
	assert.Equal(t, []string{"b"}, destination.storedIDs("INBOX"))
	assert.Contains(t, report.Folders[0].Failed[0].Reason, "fetch")
}

func TestImportContinuesAfterAFolderThatCannotBeOpened(t *testing.T) {
	t.Parallel()
	source := newFakeSource()
	source.addFolder("INBOX")
	source.addFolder("Broken")
	source.addMessage("INBOX", "a")
	source.selectErrors["Broken"] = errors.New("NO [NONEXISTENT] no such mailbox")
	destination := newFakeDestination()

	report, err := runImport(t, source, destination, newTestState(t), Options{})

	require.NoError(t, err)
	assert.True(t, report.HasFailures())
	assert.Equal(t, []string{"a"}, destination.storedIDs("INBOX"))
	var broken FolderReport
	for _, folder := range report.Folders {
		if folder.Source == "Broken" {
			broken = folder
		}
	}
	assert.Contains(t, broken.Error, "select")

	var text bytes.Buffer
	report.Write(&text)
	assert.Contains(t, text.String(), "Broken -> Broken: FAILED")
}

func TestImportStopsWhenTheSourceCannotBeListed(t *testing.T) {
	t.Parallel()
	source := newFakeSource()
	source.listErr = errors.New("NO [AUTHENTICATIONFAILED] invalid credentials")

	_, err := runImport(t, source, newFakeDestination(), newTestState(t), Options{})

	require.ErrorContains(t, err, "list source folders")
}

func TestImportStopsWhenTheDestinationCannotBeListed(t *testing.T) {
	t.Parallel()
	source := newFakeSource()
	source.addFolder("INBOX")
	destination := newFakeDestination()
	destination.listErr = errors.New("NO [AUTHENTICATIONFAILED]")

	_, err := runImport(t, source, destination, newTestState(t), Options{})

	require.ErrorContains(t, err, "list destination folders")
}

func TestImportDryRunCountsAndChangesNothing(t *testing.T) {
	t.Parallel()
	source := newFakeSource()
	source.addFolder("INBOX")
	source.addFolder("Sent Items")
	source.addFolder("Shared", `\Noselect`)
	source.addMessage("INBOX", "a")
	source.addMessage("INBOX", "b")
	source.addMessage("Sent Items", "c")
	bigUID := source.addMessage("Sent Items", "d")
	source.messages["Sent Items"][bigUID-1].meta.Size = 40 << 20
	destination := newFakeDestination()
	state := newTestState(t)

	report, err := runImport(t, source, destination, state, Options{DryRun: true})

	require.NoError(t, err)
	assert.Empty(t, destination.stored)
	assert.Empty(t, destination.created)
	assert.Zero(t, destination.appendCalls)
	assert.Zero(t, source.fetchCount, "a dry run downloads no message")
	assert.NoFileExists(t, state.path)
	assert.False(t, report.HasFailures())
	totals := report.Totals()
	assert.Equal(t, 3, totals.Pending)
	assert.Len(t, totals.Oversize, 1)

	var text bytes.Buffer
	report.Write(&text)
	out := text.String()
	assert.Contains(t, out, "Dry run (nothing was copied)")
	assert.Contains(t, out, "INBOX -> INBOX: 2 to copy")
	assert.Contains(t, out, "Sent Items -> Sent: 1 to copy")
	assert.Contains(t, out, "Shared: skipped (not selectable)")
	assert.Contains(t, out, "Total: 3 to copy")
}

func TestImportDryRunCountsOnlyWhatIsLeftAfterTheSavedPosition(t *testing.T) {
	t.Parallel()
	source := newFakeSource()
	source.addFolder("INBOX")
	for _, id := range []string{"a", "b", "c"} {
		source.addMessage("INBOX", id)
	}
	state := newTestState(t)
	state.SetProgress(testSource, "INBOX", FolderProgress{UIDValidity: 1, LastUID: 2})

	report, err := runImport(t, source, newFakeDestination(), state, Options{DryRun: true})

	require.NoError(t, err)
	assert.Equal(t, 1, report.Totals().Pending)
}

func TestImportGmailPrimaryImportsEachMessageOnce(t *testing.T) {
	t.Parallel()
	source := gmailSource()
	destination := newFakeDestination()

	report, err := runImport(t, source, destination, newTestState(t), Options{GmailLabels: GmailLabelsPrimary})

	require.NoError(t, err)
	assert.Equal(t, []string{"a", "b"}, destination.storedIDs("INBOX"))
	assert.Empty(t, destination.storedIDs("Work"), "label folders do not receive a second copy")
	assert.Equal(t, []string{"w"}, destination.storedIDs("Projects"), "a message only in a label goes there")
	assert.Equal(t, []string{"c"}, destination.storedIDs("Archive"), "All Mail receives only what no label imported")
	assert.Equal(t, 1, report.Folders[2].Duplicates, "Work's copy of a was skipped")
}

func TestImportGmailCopyKeepsEveryLabel(t *testing.T) {
	t.Parallel()
	source := gmailSource()
	destination := newFakeDestination()

	_, err := runImport(t, source, destination, newTestState(t), Options{GmailLabels: GmailLabelsCopy})

	require.NoError(t, err)
	assert.Equal(t, []string{"a", "b"}, destination.storedIDs("INBOX"))
	assert.Equal(t, []string{"a"}, destination.storedIDs("Work"), "the label folder gets its own copy")
	assert.Equal(t, []string{"w"}, destination.storedIDs("Projects"))
	assert.Equal(t, []string{"c"}, destination.storedIDs("Archive"), "All Mail still holds only what was not imported elsewhere")
}

func TestImportGmailLabelDedupeSurvivesARestart(t *testing.T) {
	t.Parallel()
	source := gmailSource()
	destination := newFakeDestination()
	state := newTestState(t)
	_, err := runImport(t, source, destination, state, Options{})
	require.NoError(t, err)

	reloaded, err := OpenState(state.path)
	require.NoError(t, err)
	assert.True(t, reloaded.WasImported(testSource, "a"))
	assert.True(t, reloaded.WasImported(testSource, "c"))
}

func TestImportWithoutGmailLayoutCopiesAMessageInEveryFolder(t *testing.T) {
	t.Parallel()
	source := newFakeSource()
	source.addFolder("INBOX")
	source.addFolder("Copies")
	source.addMessage("INBOX", "a")
	source.addMessage("Copies", "a")
	destination := newFakeDestination()

	_, err := runImport(t, source, destination, newTestState(t), Options{})

	require.NoError(t, err)
	assert.Equal(t, []string{"a"}, destination.storedIDs("INBOX"))
	assert.Equal(t, []string{"a"}, destination.storedIDs("Copies"))
}

func TestImportCopiesMessagesWithoutAMessageID(t *testing.T) {
	t.Parallel()
	source := gmailSource()
	source.addMessage("INBOX", "")
	source.addMessage("Work", "")
	destination := newFakeDestination()

	_, err := runImport(t, source, destination, newTestState(t), Options{})

	require.NoError(t, err)
	assert.Len(t, destination.stored["INBOX"], 3, "two with an ID and one without")
	assert.Len(t, destination.stored["Work"], 1, "without an ID it cannot be matched, so it is copied")
}

func TestImportDoesNotRerunFinishedFoldersWork(t *testing.T) {
	t.Parallel()
	source := newFakeSource()
	source.addFolder("INBOX")
	source.addMessage("INBOX", "a")
	destination := newFakeDestination()
	state := newTestState(t)
	_, err := runImport(t, source, destination, state, Options{})
	require.NoError(t, err)

	// New mail arrives at the old provider; the final pass copies only it.
	source.addMessage("INBOX", "b")
	report, err := runImport(t, source, destination, state, Options{})

	require.NoError(t, err)
	assert.Equal(t, []string{"a", "b"}, destination.storedIDs("INBOX"))
	assert.Equal(t, 1, report.Totals().Copied)
}

func TestImportReportsTheStateCannotBeSaved(t *testing.T) {
	t.Parallel()
	source := newFakeSource()
	source.addFolder("INBOX")
	source.addMessage("INBOX", "a")
	blocker := t.TempDir() + "/file"
	require.NoError(t, os.WriteFile(blocker, nil, 0o600))

	report, err := runImport(t, source, newFakeDestination(), NewState(blocker+"/state.json"), Options{})

	require.ErrorContains(t, err, "save import state")
	assert.True(t, report.HasFailures())
}

func TestReportWriteLayout(t *testing.T) {
	t.Parallel()
	report := Report{Folders: []FolderReport{
		{Source: "INBOX", Destination: "INBOX", Copied: 2, CopiedBytes: 2048, Duplicates: 1},
		{Source: "Old", SkipReason: "not selectable"},
	}}
	var text bytes.Buffer
	report.Write(&text)
	assert.Equal(t, "Import report\n"+
		"  INBOX -> INBOX: 2 copied, 1 duplicates, 0 too large, 0 infected, 0 failed\n"+
		"  Old: skipped (not selectable)\n"+
		"Total: 2 copied (2.0 KiB), 1 skipped as duplicates, 0 too large, 0 infected (not copied), 0 failed\n", text.String())
}

func TestFormatBytes(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "0 B", formatBytes(0))
	assert.Equal(t, "1023 B", formatBytes(1023))
	assert.Equal(t, "1.0 KiB", formatBytes(1024))
	assert.Equal(t, "25.0 MiB", formatBytes(25<<20))
	assert.Equal(t, "3.0 GiB", formatBytes(3<<30))
}

// gmailSource is a Gmail-shaped account: INBOX holds a and b, the label Work
// holds a again, Projects holds w, and All Mail holds a, b, w and c.
func gmailSource() *fakeSource {
	source := newFakeSource()
	source.addFolder("INBOX")
	source.addFolder("Work")
	source.addFolder("Projects")
	source.addFolder("[Gmail]/Starred", `\Flagged`)
	source.addFolder("[Gmail]/All Mail", `\All`)
	source.addMessage("INBOX", "a")
	source.addMessage("INBOX", "b")
	source.addMessage("Work", "a")
	source.addMessage("Projects", "w")
	source.addMessage("[Gmail]/Starred", "a")
	for _, id := range []string{"a", "b", "w", "c"} {
		source.addMessage("[Gmail]/All Mail", id)
	}
	return source
}
