package mailimport

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// stateVersion is the version of the state file format.
const stateVersion = 1

// Permissions of the state file and its directory: the file names the
// user's accounts and folders.
const (
	stateFileMode = 0o600
	stateDirMode  = 0o700
)

// SourceKey identifies the source account a state entry belongs to.
type SourceKey struct {
	Host string
	User string
}

type folderKey struct {
	Source SourceKey
	Folder string
}

// FolderProgress is how far one source folder was copied.
type FolderProgress struct {
	// UIDValidity of the source folder when LastUID was recorded. If the
	// server reports another value, its UIDs mean different messages.
	UIDValidity uint32
	// LastUID is the highest source UID handled (copied, skipped or failed).
	LastUID uint32
	// FailedUIDs are messages at or below LastUID that could not be copied;
	// the next run tries them again.
	FailedUIDs []uint32
	// DedupeByMessageID makes the folder check the destination for each
	// message before appending it. It is set when the folder restarts after a
	// UIDVALIDITY change and cleared once the folder is complete.
	DedupeByMessageID bool
	// Infected are the messages the malware scan rejected: they were never
	// appended, and the next run does not look at them again.
	Infected []InfectedMessage
}

// InfectedMessage is a source message the malware scan rejected.
type InfectedMessage struct {
	UID       uint32 `json:"uid"`
	Signature string `json:"signature"`
}

// State is the resume state of imports, saved to a file after each message.
// It is used by one import at a time.
type State struct {
	path    string
	folders map[folderKey]FolderProgress
	// imported holds digests of the Message-IDs imported per source, so a
	// Gmail message that carries several labels is stored once.
	imported map[SourceKey]map[string]struct{}
}

// stateFile is the JSON form of State.
type stateFile struct {
	Version int            `json:"version"`
	Folders []folderRecord `json:"folders"`
	Sources []sourceRecord `json:"sources,omitempty"`
}

type folderRecord struct {
	Host              string   `json:"source_host"`
	User              string   `json:"source_user"`
	Folder            string   `json:"folder"`
	UIDValidity       uint32   `json:"uid_validity"`
	LastUID           uint32   `json:"last_uid"`
	FailedUIDs        []uint32 `json:"failed_uids,omitempty"`
	DedupeByMessageID bool     `json:"dedupe_by_message_id,omitempty"`
	// Infected is added to version 1 without a version bump: an older
	// concordctl ignores it, and would copy the messages again, so use one
	// concordctl version per move.
	Infected []InfectedMessage `json:"infected,omitempty"`
}

type sourceRecord struct {
	Host               string   `json:"source_host"`
	User               string   `json:"source_user"`
	ImportedMessageIDs []string `json:"imported_message_id_digests"`
}

// NewState returns an empty state that saves to path.
func NewState(path string) *State {
	return &State{
		path:     path,
		folders:  make(map[folderKey]FolderProgress),
		imported: make(map[SourceKey]map[string]struct{}),
	}
}

// OpenState loads the state file at path; a missing file is an empty state.
func OpenState(path string) (*State, error) {
	state := NewState(path)
	data, err := os.ReadFile(path) //nolint:gosec // the path is the user's own --state flag
	if errors.Is(err, fs.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read import state: %w", err)
	}
	if err := state.load(data); err != nil {
		return nil, fmt.Errorf("import state %s: %w", path, err)
	}
	return state, nil
}

func (s *State) load(data []byte) error {
	var file stateFile
	if err := json.Unmarshal(data, &file); err != nil {
		return fmt.Errorf("decode: %w", err)
	}
	if file.Version != stateVersion {
		return fmt.Errorf("unsupported state version %d (this concordctl reads version %d)", file.Version, stateVersion)
	}
	for _, record := range file.Folders {
		key := folderKey{Source: SourceKey{Host: record.Host, User: record.User}, Folder: record.Folder}
		s.folders[key] = FolderProgress{
			UIDValidity:       record.UIDValidity,
			LastUID:           record.LastUID,
			FailedUIDs:        record.FailedUIDs,
			DedupeByMessageID: record.DedupeByMessageID,
			Infected:          record.Infected,
		}
	}
	for _, record := range file.Sources {
		source := SourceKey{Host: record.Host, User: record.User}
		digests := make(map[string]struct{}, len(record.ImportedMessageIDs))
		for _, digest := range record.ImportedMessageIDs {
			digests[digest] = struct{}{}
		}
		s.imported[source] = digests
	}
	return nil
}

// Progress returns the saved progress of a folder.
func (s *State) Progress(source SourceKey, folder string) (FolderProgress, bool) {
	progress, found := s.folders[folderKey{Source: source, Folder: folder}]
	return progress, found
}

// SetProgress records the progress of a folder; call Save to persist it.
func (s *State) SetProgress(source SourceKey, folder string, progress FolderProgress) {
	s.folders[folderKey{Source: source, Folder: folder}] = progress
}

// WasImported reports whether a message with this Message-ID was imported
// from the source in this or an earlier run.
func (s *State) WasImported(source SourceKey, messageID string) bool {
	_, found := s.imported[source][messageIDDigest(messageID)]
	return found
}

// MarkImported records a Message-ID as imported; call Save to persist it.
func (s *State) MarkImported(source SourceKey, messageID string) {
	if s.imported[source] == nil {
		s.imported[source] = make(map[string]struct{})
	}
	s.imported[source][messageIDDigest(messageID)] = struct{}{}
}

// Reset forgets everything recorded for a source, so the next run starts
// from the beginning.
func (s *State) Reset(source SourceKey) {
	for key := range s.folders {
		if key.Source == source {
			delete(s.folders, key)
		}
	}
	delete(s.imported, source)
}

// messageIDDigest shortens a Message-ID to 16 hex characters: enough to tell
// messages of one mailbox apart, and the file does not list message headers.
func messageIDDigest(messageID string) string {
	sum := sha256.Sum256([]byte(messageID))
	return hex.EncodeToString(sum[:8])
}

// encode returns the JSON form with a stable order.
func (s *State) encode() ([]byte, error) {
	file := stateFile{Version: stateVersion, Folders: make([]folderRecord, 0, len(s.folders))}
	for key, progress := range s.folders {
		file.Folders = append(file.Folders, folderRecord{
			Host: key.Source.Host, User: key.Source.User, Folder: key.Folder,
			UIDValidity: progress.UIDValidity, LastUID: progress.LastUID,
			FailedUIDs: progress.FailedUIDs, DedupeByMessageID: progress.DedupeByMessageID, Infected: progress.Infected,
		})
	}
	slices.SortFunc(file.Folders, func(first, second folderRecord) int {
		return strings.Compare(first.Host+"\x00"+first.User+"\x00"+first.Folder, second.Host+"\x00"+second.User+"\x00"+second.Folder)
	})
	for source, digests := range s.imported {
		record := sourceRecord{Host: source.Host, User: source.User, ImportedMessageIDs: make([]string, 0, len(digests))}
		for digest := range digests {
			record.ImportedMessageIDs = append(record.ImportedMessageIDs, digest)
		}
		slices.Sort(record.ImportedMessageIDs)
		file.Sources = append(file.Sources, record)
	}
	slices.SortFunc(file.Sources, func(first, second sourceRecord) int {
		return strings.Compare(first.Host+"\x00"+first.User, second.Host+"\x00"+second.User)
	})
	data, err := json.Marshal(file)
	if err != nil {
		return nil, fmt.Errorf("encode import state: %w", err)
	}
	return data, nil
}

// Save writes the state atomically (temporary file, then rename) with mode
// 0600, creating the directory with mode 0700.
func (s *State) Save() error {
	data, err := s.encode()
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, stateDirMode); err != nil {
		return fmt.Errorf("create state directory: %w", err)
	}
	temp, err := os.CreateTemp(dir, ".import-state-*")
	if err != nil {
		return fmt.Errorf("create state file: %w", err)
	}
	tempName := temp.Name()
	if err := writeSynced(temp, data); err != nil {
		_ = os.Remove(tempName) //nolint:gosec // best-effort cleanup of our own temporary file
		return err
	}
	if err := os.Chmod(tempName, stateFileMode); err != nil {
		_ = os.Remove(tempName) //nolint:gosec // best-effort cleanup of our own temporary file
		return fmt.Errorf("protect state file: %w", err)
	}
	if err := os.Rename(tempName, s.path); err != nil {
		_ = os.Remove(tempName) //nolint:gosec // best-effort cleanup of our own temporary file
		return fmt.Errorf("replace state file: %w", err)
	}
	return nil
}

func writeSynced(file *os.File, data []byte) error {
	if _, err := file.Write(data); err != nil {
		_ = file.Close() //nolint:gosec // the write error is the one to report
		return fmt.Errorf("write state file: %w", err)
	}
	if err := file.Sync(); err != nil {
		_ = file.Close() //nolint:gosec // the sync error is the one to report
		return fmt.Errorf("sync state file: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close state file: %w", err)
	}
	return nil
}
