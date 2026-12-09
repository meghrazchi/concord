package search

import (
	"slices"
	"strings"
	"time"

	"github.com/meghrazchi/concord/internal/search/query"
)

// Record is the flat form of a Document that backends store: the fields
// of the document plus the derived word and domain lists the query
// language filters on. Field names are the attribute names in the
// backend; every backend derives them through Record, so all of them match
// the same messages for the same query.
type Record struct {
	ID              string   `json:"id"`
	OrgID           string   `json:"org_id"`
	MailboxID       string   `json:"mailbox_id"`
	MessageID       string   `json:"message_id"`
	ThreadID        string   `json:"thread_id"`
	Folder          string   `json:"folder"`
	FromName        string   `json:"from_name"`
	FromAddress     string   `json:"from_address"`
	FromDomains     []string `json:"from_domains"`
	FromTerms       []string `json:"from_terms"`
	ToNames         []string `json:"to_names"`
	ToAddresses     []string `json:"to_addresses"`
	ToDomains       []string `json:"to_domains"`
	ToTerms         []string `json:"to_terms"`
	Subject         string   `json:"subject"`
	SubjectTerms    []string `json:"subject_terms"`
	Text            string   `json:"text"`
	AttachmentTypes []string `json:"attachment_types"`
	HasAttachment   bool     `json:"has_attachment"`
	Tags            []string `json:"tags"`
	Unread          bool     `json:"unread"`
	Starred         bool     `json:"starred"`
	SizeBytes       int64    `json:"size_bytes"`
	// ReceivedAt is in Unix seconds.
	ReceivedAt int64 `json:"received_at"`
}

// Attribute names of Record, for backends that filter on them.
const (
	AttrID              = "id"
	AttrOrgID           = "org_id"
	AttrMailboxID       = "mailbox_id"
	AttrFolder          = "folder"
	AttrFromName        = "from_name"
	AttrFromAddress     = "from_address"
	AttrFromDomains     = "from_domains"
	AttrFromTerms       = "from_terms"
	AttrToNames         = "to_names"
	AttrToAddresses     = "to_addresses"
	AttrToDomains       = "to_domains"
	AttrToTerms         = "to_terms"
	AttrSubject         = "subject"
	AttrSubjectTerms    = "subject_terms"
	AttrText            = "text"
	AttrAttachmentTypes = "attachment_types"
	AttrHasAttachment   = "has_attachment"
	AttrTags            = "tags"
	AttrUnread          = "unread"
	AttrStarred         = "starred"
	AttrSizeBytes       = "size_bytes"
	AttrReceivedAt      = "received_at"
)

// SearchableAttributes are matched by free text, most important first.
// The derived lists and identifiers are not: they exist for filters.
var SearchableAttributes = []string{AttrSubject, AttrFromName, AttrFromAddress, AttrToNames, AttrText}

// FilterableAttributes are the attributes filters may test.
var FilterableAttributes = []string{
	AttrOrgID, AttrMailboxID, AttrFolder, AttrFromAddress, AttrFromDomains, AttrFromTerms,
	AttrToAddresses, AttrToDomains, AttrToTerms, AttrSubjectTerms, AttrAttachmentTypes,
	AttrHasAttachment, AttrTags, AttrUnread, AttrStarred, AttrSizeBytes, AttrReceivedAt,
}

// SortableAttributes may order results.
var SortableAttributes = []string{AttrReceivedAt, AttrSizeBytes}

// DisplayedAttributes are returned with hits: never the body text or the
// derived lists.
var DisplayedAttributes = []string{
	AttrID, AttrOrgID, AttrMailboxID, "message_id", "thread_id", AttrFolder, AttrFromName,
	AttrFromAddress, AttrSubject, AttrHasAttachment, AttrUnread, AttrStarred, AttrSizeBytes, AttrReceivedAt,
}

// Record returns the stored form of a normalised document.
func (d Document) Record() Record {
	record := Record{
		ID: d.ID(), OrgID: d.OrgID, MailboxID: d.MailboxID, MessageID: d.MessageID,
		ThreadID: d.ThreadID, Folder: d.Folder,
		FromName: d.From.Name, FromAddress: d.From.Address,
		FromDomains: Domains(d.From.Address),
		FromTerms:   capped(nil, PartyTerms(d.From), MaxFromTerms),
		Subject:     d.Subject, SubjectTerms: capped(nil, query.Terms(d.Subject), MaxSubjectTerms),
		Text:            d.Text,
		AttachmentTypes: nonNil(d.AttachmentTypes), HasAttachment: d.HasAttachment,
		Tags:   nonNil(d.Tags),
		Unread: d.Unread, Starred: d.Starred, SizeBytes: d.SizeBytes,
		ReceivedAt: d.ReceivedAt.Unix(),
		ToNames:    []string{}, ToAddresses: []string{}, ToDomains: []string{},
	}
	for _, address := range d.To {
		if address.Name != "" {
			record.ToNames = append(record.ToNames, address.Name)
		}
		if address.Address != "" && !slices.Contains(record.ToAddresses, address.Address) {
			record.ToAddresses = append(record.ToAddresses, address.Address)
		}
		for _, dom := range Domains(address.Address) {
			if !slices.Contains(record.ToDomains, dom) {
				record.ToDomains = append(record.ToDomains, dom)
			}
		}
		record.ToTerms = capped(record.ToTerms, PartyTerms(address), MaxToTerms)
	}
	record.ToTerms = nonNil(record.ToTerms)
	return record
}

// Hit returns the hit a record is shown as.
func (r Record) Hit() Hit {
	return Hit{
		Ref:      Ref{OrgID: r.OrgID, MailboxID: r.MailboxID, MessageID: r.MessageID},
		ThreadID: r.ThreadID, Folder: r.Folder, FromName: r.FromName, FromAddress: r.FromAddress,
		Subject: r.Subject, ReceivedAt: time.Unix(r.ReceivedAt, 0).UTC(), Unread: r.Unread,
		Starred: r.Starred, HasAttachment: r.HasAttachment, SizeBytes: r.SizeBytes,
	}
}

// PartyTerms are the words from: and to: match without an '@': the words
// of the display name and of the address's local part.
func PartyTerms(a Address) []string {
	local, _, _ := strings.Cut(a.Address, "@")
	return append(query.Terms(a.Name), query.Terms(local)...)
}

// Domains returns the domain of an address and its parent domains with at
// least two labels ("a.b.example.org" → itself, "b.example.org",
// "example.org"), so from:example.org matches mail from its subdomains.
func Domains(address string) []string {
	_, domain, ok := strings.Cut(address, "@")
	if !ok || domain == "" {
		return []string{}
	}
	out := []string{domain}
	for len(out) < MaxDomains {
		_, parent, ok := strings.Cut(domain, ".")
		if !ok || !strings.Contains(parent, ".") {
			break
		}
		out = append(out, parent)
		domain = parent
	}
	return out
}

// capped appends the values of add not yet in dst, up to limit values.
func capped(dst, add []string, limit int) []string {
	for _, v := range add {
		if len(dst) == limit {
			break
		}
		if !slices.Contains(dst, v) {
			dst = append(dst, v)
		}
	}
	return nonNil(dst)
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
