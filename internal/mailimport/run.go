package mailimport

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"time"
)

// GmailLabels says what to do with a Gmail message that carries several
// labels (Gmail shows it in every label folder).
type GmailLabels string

// Gmail label modes.
const (
	// GmailLabelsPrimary imports each message once, into the first folder
	// that holds it (inbox, sent, drafts, trash, junk, then other labels,
	// then All Mail as the archive).
	GmailLabelsPrimary GmailLabels = "primary"
	// GmailLabelsCopy imports a message into every label folder that holds
	// it. All Mail still only receives messages no label imported.
	GmailLabelsCopy GmailLabels = "copy"
)

// DefaultMaxMessageBytes is the largest message Concord accepts, 25 MiB: the
// default of CONCORD_INBOX_MAX_MESSAGE_BYTES (internal/inbox/config.go). A
// larger message would be refused by the mailbox, so the import skips it and
// reports it.
const DefaultMaxMessageBytes = 25 << 20

// progressInterval is how many messages pass between progress lines.
const progressInterval = 50

// Options configures an import.
type Options struct {
	Source SourceKey
	// MaxMessageBytes is the largest message copied; larger ones are skipped
	// and reported.
	MaxMessageBytes int64
	// MessagesPerSecond and BytesPerSecond pace the copy; zero is unlimited.
	MessagesPerSecond float64
	BytesPerSecond    int64
	GmailLabels       GmailLabels
	// AllowUnscanned lets the import copy a message the malware scan could
	// not check (scanner unavailable, or none configured). Without it such a
	// message stops the run before it is copied. Infected messages are never
	// copied either way.
	AllowUnscanned bool
	// DryRun lists folders and counts messages without touching the
	// destination or the state.
	DryRun  bool
	Backoff Backoff
	Clock   Clock
	// Progress receives progress lines; nil is silent.
	Progress io.Writer
}

// Importer copies one source mailbox into one destination mailbox, one
// message at a time.
type Importer struct {
	source      Source
	destination Destination
	scanner     Scanner
	state       *State
	options     Options
	messages    *Limiter
	bytes       *Limiter
	gmail       bool
	// knownFolders are the destination folders that exist.
	knownFolders map[string]struct{}
}

// New builds an Importer. Every message is scanned with scanner before it is
// appended; a nil scanner counts as unavailable (see Options.AllowUnscanned).
// The state is saved after every message.
func New(source Source, destination Destination, scanner Scanner, state *State, options Options) *Importer {
	if options.Clock.Now == nil || options.Clock.Sleep == nil {
		options.Clock = RealClock()
	}
	if options.Backoff.Attempts == 0 {
		options.Backoff = DefaultBackoff()
	}
	if options.GmailLabels == "" {
		options.GmailLabels = GmailLabelsPrimary
	}
	return &Importer{
		source:       source,
		destination:  destination,
		scanner:      scanner,
		state:        state,
		options:      options,
		messages:     NewLimiter(options.MessagesPerSecond, options.Clock),
		bytes:        NewLimiter(float64(options.BytesPerSecond), options.Clock),
		knownFolders: make(map[string]struct{}),
	}
}

// Run imports every folder. The report is always returned, with the error
// that stopped the run early: a canceled context, a server that kept
// throttling past the backoff schedule, or a login or listing failure.
func (im *Importer) Run(ctx context.Context) (Report, error) {
	report := Report{DryRun: im.options.DryRun}
	var sourceFolders []FolderInfo
	if err := im.call(ctx, func(int) error {
		var err error
		sourceFolders, err = im.source.ListFolders(ctx)
		if err != nil {
			return fmt.Errorf("list source folders: %w", err)
		}
		return nil
	}); err != nil {
		return report, err
	}
	var destFolders []FolderInfo
	if !im.options.DryRun {
		if err := im.call(ctx, func(int) error {
			var err error
			destFolders, err = im.destination.ListFolders(ctx)
			if err != nil {
				return fmt.Errorf("list destination folders: %w", err)
			}
			return nil
		}); err != nil {
			return report, err
		}
	}
	for _, folder := range destFolders {
		im.knownFolders[folder.Name] = struct{}{}
	}
	im.gmail = IsGmailLayout(sourceFolders)
	for _, plan := range PlanFolders(sourceFolders, destFolders, im.gmail) {
		folderReport, err := im.importFolder(ctx, plan)
		report.Folders = append(report.Folders, folderReport)
		if err != nil {
			return report, err
		}
	}
	return report, nil
}

// call runs a server operation, retrying transient failures with backoff.
func (im *Importer) call(ctx context.Context, operation func(attempt int) error) error {
	return retry(ctx, im.options.Backoff, im.options.Clock, im.announceRetry, operation)
}

func (im *Importer) announceRetry(attempt int, delay time.Duration, err *TransientError) {
	reason := "connection problem"
	if err.Throttled {
		reason = "server asked to slow down"
	}
	im.progressf("%s; retrying in %s (attempt %d)\n", reason, delay, attempt+1)
}

func (im *Importer) progressf(format string, args ...any) {
	if im.options.Progress != nil {
		printf(im.options.Progress, format, args...)
	}
}

// isFatal is true for errors that end the whole run rather than one folder
// or message: cancellation, a transient failure that outlasted the backoff
// schedule, and a malware scan that cannot answer (the import fails closed).
func isFatal(err error) bool {
	var transient *TransientError
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, errStateNotSaved) || errors.Is(err, ErrScanUnavailable) || errors.As(err, &transient)
}

// errStateNotSaved ends the run: without a saved position a later run could
// not resume, and would copy messages again.
var errStateNotSaved = errors.New("save import state")

func (im *Importer) importFolder(ctx context.Context, plan FolderPlan) (FolderReport, error) {
	report := FolderReport{Source: plan.Source.Name, Destination: plan.DestName, SkipReason: plan.SkipReason}
	if plan.Skipped() {
		report.Destination = ""
		return report, nil
	}
	if err := im.prepareFolder(ctx, plan); err != nil {
		return failFolder(report, err)
	}
	err := im.copyFolder(ctx, plan, &report)
	return report, err
}

// failFolder records err on the folder and stops the run only when it is
// fatal.
func failFolder(report FolderReport, err error) (FolderReport, error) {
	report.Error = err.Error()
	if isFatal(err) {
		return report, err
	}
	return report, nil
}

// prepareFolder creates the destination folder when it does not exist.
func (im *Importer) prepareFolder(ctx context.Context, plan FolderPlan) error {
	if im.options.DryRun {
		return nil
	}
	if _, exists := im.knownFolders[plan.DestName]; exists {
		return nil
	}
	if err := im.call(ctx, func(int) error { return im.destination.CreateFolder(ctx, plan.DestName) }); err != nil {
		return fmt.Errorf("create destination folder: %w", err)
	}
	im.knownFolders[plan.DestName] = struct{}{}
	return nil
}

// folderCopy is the progress of one folder while it is copied.
type folderCopy struct {
	importer *Importer
	plan     FolderPlan
	report   *FolderReport
	progress FolderProgress
	failed   map[uint32]struct{}
	// verifyNext makes the first new message of a resumed folder check the
	// destination: a crash between its APPEND and the state save may have
	// stored it already.
	verifyNext bool
	handled    int
	total      int
}

func (im *Importer) copyFolder(ctx context.Context, plan FolderPlan, report *FolderReport) error {
	var selected FolderState
	if err := im.call(ctx, func(int) error {
		var err error
		selected, err = im.source.Select(ctx, plan.Source.Name)
		if err != nil {
			return fmt.Errorf("select: %w", err)
		}
		return nil
	}); err != nil {
		report.Error = err.Error()
		return fatalOnly(err)
	}
	progress, resumed := im.resumeProgress(plan, selected, report)
	todo, err := im.listPending(ctx, plan, progress)
	if err != nil {
		report.Error = err.Error()
		return fatalOnly(err)
	}
	if im.options.DryRun {
		im.countPending(todo, report)
		return nil
	}
	copying := &folderCopy{
		importer: im, plan: plan, report: report, progress: progress,
		failed:     make(map[uint32]struct{}, len(progress.FailedUIDs)),
		verifyNext: resumed && progress.LastUID > 0,
		total:      len(todo),
	}
	for _, uid := range progress.FailedUIDs {
		copying.failed[uid] = struct{}{}
	}
	err = copying.run(ctx, todo)
	if err != nil && report.Error == "" {
		report.Error = err.Error()
	}
	return err
}

// fatalOnly returns err when it ends the run and nil when only the folder
// failed (its message is already on the report).
func fatalOnly(err error) error {
	if isFatal(err) {
		return err
	}
	return nil
}

// resumeProgress decides where a folder starts: from scratch, after the last
// copied UID, or from scratch with a destination check when the source
// renumbered the folder.
func (im *Importer) resumeProgress(plan FolderPlan, selected FolderState, report *FolderReport) (FolderProgress, bool) {
	saved, found := im.state.Progress(im.options.Source, plan.Source.Name)
	switch {
	case !found:
		return FolderProgress{UIDValidity: selected.UIDValidity}, false
	case saved.UIDValidity != selected.UIDValidity:
		report.UIDValidityReset = true
		return FolderProgress{UIDValidity: selected.UIDValidity, DedupeByMessageID: true}, false
	default:
		return saved, true
	}
}

// listPending returns the messages still to handle: those after the last
// copied UID and those that failed in an earlier run.
func (im *Importer) listPending(ctx context.Context, plan FolderPlan, progress FolderProgress) ([]MessageMeta, error) {
	from := progress.LastUID
	if len(progress.FailedUIDs) > 0 {
		from = min(from, slices.Min(progress.FailedUIDs)-1)
	}
	var listed []MessageMeta
	if err := im.call(ctx, func(int) error {
		var err error
		listed, err = im.source.ListMessages(ctx, plan.Source.Name, from)
		if err != nil {
			return fmt.Errorf("list messages: %w", err)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	pending := make([]MessageMeta, 0, len(listed))
	for _, meta := range listed {
		if meta.UID > progress.LastUID || slices.Contains(progress.FailedUIDs, meta.UID) {
			pending = append(pending, meta)
		}
	}
	return pending, nil
}

func (im *Importer) countPending(todo []MessageMeta, report *FolderReport) {
	for _, meta := range todo {
		if meta.Size > im.options.MaxMessageBytes {
			report.Oversize = append(report.Oversize, OversizeMessage{UID: meta.UID, Size: meta.Size})
			continue
		}
		report.Pending++
		report.PendingSize += meta.Size
	}
}

func (fc *folderCopy) run(ctx context.Context, todo []MessageMeta) error {
	fc.importer.progressf("%s -> %s: %d to process\n", fc.plan.Source.Name, fc.plan.DestName, fc.total)
	if err := fc.save(); err != nil {
		return err
	}
	for _, meta := range todo {
		if err := ctx.Err(); err != nil {
			fc.report.Error = "interrupted"
			return fmt.Errorf("import interrupted: %w", err)
		}
		if err := fc.handle(ctx, meta); err != nil {
			fc.report.Error = err.Error()
			return fatalOnly(err)
		}
		fc.handled++
		if fc.handled%progressInterval == 0 {
			fc.importer.progressf("%s: %d/%d\n", fc.plan.Source.Name, fc.handled, fc.total)
		}
	}
	fc.progress.DedupeByMessageID = false
	return fc.save()
}

// handle copies, skips or fails one message. Its error is fatal to the run.
func (fc *folderCopy) handle(ctx context.Context, meta MessageMeta) error {
	_, isRetry := fc.failed[meta.UID]
	verify := fc.verifyNext && !isRetry
	if !isRetry {
		fc.verifyNext = false
	}
	if meta.Size > fc.importer.options.MaxMessageBytes {
		fc.report.Oversize = append(fc.report.Oversize, OversizeMessage{UID: meta.UID, Size: meta.Size})
		return fc.finish(meta, nil)
	}
	duplicate, err := fc.isDuplicate(ctx, meta, verify)
	if err != nil {
		return fc.failMessage(meta, err)
	}
	if duplicate {
		fc.report.Duplicates++
		fc.markImported(meta)
		return fc.finish(meta, nil)
	}
	if err := fc.transfer(ctx, meta); errors.Is(err, errOversize) || errors.Is(err, errInfected) {
		return fc.finish(meta, nil)
	} else if err != nil {
		return fc.failMessage(meta, err)
	}
	fc.report.Copied++
	fc.report.CopiedBytes += meta.Size
	fc.markImported(meta)
	return fc.finish(meta, nil)
}

// failMessage records a failed message, or returns err when it is fatal.
func (fc *folderCopy) failMessage(meta MessageMeta, err error) error {
	if isFatal(err) {
		return err
	}
	fc.report.Failed = append(fc.report.Failed, FailedMessage{UID: meta.UID, Reason: err.Error()})
	return fc.finish(meta, err)
}

// finish moves the saved position past the message and saves the state. A
// failed message is kept in the failed list for the next run.
func (fc *folderCopy) finish(meta MessageMeta, failure error) error {
	fc.progress.LastUID = max(fc.progress.LastUID, meta.UID)
	delete(fc.failed, meta.UID)
	if failure != nil {
		fc.failed[meta.UID] = struct{}{}
	}
	fc.progress.FailedUIDs = slices.Sorted(maps.Keys(fc.failed))
	return fc.save()
}

func (fc *folderCopy) save() error {
	fc.importer.state.SetProgress(fc.importer.options.Source, fc.plan.Source.Name, fc.progress)
	if err := fc.importer.state.Save(); err != nil {
		return fmt.Errorf("%w: %w", errStateNotSaved, err)
	}
	return nil
}

// isDuplicate reports whether the message is already in the destination: it
// was imported from another Gmail label, or (when the folder restarted or
// resumed) the destination holds its Message-ID.
func (fc *folderCopy) isDuplicate(ctx context.Context, meta MessageMeta, verify bool) (bool, error) {
	if meta.MessageID == "" {
		return false, nil
	}
	if fc.claimedByOtherLabel(meta) {
		return true, nil
	}
	if !verify && !fc.progress.DedupeByMessageID {
		return false, nil
	}
	var present bool
	err := fc.importer.call(ctx, func(int) error {
		var checkErr error
		present, checkErr = fc.importer.destination.HasMessageID(ctx, fc.plan.DestName, meta.MessageID)
		if checkErr != nil {
			return fmt.Errorf("check destination: %w", checkErr)
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	return present, nil
}

// claimedByOtherLabel applies the Gmail label policy: in primary mode every
// folder, in copy mode only All Mail, skips a message already imported.
func (fc *folderCopy) claimedByOtherLabel(meta MessageMeta) bool {
	importer := fc.importer
	if !importer.gmail {
		return false
	}
	if importer.options.GmailLabels != GmailLabelsPrimary && !fc.plan.IsGmailAllMail {
		return false
	}
	return importer.state.WasImported(importer.options.Source, meta.MessageID)
}

func (fc *folderCopy) markImported(meta MessageMeta) {
	if fc.importer.gmail && meta.MessageID != "" {
		fc.importer.state.MarkImported(fc.importer.options.Source, meta.MessageID)
	}
}

// transfer paces, fetches and appends one message.
func (fc *folderCopy) transfer(ctx context.Context, meta MessageMeta) error {
	importer := fc.importer
	if err := importer.messages.Wait(ctx, 1); err != nil {
		return err
	}
	if err := importer.bytes.Wait(ctx, float64(meta.Size)); err != nil {
		return err
	}
	var body []byte
	if err := importer.call(ctx, func(int) error {
		var err error
		body, err = importer.source.Fetch(ctx, fc.plan.Source.Name, meta.UID)
		if err != nil {
			return fmt.Errorf("fetch: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}
	if int64(len(body)) > importer.options.MaxMessageBytes {
		fc.report.Oversize = append(fc.report.Oversize, OversizeMessage{UID: meta.UID, Size: int64(len(body))})
		return errOversize
	}
	if err := fc.scan(ctx, meta, body); err != nil {
		return err
	}
	message := AppendMessage{Flags: PreservedFlags(meta.Flags), InternalDate: meta.InternalDate, Body: body}
	return importer.call(ctx, func(attempt int) error { return fc.appendOnce(ctx, meta, message, attempt) })
}

// errInfected ends the transfer of a message the malware scan rejected; it
// is recorded and skipped, never appended.
var errInfected = errors.New("message rejected by the malware scan")

// scan asks the scanner about body. It returns nil when the message may be
// appended (clean, or unscanned with AllowUnscanned), errInfected after
// recording an infected message, and otherwise the reason it must not be
// appended: ErrScanUnavailable ends the run.
func (fc *folderCopy) scan(ctx context.Context, meta MessageMeta, body []byte) error {
	importer := fc.importer
	var result ScanResult
	err := importer.call(ctx, func(int) error {
		if importer.scanner == nil {
			return fmt.Errorf("no scanner configured: %w", ErrScanUnavailable)
		}
		var scanErr error
		result, scanErr = importer.scanner.Scan(ctx, body)
		return scanErr //nolint:wrapcheck // the Scanner's errors carry their own context
	})
	switch {
	case errors.Is(err, ErrScanUnavailable) && importer.options.AllowUnscanned:
		fc.report.Unscanned = append(fc.report.Unscanned, meta.UID)
		return nil
	case errors.Is(err, ErrScanUnavailable):
		return fmt.Errorf("UID %d was not copied: %w (run again when the scan works, or pass --allow-unscanned to copy unscanned mail)", meta.UID, err)
	case err != nil:
		return fmt.Errorf("scan: %w", err)
	case result.Infected:
		infected := InfectedMessage{UID: meta.UID, Signature: result.Signature}
		fc.report.Infected = append(fc.report.Infected, infected)
		fc.progress.Infected = append(fc.progress.Infected, infected)
		return errInfected
	}
	return nil
}

// errOversize ends the transfer of a message whose real size exceeded the cap
// although the server reported a smaller one.
var errOversize = errors.New("message larger than the size cap")

// appendOnce appends the message. After a failed attempt the message may have
// been stored before the connection broke, so a retry first looks for its
// Message-ID in the destination.
func (fc *folderCopy) appendOnce(ctx context.Context, meta MessageMeta, message AppendMessage, attempt int) error {
	destination := fc.importer.destination
	if attempt > 0 && meta.MessageID != "" {
		present, err := destination.HasMessageID(ctx, fc.plan.DestName, meta.MessageID)
		if err != nil {
			return fmt.Errorf("check destination: %w", err)
		}
		if present {
			return nil
		}
	}
	if err := destination.Append(ctx, fc.plan.DestName, message); err != nil {
		return fmt.Errorf("append: %w", err)
	}
	return nil
}
