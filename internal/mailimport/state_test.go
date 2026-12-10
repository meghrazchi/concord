package mailimport

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStateRoundTrip(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "concord", "state.json")
	state := NewState(path)
	state.SetProgress(testSource, "INBOX", FolderProgress{UIDValidity: 7, LastUID: 42, FailedUIDs: []uint32{5, 9}, DedupeByMessageID: true})
	state.SetProgress(testSource, "Sent", FolderProgress{UIDValidity: 3, LastUID: 1})
	state.MarkImported(testSource, "abc@example.org")
	require.NoError(t, state.Save())

	loaded, err := OpenState(path)
	require.NoError(t, err)
	progress, found := loaded.Progress(testSource, "INBOX")
	require.True(t, found)
	assert.Equal(t, FolderProgress{UIDValidity: 7, LastUID: 42, FailedUIDs: []uint32{5, 9}, DedupeByMessageID: true}, progress)
	assert.True(t, loaded.WasImported(testSource, "abc@example.org"))
	assert.False(t, loaded.WasImported(testSource, "other@example.org"))
	_, found = loaded.Progress(SourceKey{Host: "imap.example.org", User: "bo@example.org"}, "INBOX")
	assert.False(t, found, "progress is per source user")
}

func TestStateFileIsPrivate(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "nested", "state.json")
	state := NewState(path)
	state.SetProgress(testSource, "INBOX", FolderProgress{UIDValidity: 1})
	require.NoError(t, state.Save())

	fileInfo, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), fileInfo.Mode().Perm())
	dirInfo, err := os.Stat(filepath.Dir(path))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), dirInfo.Mode().Perm())

	require.NoError(t, state.Save(), "a second save replaces the file")
	entries, err := os.ReadDir(filepath.Dir(path))
	require.NoError(t, err)
	assert.Len(t, entries, 1, "no temporary file is left behind")
}

func TestStateStoresMessageIDsOnlyAsDigests(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "state.json")
	state := NewState(path)
	state.MarkImported(testSource, "private-id@example.org")
	require.NoError(t, state.Save())
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.NotContains(t, string(data), "private-id")
}

func TestOpenStateMissingFileIsEmpty(t *testing.T) {
	t.Parallel()
	state, err := OpenState(filepath.Join(t.TempDir(), "none.json"))
	require.NoError(t, err)
	_, found := state.Progress(testSource, "INBOX")
	assert.False(t, found)
}

func TestOpenStateRejectsBadFiles(t *testing.T) {
	t.Parallel()
	tests := map[string]string{
		"not json":            "{nope",
		"unknown version":     `{"version":99,"folders":[]}`,
		"missing version":     `{"folders":[]}`,
		"wrong field type":    `{"version":1,"folders":[{"last_uid":"x"}]}`,
		"empty file":          "",
		"array not an object": `[]`,
	}
	for name, content := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "state.json")
			require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
			_, err := OpenState(path)
			assert.Error(t, err)
		})
	}
}

func TestOpenStateUnreadablePath(t *testing.T) {
	t.Parallel()
	_, err := OpenState(t.TempDir()) // a directory
	assert.Error(t, err)
}

func TestStateSaveFailsWhenDirectoryIsBlocked(t *testing.T) {
	t.Parallel()
	blocker := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(blocker, nil, 0o600))
	state := NewState(filepath.Join(blocker, "state.json"))
	assert.Error(t, state.Save())
}

func TestStateReset(t *testing.T) {
	t.Parallel()
	other := SourceKey{Host: "imap.other.org", User: "ana@example.org"}
	state := NewState(filepath.Join(t.TempDir(), "state.json"))
	state.SetProgress(testSource, "INBOX", FolderProgress{UIDValidity: 1, LastUID: 5})
	state.SetProgress(other, "INBOX", FolderProgress{UIDValidity: 1, LastUID: 6})
	state.MarkImported(testSource, "a")

	state.Reset(testSource)

	_, found := state.Progress(testSource, "INBOX")
	assert.False(t, found)
	assert.False(t, state.WasImported(testSource, "a"))
	_, found = state.Progress(other, "INBOX")
	assert.True(t, found, "another source is untouched")
}

func FuzzStateLoad(f *testing.F) {
	f.Add([]byte(`{"version":1,"folders":[{"source_host":"h","source_user":"u","folder":"INBOX","uid_validity":1,"last_uid":2}]}`))
	f.Add([]byte(`{"version":1,"folders":[],"sources":[{"source_host":"h","source_user":"u","imported_message_id_digests":["ab"]}]}`))
	f.Add([]byte(`{"version":2}`))
	f.Add([]byte(`null`))
	f.Fuzz(func(t *testing.T, data []byte) {
		state := NewState("unused")
		if err := state.load(data); err != nil {
			return
		}
		// What loads must save and load again to the same state.
		encoded, err := state.encode()
		if err != nil {
			t.Fatalf("encode after load: %v", err)
		}
		again := NewState("unused")
		if err := again.load(encoded); err != nil {
			t.Fatalf("load of encoded state: %v", err)
		}
		reencoded, err := again.encode()
		if err != nil {
			t.Fatalf("second encode: %v", err)
		}
		if !bytes.Equal(encoded, reencoded) {
			t.Fatalf("encoding is not stable:\n%s\n%s", encoded, reencoded)
		}
	})
}
