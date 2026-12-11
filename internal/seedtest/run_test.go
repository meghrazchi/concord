package seedtest_test

import (
	"context"
	"errors"
	"net/textproto"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/seedtest"
)

const passingHeader = "mx.example.net; dkim=pass header.d=concord.example; spf=pass smtp.mailfrom=concord.example; dmarc=pass header.from=concord.example"

// fakeSender records what was sent and fails for chosen pools.
type fakeSender struct {
	mu     sync.Mutex
	sent   []seedtest.Outgoing
	failOn map[string]error
}

func (f *fakeSender) Send(_ context.Context, message seedtest.Outgoing) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.failOn[message.Pool.Name]; err != nil {
		return err
	}
	f.sent = append(f.sent, message)
	return nil
}

// fakeMailbox holds messages by folder; a message is visible once its tag
// is known to the fake (the tag is looked up in "placed").
type fakeMailbox struct {
	mu       sync.Mutex
	folders  []seedtest.Folder
	messages map[string]map[string]textproto.MIMEHeader // folder -> tag prefix -> header
	deleted  []string
	findErr  error
	foldErr  error
	closed   bool
}

func (m *fakeMailbox) Folders(context.Context) ([]seedtest.Folder, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.folders, m.foldErr
}

func (m *fakeMailbox) Find(_ context.Context, folder, tag string) (*seedtest.FoundMessage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.findErr != nil {
		return nil, m.findErr
	}
	for prefix, header := range m.messages[folder] {
		if strings.HasPrefix(tag, prefix) {
			return &seedtest.FoundMessage{ID: 1, Header: header}, nil
		}
	}
	return nil, seedtest.ErrNotFound
}

func (m *fakeMailbox) Delete(_ context.Context, folder string, _ *seedtest.FoundMessage) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.deleted = append(m.deleted, folder)
	return nil
}

func (m *fakeMailbox) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
	return nil
}

func header(authResults string) textproto.MIMEHeader {
	h := textproto.MIMEHeader{}
	if authResults != "" {
		h.Add("Authentication-Results", authResults)
	}
	return h
}

func baseConfig() seedtest.Config {
	return seedtest.Config{
		Pools: []seedtest.Pool{{Name: "tx", Stream: "transactional"}, {Name: "mkt", Stream: "marketing"}},
		Seeds: []seedtest.Seed{
			{Name: "gmail", Address: "seed@gmail.example", Password: "x"},
			{Name: "yahoo", Address: "seed@yahoo.example", Password: "x"},
		},
		FromDomain: "concord.example", Deadline: 300 * time.Millisecond, PollInterval: 10 * time.Millisecond,
		DeleteAfterRead: true, MaxBadFraction: 0.25,
	}
}

func opener(boxes map[string]*fakeMailbox) seedtest.MailboxOpener {
	return func(_ context.Context, seed seedtest.Seed) (seedtest.Mailbox, error) {
		box, ok := boxes[seed.Name]
		if !ok {
			return nil, errors.New("sign in failed: invalid credentials")
		}
		return box, nil
	}
}

func inboxBox(authResults string) *fakeMailbox {
	return &fakeMailbox{
		folders:  []seedtest.Folder{{Name: "INBOX"}, {Name: "Spam", Attributes: []string{`\Junk`}}},
		messages: map[string]map[string]textproto.MIMEHeader{"INBOX": {"seed-": header(authResults)}},
	}
}

func TestRunRecordsPlacementAuthAndLatency(t *testing.T) {
	t.Parallel()
	sender := &fakeSender{}
	spam := &fakeMailbox{
		folders:  []seedtest.Folder{{Name: "INBOX"}, {Name: "Spam", Attributes: []string{`\Junk`}}},
		messages: map[string]map[string]textproto.MIMEHeader{"Spam": {"seed-mkt": header(passingHeader)}, "INBOX": {"seed-tx": header(passingHeader)}},
	}
	boxes := map[string]*fakeMailbox{"gmail": inboxBox(passingHeader), "yahoo": spam}
	config := baseConfig()
	config.MaxBadFraction = 1
	report, err := seedtest.Runner{Sender: sender, Open: opener(boxes)}.Run(t.Context(), config)
	require.NoError(t, err)

	require.Len(t, sender.sent, 2)
	assert.Equal(t, "seed-tx@concord.example", sender.sent[0].From)
	assert.Equal(t, []string{"seed@gmail.example", "seed@yahoo.example"}, sender.sent[0].To)
	assert.NotEqual(t, sender.sent[0].Tag, sender.sent[1].Tag, "every pool has its own tag")
	assert.True(t, strings.HasPrefix(sender.sent[1].Tag, "seed-mkt-"))

	require.Len(t, report.Pools, 2)
	tx, mkt := report.Pools[0], report.Pools[1]
	assert.Equal(t, "inbox", tx.Seeds[0].Folder)
	assert.Equal(t, "inbox", tx.Seeds[1].Folder)
	assert.Equal(t, "spam", mkt.Seeds[1].Folder)
	assert.True(t, tx.Seeds[0].AuthPassed)
	assert.Equal(t, "concord.example", tx.Seeds[0].Auth.DKIMDomain)
	assert.GreaterOrEqual(t, tx.Seeds[0].LatencyMillis, int64(0))
	assert.True(t, tx.Seeds[0].Deleted)
	assert.Equal(t, []string{"INBOX", "INBOX"}, boxes["gmail"].deleted)
	assert.True(t, boxes["gmail"].closed, "the connection is closed at the end")
	assert.True(t, report.Passed, report.Failures)
}

func TestRunKeepsMessagesWhenDeleteIsOff(t *testing.T) {
	t.Parallel()
	boxes := map[string]*fakeMailbox{"gmail": inboxBox(passingHeader), "yahoo": inboxBox(passingHeader)}
	config := baseConfig()
	config.DeleteAfterRead = false
	report, err := seedtest.Runner{Sender: &fakeSender{}, Open: opener(boxes)}.Run(t.Context(), config)
	require.NoError(t, err)
	assert.Empty(t, boxes["gmail"].deleted)
	assert.False(t, report.Pools[0].Seeds[0].Deleted)
	assert.True(t, report.Passed)
}

func TestRunMissingMessageFailsAtTheDeadline(t *testing.T) {
	t.Parallel()
	empty := &fakeMailbox{folders: []seedtest.Folder{{Name: "INBOX"}}}
	boxes := map[string]*fakeMailbox{"gmail": inboxBox(passingHeader), "yahoo": empty}
	config := baseConfig()
	config.Deadline = 100 * time.Millisecond
	report, err := seedtest.Runner{Sender: &fakeSender{}, Open: opener(boxes)}.Run(t.Context(), config)
	require.NoError(t, err)
	missing := report.Pools[0].Seeds[1]
	assert.Equal(t, "missing", missing.Folder)
	assert.Nil(t, missing.Auth)
	assert.False(t, report.Passed)
	assert.InDelta(t, 0.5, report.Pools[0].BadFraction, 1e-9)
}

func TestRunReportsAnUnreachableSeedWithoutTheSecret(t *testing.T) {
	t.Parallel()
	boxes := map[string]*fakeMailbox{"gmail": inboxBox(passingHeader)}
	config := baseConfig()
	config.Deadline = 80 * time.Millisecond
	report, err := seedtest.Runner{Sender: &fakeSender{}, Open: opener(boxes)}.Run(t.Context(), config)
	require.NoError(t, err)
	got := report.Pools[0].Seeds[1]
	assert.Equal(t, "missing", got.Folder)
	assert.Equal(t, "sign in failed: invalid credentials", got.Error)
}

func TestRunReconnectsAfterASearchError(t *testing.T) {
	t.Parallel()
	attempts := 0
	var mu sync.Mutex
	open := func(_ context.Context, _ seedtest.Seed) (seedtest.Mailbox, error) {
		mu.Lock()
		defer mu.Unlock()
		attempts++
		box := inboxBox(passingHeader)
		if attempts == 1 {
			box.findErr = errors.New("connection reset")
		}
		return box, nil
	}
	config := baseConfig()
	config.Seeds = config.Seeds[:1]
	config.Pools = config.Pools[:1]
	report, err := seedtest.Runner{Sender: &fakeSender{}, Open: open}.Run(t.Context(), config)
	require.NoError(t, err)
	assert.Equal(t, "inbox", report.Pools[0].Seeds[0].Folder)
	assert.Equal(t, 2, attempts)
}

func TestRunFailsAPoolThatWasNotSent(t *testing.T) {
	t.Parallel()
	sender := &fakeSender{failOn: map[string]error{"mkt": errors.New("submission sign-in failed")}}
	boxes := map[string]*fakeMailbox{"gmail": inboxBox(passingHeader), "yahoo": inboxBox(passingHeader)}
	config := baseConfig()
	report, err := seedtest.Runner{Sender: sender, Open: opener(boxes)}.Run(t.Context(), config)
	require.NoError(t, err)
	assert.Equal(t, "submission sign-in failed", report.Pools[1].SendError)
	assert.Empty(t, report.Pools[1].Seeds)
	assert.False(t, report.Passed)
	assert.Equal(t, "inbox", report.Pools[0].Seeds[0].Folder, "the other pool is still tested")
}

func TestRunFailsOnUnalignedAuthenticationInTheInbox(t *testing.T) {
	t.Parallel()
	unaligned := "mx.example.net; dkim=pass header.d=esp.example; spf=pass smtp.mailfrom=esp.example; dmarc=pass"
	boxes := map[string]*fakeMailbox{"gmail": inboxBox(unaligned), "yahoo": inboxBox(passingHeader)}
	config := baseConfig()
	config.MaxBadFraction = 1
	report, err := seedtest.Runner{Sender: &fakeSender{}, Open: opener(boxes)}.Run(t.Context(), config)
	require.NoError(t, err)
	assert.False(t, report.Passed)
	assert.Contains(t, strings.Join(report.Failures, "\n"), "pool tx at gmail")
}

func TestRunFailsOnAMessageWithoutAuthenticationResults(t *testing.T) {
	t.Parallel()
	boxes := map[string]*fakeMailbox{"gmail": inboxBox(""), "yahoo": inboxBox(passingHeader)}
	config := baseConfig()
	config.MaxBadFraction = 1
	report, err := seedtest.Runner{Sender: &fakeSender{}, Open: opener(boxes)}.Run(t.Context(), config)
	require.NoError(t, err)
	assert.False(t, report.Passed)
	assert.Equal(t, "missing", report.Pools[0].Seeds[0].Auth.DMARC)
}

func TestRunStopsWhenTheContextEnds(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	empty := &fakeMailbox{folders: []seedtest.Folder{{Name: "INBOX"}}}
	config := baseConfig()
	config.Deadline = time.Hour
	report, err := seedtest.Runner{Sender: &fakeSender{}, Open: opener(map[string]*fakeMailbox{"gmail": empty, "yahoo": empty})}.Run(ctx, config)
	require.NoError(t, err)
	assert.False(t, report.Passed)
}

func TestConfigValidation(t *testing.T) {
	t.Parallel()
	mutations := map[string]func(*seedtest.Config){
		"no pools":            func(c *seedtest.Config) { c.Pools = nil },
		"no seeds":            func(c *seedtest.Config) { c.Seeds = nil },
		"no domain":           func(c *seedtest.Config) { c.FromDomain = "" },
		"domain with address": func(c *seedtest.Config) { c.FromDomain = "a@b.example" },
		"no deadline":         func(c *seedtest.Config) { c.Deadline = 0 },
		"no poll interval":    func(c *seedtest.Config) { c.PollInterval = 0 },
		"fraction below 0":    func(c *seedtest.Config) { c.MaxBadFraction = -0.1 },
		"fraction above 1":    func(c *seedtest.Config) { c.MaxBadFraction = 1.1 },
	}
	require.NoError(t, baseConfig().Validate())
	for name, mutate := range mutations {
		config := baseConfig()
		mutate(&config)
		require.Error(t, config.Validate(), name)
		_, err := seedtest.Runner{}.Run(t.Context(), config)
		assert.Error(t, err, name)
	}
}

func TestStreamForPool(t *testing.T) {
	t.Parallel()
	assert.Equal(t, seedtest.StreamMarketing, seedtest.StreamForPool("mkt"))
	for _, pool := range []string{"tx", "probation", "ded_acme"} {
		assert.Equal(t, seedtest.StreamTransactional, seedtest.StreamForPool(pool))
	}
}
