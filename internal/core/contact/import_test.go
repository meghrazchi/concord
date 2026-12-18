package contact_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/contact"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

const importHeader = "email,consent_source,consent_at,consent_ip,timezone,first_name\n"

func (f fixture) runImport(t *testing.T, principal model.Principal, csv string, provenance model.Provenance) model.ImportJob {
	t.Helper()
	job, err := f.svc.SubmitImport(t.Context(), principal, contact.ImportInput{CSV: []byte(csv), Provenance: provenance})
	require.NoError(t, err)
	assert.Equal(t, model.ImportQueued, job.Status)
	claimed, err := f.runner.RunOnce(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, claimed)
	done, err := f.svc.GetImportJob(t.Context(), principal, job.ID)
	require.NoError(t, err)
	return done
}

func TestImportKnownProvenanceSubscribes(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	fix.suppress(t, fix.orgA, "bounced@example.com", model.SuppressHardBounce)
	csv := importHeader +
		"ada@example.com,signup_form,2026-11-01T10:00:00Z,203.0.113.7,Europe/Berlin,Ada\n" +
		"BOB@example.com,import,2026-11-02,,,Bob\n" +
		"ada@example.com,import,2026-11-02,,,Again\n" +
		"not-an-email,import,2026-11-02,,,X\n" +
		"cy@example.com,import,tomorrow,,,Cy\n" +
		"dee@example.com,import,2026-11-02,,Mars/Base,Dee\n" +
		"bounced@example.com,import,2026-11-02,,,Bo\n" +
		"short,row\n\n"
	done := fix.runImport(t, fix.adminA, csv, model.ProvenanceKnown)

	assert.Equal(t, model.ImportSucceeded, done.Status)
	assert.Empty(t, done.FailureCode)
	assert.Equal(t, 8, done.TotalRows)
	assert.Equal(t, 3, done.Created)
	assert.Zero(t, done.Updated)
	assert.Equal(t, 1, done.Duplicates)
	assert.Equal(t, 4, done.Invalid)
	assert.Equal(t, 1, done.Suppressed)
	assert.False(t, done.FinishedAt.IsZero())
	codes := make([]string, 0, len(done.Errors))
	for _, rowError := range done.Errors {
		codes = append(codes, rowError.Code)
	}
	assert.ElementsMatch(t, []string{
		model.ImportRowDuplicate, model.ImportRowInvalidEmail, model.ImportRowInvalidConsent,
		model.ImportRowInvalidTimezone, model.ImportRowMalformed,
	}, codes)

	page, err := fix.svc.ListContacts(t.Context(), fix.adminA, model.ContactFilter{}, model.PageRequest{})
	require.NoError(t, err)
	statuses := map[string]model.ContactStatus{}
	for i := range page.Items {
		statuses[page.Items[i].Email] = page.Items[i].Status
	}
	assert.Equal(t, map[string]model.ContactStatus{
		"ada@example.com": model.ContactSubscribed, "BOB@example.com": model.ContactSubscribed,
		"bounced@example.com": model.ContactBounced,
	}, statuses)
	_, err = fix.blobs.Get(t.Context(), fix.orgA, "contact-imports/"+string(done.ID)+".csv")
	require.ErrorIs(t, err, model.ErrNotFound, "the file is deleted once the job is done")
}

func TestImportUnknownProvenanceStaysPending(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	done := fix.runImport(t, fix.adminA, importHeader+"ada@example.com,signup_form,2026-11-01,,,Ada\n", "")
	require.Equal(t, model.ImportSucceeded, done.Status)
	found, err := fix.stores.Contacts.FindContactByEmail(t.Context(), fix.orgA, "ada@example.com")
	require.NoError(t, err)
	assert.Equal(t, model.ContactPending, found.Status)
	assert.Equal(t, map[string]any{"first_name": "Ada"}, found.Attributes)

	again := fix.runImport(t, fix.adminA, importHeader+"ada@example.com,signup_form,2026-11-05,,,Ada B\n", model.ProvenanceKnown)
	assert.Equal(t, 1, again.Updated)
	found, err = fix.stores.Contacts.FindContactByEmail(t.Context(), fix.orgA, "ada@example.com")
	require.NoError(t, err)
	assert.Equal(t, model.ContactPending, found.Status, "a re-import does not subscribe an existing contact")
}

func TestImportBatchesPastTheBatchSize(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	var rows strings.Builder
	rows.WriteString("email,consent_source,consent_at\n")
	for i := range contact.ImportBatchSize + 25 {
		fmt.Fprintf(&rows, "user%d@example.com,import,2026-11-02\n", i)
	}
	done := fix.runImport(t, fix.adminA, rows.String(), model.ProvenanceKnown)
	assert.Equal(t, model.ImportSucceeded, done.Status)
	assert.Equal(t, contact.ImportBatchSize+25, done.Created)
}

func TestSubmitImportRefusals(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	ctx := t.Context()
	tests := []struct {
		name string
		csv  string
	}{
		{"consent column missing", "email,consent_source\nada@example.com,import\n"},
		{"empty file", ""},
		{"duplicate column", "email,email,consent_source,consent_at\n"},
		{"too many rows", "email,consent_source,consent_at\n" + strings.Repeat("\n", contact.MaxImportRows+5)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := fix.svc.SubmitImport(ctx, fix.adminA, contact.ImportInput{CSV: []byte(tt.csv)})
			require.ErrorIs(t, err, model.ErrInvalid)
		})
	}
	_, err := fix.svc.SubmitImport(ctx, fix.adminA, contact.ImportInput{CSV: make([]byte, contact.MaxImportBytes+1)})
	var rejection *model.RejectionError
	require.ErrorAs(t, err, &rejection)
	assert.Equal(t, reason.MessageTooLarge, rejection.Reason)

	_, err = fix.svc.SubmitImport(ctx, fix.adminA, contact.ImportInput{CSV: []byte(importHeader), Provenance: "sure"})
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = fix.svc.SubmitImport(ctx, fix.readerA, contact.ImportInput{CSV: []byte(importHeader)})
	require.ErrorIs(t, err, model.ErrPermissionDenied)
}

func TestImportOfOnlyBadRowsStillFinishes(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	done := fix.runImport(t, fix.adminA, importHeader, model.ProvenanceKnown)
	assert.Equal(t, model.ImportFailed, done.Status)
	assert.Equal(t, model.ImportFailureNoData, done.FailureCode)
}

func TestImportJobIsolationAndIdempotency(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	ctx := t.Context()
	input := contact.ImportInput{CSV: []byte(importHeader + "ada@example.com,import,2026-11-01,,,Ada\n"), IdempotencyKey: "imp-1"}
	first, err := fix.svc.SubmitImport(ctx, fix.adminA, input)
	require.NoError(t, err)
	replay, err := fix.svc.SubmitImport(ctx, fix.adminA, input)
	require.NoError(t, err)
	assert.Equal(t, first.ID, replay.ID)
	input.CSV = append(input.CSV, "bob@example.com,import,2026-11-01,,,Bob\n"...)
	_, err = fix.svc.SubmitImport(ctx, fix.adminA, input)
	require.ErrorIs(t, err, model.ErrIdempotencyConflict)

	_, err = fix.svc.GetImportJob(ctx, fix.adminB, first.ID)
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = fix.svc.GetImportJob(ctx, model.Principal{OrgID: fix.orgA}, first.ID)
	require.ErrorIs(t, err, model.ErrPermissionDenied)
}

func TestRunnerGivesUpAfterTooManyAttempts(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	ctx := t.Context()
	job, err := fix.svc.SubmitImport(ctx, fix.adminA, contact.ImportInput{CSV: []byte(importHeader + "ada@example.com,import,2026-11-01,,,Ada\n")})
	require.NoError(t, err)
	// A runner that keeps dying leaves the lease to run out each time.
	for range contact.MaxImportAttempts {
		_, err := fix.store.Stores().Contacts.ClaimImportJobs(ctx, fix.clock.Now(), time.Minute, 1)
		require.NoError(t, err)
		fix.clock.Advance(2 * time.Minute)
	}
	claimed, err := fix.runner.RunOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, claimed)
	done, err := fix.svc.GetImportJob(ctx, fix.adminA, job.ID)
	require.NoError(t, err)
	assert.Equal(t, model.ImportFailed, done.Status)
	assert.Equal(t, model.ImportFailureAbandoned, done.FailureCode)
}

func TestRunnerFailsAJobWhoseFileIsGone(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	ctx := t.Context()
	job, err := fix.svc.SubmitImport(ctx, fix.adminA, contact.ImportInput{CSV: []byte(importHeader + "ada@example.com,import,2026-11-01,,,Ada\n")})
	require.NoError(t, err)
	require.NoError(t, fix.blobs.Delete(ctx, fix.orgA, job.BlobKey))
	_, err = fix.runner.RunOnce(ctx)
	require.NoError(t, err)
	done, err := fix.svc.GetImportJob(ctx, fix.adminA, job.ID)
	require.NoError(t, err)
	assert.Equal(t, model.ImportFailureUnreadable, done.FailureCode)
}

func TestRunnerConfigIsValidated(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	_, err := contact.NewRunner(contact.RunnerDeps{
		Contacts: fix.stores.Contacts, Tx: fix.store, Blobs: fix.blobs, IDs: nil, Clock: fix.clock,
	}, contact.RunnerConfig{})
	require.Error(t, err)
}
