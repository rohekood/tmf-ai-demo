// Package attachmentstore holds the adapters of domain.AttachmentStore. The real object store is not
// built into this repository: it is reached through the port, and until a real adapter exists the
// service runs the mock (tests, staging, development) or, in production, a store that refuses every
// deletion so that no erasure is ever reported complete on a mock's word.
package attachmentstore

import (
	"context"
	"log/slog"

	"tmf/services/party-management/internal/domain"
)

// Mock is the test double: it deletes nothing, logs the type of the object only (never its
// reference) and reports success. It is for tests and staging only.
type Mock struct{}

// Delete implements domain.AttachmentStore.
func (Mock) Delete(ctx context.Context, obj domain.AttachmentObject) error {
	slog.InfoContext(ctx, "mock attachment store: delete requested, nothing deleted", "refType", obj.RefType)
	return nil
}

// Unconfigured is the store of a production deployment that has no real adapter and has not opted in
// to the mock: every deletion fails with domain.ErrAttachmentStoreNotConfigured, so the erase stays
// pending in the completion ledger and the 72 hour alert fires.
type Unconfigured struct{}

// Delete implements domain.AttachmentStore.
func (Unconfigured) Delete(context.Context, domain.AttachmentObject) error {
	return domain.ErrAttachmentStoreNotConfigured
}

// New returns the mock when allowMock, otherwise the store that refuses.
func New(allowMock bool) domain.AttachmentStore {
	if allowMock {
		return Mock{}
	}
	return Unconfigured{}
}
