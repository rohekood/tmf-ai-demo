package domain

import (
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaxAttachmentURLLength is the longest attachment url accepted, in characters. Attachments are
// stored in a JSONB column, so there is no column bound to align with.
const MaxAttachmentURLLength = 2048

// ValidateAttachmentURL accepts an empty url (the attachment has no link) or an absolute
// http or https URL with a host of at most MaxAttachmentURLLength characters. Anything else
// (javascript:, data:, vbscript:, mailto:, relative or malformed values, control characters,
// whitespace, an empty host such as https:///x) is a ValidationError: the url is rendered as a
// link by the UI. Keep in step with the other copies; the shared cases are in
// testdata/attachment-url/cases.json.
func ValidateAttachmentURL(raw string) error {
	if raw == "" {
		return nil
	}
	if utf8.RuneCountInString(raw) > MaxAttachmentURLLength {
		return NewValidationError("attachment url must be at most 2048 characters")
	}
	if strings.IndexFunc(raw, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return NewValidationError("attachment url must be an absolute http or https URL")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return NewValidationError("attachment url must be an absolute http or https URL")
	}
	return nil
}
