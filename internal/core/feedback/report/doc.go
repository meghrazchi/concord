// Package report parses the deliverability feedback reports mailbox
// providers send to a domain's rua addresses: DMARC aggregate reports
// (RFC 7489 appendix C, XML) and SMTP TLS reports (RFC 8460, JSON),
// delivered gzip-compressed, zip-compressed or plain.
//
// Threat model: every byte comes from the internet. Anyone can send a
// "report" to a published rua address, so the input may be a
// decompression bomb, an XML entity expansion or external-entity attack,
// deeply nested or huge documents, or well-formed documents with absurd
// values. The package therefore
//
//   - bounds the raw input (MaxRawBytes) and the decompressed output
//     (MaxDecodedBytes) with limited readers, accepts a single gzip member
//     or a zip archive of exactly one regular, unencrypted stored or
//     deflated file, and refuses nested compression;
//   - streams XML once with a strict decoder before decoding it, refusing
//     any DOCTYPE or other directive, processing instructions other than
//     the XML declaration, undeclared entities, more than one root, and
//     documents past the depth, element, attribute and text limits;
//   - pre-scans JSON for depth and token count before decoding it;
//   - validates every field it keeps (names, IDs, IPs, counts, a plausible
//     period) and never echoes input in its errors.
//
// The parsers do not decide which tenant a report belongs to: the caller
// maps it through the HMAC token of the recipient address and keeps only
// the rows about that domain (AggregateDMARC, AggregateTLS). Parsed text
// such as the reporter's name is sanitized but stays untrusted.
package report
