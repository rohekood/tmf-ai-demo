package domain

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

// The table is shared with party-management and the self-service (safeHref).
func TestValidateAttachmentURL_SharedCases(t *testing.T) {
	raw, err := os.ReadFile("../../../../../testdata/attachment-url/cases.json")
	require.NoError(t, err)
	var fixture struct {
		MaxLength int       `json:"maxLength"`
		Cases     []urlCase `json:"cases"`
	}
	require.NoError(t, json.Unmarshal(raw, &fixture))
	require.Equal(t, MaxAttachmentURLLength, fixture.MaxLength)
	require.NotEmpty(t, fixture.Cases)
	for _, c := range fixture.Cases {
		t.Run(c.Name, func(t *testing.T) {
			err := ValidateAttachmentURL(c.value())
			if c.Valid {
				assert.NoError(t, err)
			} else {
				assert.ErrorIs(t, err, ErrInvalidInput)
				var ve *ValidationError
				assert.ErrorAs(t, err, &ve)
			}
		})
	}
}

func TestValidateChangedAttachments(t *testing.T) {
	legacy := Attachment{ID: "a", Name: "old", URL: "javascript:alert(1)"}
	o := &ProductOffering{Attachments: []Attachment{legacy}}

	assert.NoError(t, o.ValidateChangedAttachments([]Attachment{legacy}), "identical to a stored attachment")
	assert.Error(t, o.ValidateChangedAttachments(nil), "no stored attachment")
	assert.Error(t, o.ValidateAttachments())
	assert.Error(t, o.ValidateChangedAttachments([]Attachment{{ID: "a", Name: "old", URL: "javascript:alert(2)"}}), "differs from the stored one")
	assert.Error(t, o.ValidateChangedAttachments([]Attachment{{ID: "a", Name: "other", URL: legacy.URL}}), "differs by one field")
}
