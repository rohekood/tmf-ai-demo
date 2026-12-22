package domain

import (
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaxAttachmentURLLength is the longest attachment url (and refId) accepted, in characters. It
// matches the party_attachments.ref_id column (VARCHAR(2048), migration 000014).
const MaxAttachmentURLLength = 2048

// Attachment reference types.
const (
	AttachmentRefInternal = "Internal"
	AttachmentRefS3       = "S3"
)

var uriScheme = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.\-]*:`)

// isS3URI reports whether ref is an s3://bucket[/key] object reference (the form S3 refIds use).
func isS3URI(ref string) bool {
	rest, ok := strings.CutPrefix(strings.ToLower(ref), "s3://")
	return ok && rest != "" && rest[0] != '/'
}

func hasSpaceOrControl(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0
}

// ValidateAttachmentURL accepts an empty url (the attachment has no link) or an absolute
// http or https URL with a host of at most MaxAttachmentURLLength characters. Anything else
// (javascript:, data:, vbscript:, mailto:, relative or malformed values, control characters,
// whitespace, an empty host such as https:///x) yields ErrInvalidAttachmentURL: the url is
// rendered as a link by the UI. Keep in step with the other copies; the shared cases are in
// testdata/attachment-url/cases.json.
func ValidateAttachmentURL(raw string) error {
	if raw == "" {
		return nil
	}
	if utf8.RuneCountInString(raw) > MaxAttachmentURLLength || hasSpaceOrControl(raw) {
		return ErrInvalidAttachmentURL
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return ErrInvalidAttachmentURL
	}
	return nil
}

// ValidateAttachmentRef checks the polymorphic reference of an attachment: refType is empty
// (defaulted by the handler), "Internal" or "S3"; refId is at most MaxAttachmentURLLength
// characters without whitespace or control characters, and when it carries a URI scheme it
// must be a safe http(s) URL or an s3:// object reference (so refType S3 with a javascript:
// refId is rejected). A bare object key or UUID has no scheme and passes. Violations yield
// ErrInvalidAttachmentRef.
func ValidateAttachmentRef(refType, refID string) error {
	switch refType {
	case "", AttachmentRefInternal, AttachmentRefS3:
	default:
		return ErrInvalidAttachmentRef
	}
	if refID == "" {
		return nil
	}
	if utf8.RuneCountInString(refID) > MaxAttachmentURLLength || hasSpaceOrControl(refID) {
		return ErrInvalidAttachmentRef
	}
	if !uriScheme.MatchString(refID) || isS3URI(refID) || ValidateAttachmentURL(refID) == nil {
		return nil
	}
	return ErrInvalidAttachmentRef
}
