package domain_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"tmf/services/party-management/internal/domain"
)

func TestValidateAttachmentURL(t *testing.T) {
	for _, ok := range []string{"", "https://example.com/a.pdf", "http://example.com/a.pdf", "HTTPS://example.com", "http://localhost:8080/x?y=1#z"} {
		assert.NoError(t, domain.ValidateAttachmentURL(ok), ok)
	}
	for _, bad := range []string{
		"javascript:alert(1)", "JaVaScRiPt:alert(1)", "data:text/html,<script>alert(1)</script>",
		"vbscript:msgbox(1)", "mailto:a@b.c", "ftp://example.com/a", "/relative/a.pdf", "//example.com/a",
		"not a url", "https://", " https://example.com", "https://exa mple.com", "java\nscript:alert(1)",
		"https://example.com/\x00", "http://[::1", "%zz",
	} {
		assert.ErrorIs(t, domain.ValidateAttachmentURL(bad), domain.ErrInvalidAttachmentURL, bad)
	}
}
