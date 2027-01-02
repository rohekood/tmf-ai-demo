package attachmentstore

import (
	"bytes"
	"context"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/party-management/internal/domain"
)

func TestMockSucceedsAndNeverLogsTheReference(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	defer slog.SetDefault(prev)

	err := Mock{}.Delete(context.Background(), domain.AttachmentObject{RefType: "S3", RefID: "s3://bucket/passport-jane.pdf"})

	require.NoError(t, err)
	assert.Contains(t, logs.String(), `"refType":"S3"`)
	assert.NotContains(t, logs.String(), "passport-jane")
}

func TestUnconfiguredRefuses(t *testing.T) {
	err := Unconfigured{}.Delete(context.Background(), domain.AttachmentObject{RefType: "S3", RefID: "k"})
	assert.ErrorIs(t, err, domain.ErrAttachmentStoreNotConfigured)
}

func TestNewSelectsByAllowMock(t *testing.T) {
	assert.IsType(t, Mock{}, New(true))
	assert.IsType(t, Unconfigured{}, New(false))
}
