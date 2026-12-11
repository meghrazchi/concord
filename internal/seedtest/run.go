package seedtest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/textproto"
	"strings"
	"sync"
	"time"
)

// Streams of a pool's test message (X-Concord-Stream).
const (
	StreamTransactional = "transactional"
	StreamMarketing     = "marketing"
)

// Pool is one egress pool under test.
type Pool struct {
	// Name is the pool as docs/DELIVERABILITY.md §4.1 names it: "tx", "mkt",
	// "probation" or "ded_<org>". The sending credential decides the pool,
	// not the message.
	Name string
	// Stream is the stream the message is submitted on.
	Stream string
}

// StreamForPool is the stream a pool's test message uses: "mkt" is the
// marketing pool, every other pool carries transactional mail.
func StreamForPool(pool string) string {
	if pool == "mkt" {
		return StreamMarketing
	}
	return StreamTransactional
}

// Outgoing is one test message to submit.
type Outgoing struct {
	Pool   Pool
	From   string
	To     []string
	Tag    string
	Stream string
}

// Sender submits a test message through the platform (SMTP submission with
// the credential of the message's pool).
type Sender interface {
	Send(ctx context.Context, message Outgoing) error
}

// ErrNotFound is what Mailbox.Find returns for a folder without the message.
var ErrNotFound = errors.New("message not in this folder")

// FoundMessage is a test message located in a seed mailbox.
type FoundMessage struct {
	// ID identifies the message inside its folder (the IMAP UID).
	ID uint32
	// Header is the message's header section.
	Header textproto.MIMEHeader
}

// Mailbox is a signed-in seed mailbox.
type Mailbox interface {
	// Folders lists every folder with its attributes.
	Folders(ctx context.Context) ([]Folder, error)
	// Find looks for the message whose subject contains tag in folder and
	// returns ErrNotFound when it is not there.
	Find(ctx context.Context, folder, tag string) (*FoundMessage, error)
	// Delete removes a found message from its folder.
	Delete(ctx context.Context, folder string, message *FoundMessage) error
	// Close signs out.
	Close() error
}

// MailboxOpener connects to a seed mailbox. Errors never contain the
// password.
type MailboxOpener func(ctx context.Context, seed Seed) (Mailbox, error)

// Config is one run of the test.
type Config struct {
	Pools []Pool
	Seeds []Seed
	// FromDomain is the platform-owned seed domain the messages are sent
	// from; each pool sends as seed-<pool>@<FromDomain>.
	FromDomain string
	// Deadline is how long to wait for the messages to arrive.
	Deadline time.Duration
	// PollInterval is the pause between two looks into a seed mailbox.
	PollInterval time.Duration
	// DeleteAfterRead removes each found test message from its seed mailbox.
	DeleteAfterRead bool
	// MaxBadFraction is the share of seeds (0 to 1) of a pool that may have
	// the message in spam or missing before the pool fails.
	MaxBadFraction float64
}

// Validate reports a configuration the test cannot run with.
func (c Config) Validate() error {
	switch {
	case len(c.Pools) == 0:
		return errors.New("no pools to test")
	case len(c.Seeds) == 0:
		return errors.New("no seed mailboxes")
	case c.FromDomain == "" || strings.ContainsAny(c.FromDomain, " @/<>"):
		return errors.New("the seed sending domain must be a bare domain name")
	case c.Deadline <= 0 || c.PollInterval <= 0:
		return errors.New("the deadline and the poll interval must be positive")
	case c.MaxBadFraction < 0 || c.MaxBadFraction > 1:
		return errors.New("the allowed bad fraction must be between 0 and 1")
	}
	return nil
}

// Runner runs the seed-inbox test.
type Runner struct {
	Sender Sender
	Open   MailboxOpener
	// Now is the clock (nil: time.Now).
	Now func() time.Time
}

func (r Runner) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// poolRun is the state of one pool during a run.
type poolRun struct {
	report PoolReport
	sentAt time.Time
	sent   bool
}

// Run sends one tagged message per pool, polls every seed mailbox until all
// messages are found or the deadline passes, and returns the evaluated
// report. A canceled ctx ends the polling like the deadline does.
func (r Runner) Run(ctx context.Context, config Config) (*Report, error) {
	if err := config.Validate(); err != nil {
		return nil, err
	}
	recipients := make([]string, len(config.Seeds))
	for index, seed := range config.Seeds {
		recipients[index] = seed.Address
	}
	runs := make([]*poolRun, len(config.Pools))
	for index, pool := range config.Pools {
		runs[index] = r.sendPool(ctx, config, pool, recipients)
	}

	pollCtx, cancel := context.WithTimeout(ctx, config.Deadline)
	defer cancel()
	placements := make([][]SeedPlacement, len(config.Seeds)) // placements[seed][pool]
	var group sync.WaitGroup
	for seedIndex, seed := range config.Seeds {
		group.Add(1)
		go func() {
			defer group.Done()
			placements[seedIndex] = r.pollSeed(pollCtx, config, seed, runs)
		}()
	}
	group.Wait()

	report := &Report{
		GeneratedAt:     r.now().UTC(),
		DeadlineSeconds: config.Deadline.Seconds(),
		MaxBadFraction:  config.MaxBadFraction,
		DeleteAfterRead: config.DeleteAfterRead,
	}
	for poolIndex, run := range runs {
		if run.sent {
			for seedIndex := range config.Seeds {
				run.report.Seeds = append(run.report.Seeds, placements[seedIndex][poolIndex])
			}
		}
		report.Pools = append(report.Pools, run.report)
	}
	report.Evaluate()
	return report, nil
}

// sendPool submits the pool's message and records when it was accepted.
func (r Runner) sendPool(ctx context.Context, config Config, pool Pool, recipients []string) *poolRun {
	tag, err := newTag(pool.Name)
	run := &poolRun{report: PoolReport{Pool: pool.Name, Stream: pool.Stream, Tag: tag, Seeds: []SeedPlacement{}}}
	if err != nil {
		run.report.SendError = err.Error()
		return run
	}
	err = r.Sender.Send(ctx, Outgoing{
		Pool:   pool,
		From:   "seed-" + pool.Name + "@" + config.FromDomain,
		To:     recipients,
		Tag:    tag,
		Stream: pool.Stream,
	})
	if err != nil {
		run.report.SendError = err.Error()
		return run
	}
	run.sentAt = r.now()
	run.sent = true
	return run
}

// newTag makes the unique id of one pool's message: "seed-<pool>-<16 hex>".
func newTag(pool string) (string, error) {
	random := make([]byte, 8)
	if _, err := rand.Read(random); err != nil {
		return "", fmt.Errorf("make a test id: %w", err)
	}
	return "seed-" + pool + "-" + hex.EncodeToString(random), nil
}

// pollSeed looks for every sent pool's message in one seed mailbox until all
// are found or ctx ends, and returns one placement per pool (in the order of
// runs; a pool that was not sent gets a zero placement the caller ignores).
func (r Runner) pollSeed(ctx context.Context, config Config, seed Seed, runs []*poolRun) []SeedPlacement {
	placements := make([]SeedPlacement, len(runs))
	pending := 0
	for index, run := range runs {
		placements[index] = SeedPlacement{Seed: seed.Name, Folder: FolderMissing}
		if run.sent {
			pending++
		}
	}
	session := &seedSession{runner: r, config: config, seed: seed, runs: runs, placements: placements}
	defer session.drop()
	for pending > 0 {
		pending -= session.lookOnce(ctx)
		if pending == 0 || !sleep(ctx, config.PollInterval) {
			break
		}
	}
	for index, run := range runs {
		if run.sent && placements[index].Folder == FolderMissing {
			placements[index].Error = session.lastError
		}
	}
	return placements
}

// seedSession is the connection to one seed mailbox across the polls of a
// run: it connects when needed and starts over after an error.
type seedSession struct {
	runner     Runner
	config     Config
	seed       Seed
	runs       []*poolRun
	placements []SeedPlacement
	mailbox    Mailbox
	// lastError is the latest problem reaching the seed, for the report.
	lastError string
}

// drop closes the connection, if any.
func (s *seedSession) drop() {
	if s.mailbox != nil {
		ignore(s.mailbox.Close()) // a failed sign-out changes nothing: the connection is abandoned either way
		s.mailbox = nil
	}
}

// lookOnce connects if needed and searches for every message not found yet.
// It returns how many were found; an error drops the connection and is kept
// for the report.
func (s *seedSession) lookOnce(ctx context.Context) int {
	if s.mailbox == nil {
		opened, err := s.runner.Open(ctx, s.seed)
		if err != nil {
			s.lastError = reachError(ctx, err, s.lastError)
			return 0
		}
		s.mailbox = opened
	}
	found, err := s.runner.search(ctx, s.config, s.seed, s.mailbox, s.runs, s.placements)
	if err != nil {
		s.lastError = reachError(ctx, err, s.lastError)
		s.drop()
	}
	return found
}

// search searches the seed mailbox for every pool not found yet and
// returns how many it found. The first error ends the pass.
func (r Runner) search(ctx context.Context, config Config, seed Seed, mailbox Mailbox, runs []*poolRun, placements []SeedPlacement) (int, error) {
	folders, err := mailbox.Folders(ctx)
	if err != nil {
		return 0, fmt.Errorf("list folders of %s: %w", seed.Name, err)
	}
	found := 0
	for index, run := range runs {
		if !run.sent || placements[index].Folder != FolderMissing {
			continue
		}
		for _, folder := range searchOrder(folders) {
			message, err := mailbox.Find(ctx, folder.Name, run.report.Tag)
			if errors.Is(err, ErrNotFound) {
				continue
			}
			if err != nil {
				return found, fmt.Errorf("search %s: %w", seed.Name, err)
			}
			placements[index] = r.placement(config, seed, folder, message, run)
			if config.DeleteAfterRead {
				placements[index].Deleted = mailbox.Delete(ctx, folder.Name, message) == nil
			}
			found++
			break
		}
	}
	return found, nil
}

// placement builds the record of a message found in folder.
func (r Runner) placement(config Config, seed Seed, folder Folder, message *FoundMessage, run *poolRun) SeedPlacement {
	auth := SummarizeAuthentication(message.Header.Values("Authentication-Results"), config.FromDomain, seed.AuthservID)
	return SeedPlacement{
		Seed:          seed.Name,
		Folder:        folder.Label(),
		LatencyMillis: r.now().Sub(run.sentAt).Milliseconds(),
		Auth:          &auth,
		AuthPassed:    auth.Passed(),
	}
}

// reachError is the text to report for a failed connection or search: the
// adapters' errors never carry the password. Once ctx has ended the error is
// only the deadline, so the earlier problem stays.
func reachError(ctx context.Context, err error, previous string) string {
	if ctx.Err() != nil {
		return previous
	}
	return err.Error()
}

// sleep waits for d and reports false when ctx ended first.
func sleep(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// ignore drops an error that nothing can be done about; each call site says
// why.
func ignore(error) {}
