package domain_test

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/party-management/internal/domain"
)

type urlCase struct {
	Name        string `json:"name"`
	Input       string `json:"input"`
	Prefix      string `json:"prefix"`
	Pad         string `json:"pad"`
	TotalLength int    `json:"totalLength"`
	Valid       bool   `json:"valid"`
}

func (c urlCase) value() string {
	if c.Pad == "" {
		return c.Input
	}
	return c.Prefix + strings.Repeat(c.Pad, c.TotalLength-len([]rune(c.Prefix)))
}

// The table is shared with product-catalog-management and the self-service (safeHref).
func TestValidateAttachmentURL_SharedCases(t *testing.T) {
	raw, err := os.ReadFile("../../../../testdata/attachment-url/cases.json")
	require.NoError(t, err)
	var fixture struct {
		MaxLength int       `json:"maxLength"`
		Cases     []urlCase `json:"cases"`
	}
	require.NoError(t, json.Unmarshal(raw, &fixture))
	require.Equal(t, domain.MaxAttachmentURLLength, fixture.MaxLength)
	require.NotEmpty(t, fixture.Cases)
	for _, c := range fixture.Cases {
		t.Run(c.Name, func(t *testing.T) {
			err := domain.ValidateAttachmentURL(c.value())
			if c.Valid {
				assert.NoError(t, err)
			} else {
				assert.ErrorIs(t, err, domain.ErrInvalidAttachmentURL)
			}
		})
	}
}

func TestValidateAttachmentRef(t *testing.T) {
	long := strings.Repeat("a", domain.MaxAttachmentURLLength)
	for _, c := range []struct {
		name, refType, refID string
		ok                   bool
	}{
		{"both empty", "", "", true},
		{"internal uuid", "Internal", "11111111-1111-1111-1111-111111111111", true},
		{"s3 https url", "S3", "https://example.com/a.pdf", true},
		{"s3 uri", "S3", "s3://bucket/key/photo.jpg", true},
		{"s3 uri uppercase", "S3", "S3://bucket/key", true},
		{"bare key", "S3", "bucket/key/photo.jpg", true},
		{"refId at the maximum", "S3", long, true},
		{"unknown refType", "Dropbox", "x", false},
		{"lowercase refType", "s3", "x", false},
		{"javascript refId", "S3", "javascript:alert(1)", false},
		{"data refId", "Internal", "data:text/html,x", false},
		{"ftp refId", "S3", "ftp://example.com/a", false},
		{"s3 without bucket", "S3", "s3://", false},
		{"s3 with empty bucket", "S3", "s3:///key", false},
		{"https without host", "S3", "https:///x", false},
		{"refId with space", "S3", "a b", false},
		{"refId with control", "S3", "a\x00b", false},
		{"refId too long", "S3", long + "a", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := domain.ValidateAttachmentRef(c.refType, c.refID)
			if c.ok {
				assert.NoError(t, err)
			} else {
				assert.ErrorIs(t, err, domain.ErrInvalidAttachmentRef)
			}
		})
	}
}
