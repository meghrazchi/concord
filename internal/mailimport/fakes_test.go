package mailimport

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"
)

// fakeClock records sleeps instead of waiting.
type fakeClock struct {
	now    time.Time
	sleeps []time.Duration
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)}
}

func (f *fakeClock) clock() Clock {
	return Clock{
		Now: func() time.Time { return f.now },
		Sleep: func(ctx context.Context, delay time.Duration) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			f.sleeps = append(f.sleeps, delay)
			f.now = f.now.Add(delay)
			return nil
		},
	}
}

// rawMessage builds a message with a Message-ID header (omitted when id is
// empty).
func rawMessage(messageID, text string) []byte {
	var raw strings.Builder
	raw.WriteString("From: ana@example.org\r\nSubject: hi\r\n")
	if messageID != "" {
		fmt.Fprintf(&raw, "Message-ID: <%s>\r\n", messageID)
	}
	raw.WriteString("\r\n" + text)
	return []byte(raw.String())
}

type sourceMessage struct {
	meta MessageMeta
	body []byte
}

// fakeSource is an in-memory Source. Failures are queued per UID and
// consumed one call at a time.
type fakeSource struct {
	folders      []FolderInfo
	validity     map[string]uint32
	messages     map[string][]sourceMessage
	fetchErrors  map[uint32][]error
	selectErrors map[string]error
	listErr      error
	fetchCount   int
	// afterFetch runs after each successful fetch (tests cancel here).
	afterFetch func(fetches int)
}

func newFakeSource() *fakeSource {
	return &fakeSource{
		validity:     make(map[string]uint32),
		messages:     make(map[string][]sourceMessage),
		fetchErrors:  make(map[uint32][]error),
		selectErrors: make(map[string]error),
	}
}

// addFolder registers a folder with the given attributes and UIDVALIDITY 1.
func (f *fakeSource) addFolder(name string, attributes ...string) {
	f.folders = append(f.folders, FolderInfo{Name: name, Delimiter: '/', Attributes: attributes})
	f.validity[name] = 1
}

// addMessage appends a message to a folder; its UID is the next in the folder.
func (f *fakeSource) addMessage(folder, messageID string, flags ...string) uint32 {
	uid := uint32(len(f.messages[folder]) + 1)
	body := rawMessage(messageID, "body of "+messageID)
	f.messages[folder] = append(f.messages[folder], sourceMessage{
		meta: MessageMeta{
			UID: uid, Size: int64(len(body)), Flags: flags, MessageID: messageID,
			InternalDate: time.Date(2025, 3, int(uid), 12, 0, 0, 0, time.UTC),
		},
		body: body,
	})
	return uid
}

func (f *fakeSource) ListFolders(context.Context) ([]FolderInfo, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.folders, nil
}

func (f *fakeSource) Select(_ context.Context, folder string) (FolderState, error) {
	if err := f.selectErrors[folder]; err != nil {
		return FolderState{}, err
	}
	return FolderState{UIDValidity: f.validity[folder], Messages: uint32(len(f.messages[folder]))}, nil
}

func (f *fakeSource) ListMessages(_ context.Context, folder string, afterUID uint32) ([]MessageMeta, error) {
	var metas []MessageMeta
	for _, message := range f.messages[folder] {
		if message.meta.UID > afterUID {
			metas = append(metas, message.meta)
		}
	}
	return metas, nil
}

func (f *fakeSource) Fetch(_ context.Context, folder string, uid uint32) ([]byte, error) {
	if queue := f.fetchErrors[uid]; len(queue) > 0 {
		f.fetchErrors[uid] = queue[1:]
		return nil, queue[0]
	}
	for _, message := range f.messages[folder] {
		if message.meta.UID == uid {
			f.fetchCount++
			if f.afterFetch != nil {
				f.afterFetch(f.fetchCount)
			}
			return message.body, nil
		}
	}
	return nil, io.ErrUnexpectedEOF
}

func (f *fakeSource) Close() error { return nil }

// fakeDestination is an in-memory Destination.
type fakeDestination struct {
	folders      []FolderInfo
	stored       map[string][]AppendMessage
	created      []string
	appendErrors []error
	// storeBeforeFailing makes a failing Append keep the message, as when
	// the connection breaks after the server stored it.
	storeBeforeFailing bool
	listErr            error
	createErr          error
	appendCalls        int
}

func newFakeDestination(existing ...FolderInfo) *fakeDestination {
	return &fakeDestination{folders: existing, stored: make(map[string][]AppendMessage)}
}

func (f *fakeDestination) ListFolders(context.Context) ([]FolderInfo, error) {
	return f.folders, f.listErr
}

func (f *fakeDestination) CreateFolder(_ context.Context, folder string) error {
	f.created = append(f.created, folder)
	return f.createErr
}

func (f *fakeDestination) HasMessageID(_ context.Context, folder, messageID string) (bool, error) {
	needle := []byte("Message-ID: <" + messageID + ">")
	for _, message := range f.stored[folder] {
		if bytes.Contains(message.Body, needle) {
			return true, nil
		}
	}
	return false, nil
}

func (f *fakeDestination) Append(_ context.Context, folder string, message AppendMessage) error {
	f.appendCalls++
	if len(f.appendErrors) > 0 {
		err := f.appendErrors[0]
		f.appendErrors = f.appendErrors[1:]
		if err != nil {
			if f.storeBeforeFailing {
				f.stored[folder] = append(f.stored[folder], message)
			}
			return err
		}
	}
	f.stored[folder] = append(f.stored[folder], message)
	return nil
}

func (f *fakeDestination) Close() error { return nil }

// storedIDs lists the Message-IDs stored in a folder, in order.
func (f *fakeDestination) storedIDs(folder string) []string {
	var ids []string
	for _, message := range f.stored[folder] {
		for _, line := range strings.Split(string(message.Body), "\r\n") {
			if id, found := strings.CutPrefix(line, "Message-ID: <"); found {
				ids = append(ids, strings.TrimSuffix(id, ">"))
			}
		}
	}
	return ids
}

// runImport runs an Importer with a fake clock and returns everything the
// test checks.
func runImport(t *testing.T, source Source, destination Destination, state *State, options Options) (Report, error) {
	t.Helper()
	return runImportScanned(t, &fakeScanner{}, source, destination, state, options)
}

// runImportScanned is runImport with the given scanner.
func runImportScanned(t *testing.T, scanner Scanner, source Source, destination Destination, state *State, options Options) (Report, error) {
	t.Helper()
	if options.MaxMessageBytes == 0 {
		options.MaxMessageBytes = DefaultMaxMessageBytes
	}
	if options.Source == (SourceKey{}) {
		options.Source = testSource
	}
	return New(source, destination, scanner, state, options).Run(t.Context())
}

var testSource = SourceKey{Host: "imap.example.org", User: "ana@example.org"}

func newTestState(t *testing.T) *State {
	t.Helper()
	return NewState(t.TempDir() + "/state.json")
}

// eicarTestString is the standard antivirus test file: every scanner reports
// it as a threat, and it is harmless.
const eicarTestString = `X5O!P%@AP[4\PZX54(P^)7CC)7}$EICAR-STANDARD-ANTIVIRUS-TEST-FILE!$H+H*`

// eicarSignature is what the fake scanner (like ClamAV) names the test file.
const eicarSignature = "Eicar-Test-Signature"

// fakeScanner reports a message that contains the EICAR test string as
// infected and everything else as clean, unless told to fail.
type fakeScanner struct {
	calls int
	// unavailable makes every scan fail with ErrScanUnavailable.
	unavailable bool
	// errors are returned by the next scans, one per call, before any
	// verdict.
	errors []error
}

func (f *fakeScanner) Scan(_ context.Context, body []byte) (ScanResult, error) {
	f.calls++
	if f.unavailable {
		return ScanResult{}, fmt.Errorf("scanner down: %w", ErrScanUnavailable)
	}
	if len(f.errors) > 0 {
		err := f.errors[0]
		f.errors = f.errors[1:]
		if err != nil {
			return ScanResult{}, err
		}
	}
	if bytes.Contains(body, []byte(eicarTestString)) {
		return ScanResult{Infected: true, Signature: eicarSignature}, nil
	}
	return ScanResult{}, nil
}
