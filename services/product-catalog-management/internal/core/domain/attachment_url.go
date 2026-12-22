package domain

import (
	"net/url"
	"strings"
	"unicode"
)

// ValidateAttachmentURL accepts an empty url (the attachment has no link) or an absolute
// http or https URL with a host. Anything else (javascript:, data:, vbscript:, mailto:,
// relative or malformed values, control characters or whitespace) is a ValidationError:
// the url is rendered as a link by the UI.
func ValidateAttachmentURL(raw string) error {
	if raw == "" {
		return nil
	}
	if strings.IndexFunc(raw, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return NewValidationError("attachment url must be an absolute http or https URL")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return NewValidationError("attachment url must be an absolute http or https URL")
	}
	return nil
}
