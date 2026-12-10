package model

import (
	"fmt"
	"strconv"
	"strings"
)

// SRVNullTarget is the SRV target that says a service is not offered at a
// name (RFC 2782; RFC 6186 section 4 uses it for plain-text IMAP and POP3).
const SRVNullTarget = "."

// SRV is one SRV resource record found in DNS.
type SRV struct {
	// Target is the host that serves the service, without trailing dot;
	// SRVNullTarget when the service is not offered.
	Target string
	// Priority is the preference (lower is preferred).
	Priority uint16
	// Weight is the share among records of the same priority.
	Weight uint16
	// Port is the TCP port of the service.
	Port uint16
}

// NormalizeSRVTarget returns target in lower case without trailing dots,
// keeping the null target as ".". It is idempotent.
func NormalizeSRVTarget(target string) string {
	trimmed := strings.ToLower(strings.TrimRight(target, "."))
	if trimmed == "" {
		return SRVNullTarget
	}
	return trimmed
}

// FormatSRVValue returns the value of an SRV record in zone-file order
// without the priority: "<weight> <port> <target>". The priority is
// DNSRecord.Priority and ZoneRecord.Priority, as for MX.
func FormatSRVValue(weight, port uint16, target string) string {
	return fmt.Sprintf("%d %d %s", weight, port, NormalizeSRVTarget(target))
}

// ParseSRVValue is the inverse of FormatSRVValue. The target is
// normalized. Errors: ErrInvalid for anything but three space-separated
// fields with a 16-bit weight, a 16-bit port and a target.
func ParseSRVValue(value string) (weight, port uint16, target string, err error) {
	fields := strings.Fields(value)
	if len(fields) != 3 {
		return 0, 0, "", Invalid("value", "an SRV value is \"<weight> <port> <target>\"")
	}
	parsedWeight, weightErr := strconv.ParseUint(fields[0], 10, 16)
	parsedPort, portErr := strconv.ParseUint(fields[1], 10, 16)
	if weightErr != nil || portErr != nil {
		return 0, 0, "", Invalid("value", "the SRV weight and port are numbers from 0 to 65535")
	}
	target = NormalizeSRVTarget(fields[2])
	if target != SRVNullTarget && (strings.HasPrefix(target, ".") || strings.Contains(target, "..")) {
		return 0, 0, "", Invalid("value", "the SRV target is a host name or \".\"")
	}
	return uint16(parsedWeight), uint16(parsedPort), target, nil
}

// SameSRV reports whether the SRV values (see FormatSRVValue) a and b are
// equal, comparing the target without case or trailing dot. Values that do
// not parse are equal only when identical.
func SameSRV(a, b string) bool {
	weightA, portA, targetA, errA := ParseSRVValue(a)
	weightB, portB, targetB, errB := ParseSRVValue(b)
	if errA != nil || errB != nil {
		return a == b
	}
	return weightA == weightB && portA == portB && targetA == targetB
}
