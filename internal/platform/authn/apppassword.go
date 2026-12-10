package authn

// AppPasswordLen is the length of a mailbox app password: 36 characters of
// the lower-case base32 alphabet (a-z, 2-7), the first eight of which find
// the app password in the Mail Core. The Mail Core generates them.
const AppPasswordLen = 36

// ValidAppPassword reports whether s has the shape of an app password, so
// an adapter refuses a malformed one without asking the core.
func ValidAppPassword(s string) bool {
	if len(s) != AppPasswordLen {
		return false
	}
	for i := range len(s) {
		if c := s[i]; (c < 'a' || c > 'z') && (c < '2' || c > '7') {
			return false
		}
	}
	return true
}
