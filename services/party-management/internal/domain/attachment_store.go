package domain

import (
	"context"
	"errors"
)

// ErrAttachmentStoreNotConfigured is what the store returns when no adapter that can reach the
// external object store is configured: the deletion stays pending and is retried, it is never
// reported as done.
var ErrAttachmentStoreNotConfigured = errors.New("no external attachment store is configured")

// AttachmentObject names one object held outside this database: the ref_type and ref_id of a
// party_attachments row (a URL, an s3:// reference or a bare key).
type AttachmentObject struct {
	RefType string
	RefID   string
}

// AttachmentStore is the port to the external object store that holds the bytes of the attachments
// with ref_type S3 (contract: docs/interfaces/external/attachment-storage.md).
type AttachmentStore interface {
	// Delete removes the object. It is idempotent: an object that is already gone is success (nil).
	// Any error means "not deleted, ask again"; an adapter must not put the reference in the error,
	// because the worker logs it.
	Delete(ctx context.Context, obj AttachmentObject) error
}
