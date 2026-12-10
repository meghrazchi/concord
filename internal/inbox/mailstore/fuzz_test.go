package mailstore_test

import (
	"strings"
	"testing"

	"github.com/meghrazchi/concord/internal/inbox/mailstore"
)

// FuzzNormalize: Normalize is idempotent, so a principal read back from
// the server compares Equal to the desired one.
func FuzzNormalize(f *testing.F) {
	f.Add("Ana@Example.COM", "b@x.test,A@x.test,b@x.test", "C@x.test,c@x.test", "Bob@x.test,bob@x.test")
	f.Add("", "", "", "")
	f.Add("İ@x.test", "K@x.test,k@x.test", "ß@x.test", "K@x.test,k@x.test")
	f.Fuzz(func(t *testing.T, name, emails, members, grantees string) {
		granteeList := strings.Split(grantees, ",")
		shares := make([]mailstore.Share, 0, len(granteeList))
		for i, grantee := range granteeList {
			shares = append(shares, mailstore.Share{Grantee: grantee, Write: i%2 == 0})
		}
		principal := mailstore.Principal{
			Kind: mailstore.KindAccount, Name: name,
			Emails: strings.Split(emails, ","), Members: strings.Split(members, ","), Shares: shares,
		}
		principal.Normalize()
		q := principal
		q.Emails = append([]string(nil), principal.Emails...)
		q.Members = append([]string(nil), principal.Members...)
		q.Shares = append([]mailstore.Share(nil), principal.Shares...)
		q.Normalize()
		if !principal.Equal(&q) {
			t.Fatalf("Normalize is not idempotent: %#v then %#v", principal, q)
		}
		if principal.Key() != q.Key() {
			t.Fatalf("key changed: %v then %v", principal.Key(), q.Key())
		}
	})
}
