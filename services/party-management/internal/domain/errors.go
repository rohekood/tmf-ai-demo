package domain

import "errors"

// Domain-specific errors for Party management
var (
	// ErrNotFound indicates that a requested party was not found
	ErrNotFound = errors.New("party not found")

	// ErrInvalidType indicates an invalid party type was provided
	ErrInvalidType = errors.New("invalid party type")

	// ErrInvalidPayload indicates the request payload is malformed or missing required fields
	ErrInvalidPayload = errors.New("invalid payload")

	// ErrIDRequired indicates the party ID is required but was not provided
	ErrIDRequired = errors.New("party id is required")

	// ErrInvalidAttachmentURL indicates an attachment url that is not an absolute http(s) URL
	ErrInvalidAttachmentURL = errors.New("attachment url must be an absolute http or https URL")
	// ErrInvalidAttachmentRef indicates an attachment refType other than Internal or S3, or a
	// refId that is too long, has whitespace or control characters, or is a non-http(s) URI.
	ErrInvalidAttachmentRef = errors.New("attachment refType must be Internal or S3 and refId a safe reference")
	// ErrAttachmentSourceRequired indicates a new attachment with no url, no content and no refId.
	ErrAttachmentSourceRequired = errors.New("a new attachment requires a url, content or refId")
	// ErrAttachmentURLOnStored indicates a url sent for an attachment that is already stored: its
	// reference is fixed, so the url would be ignored.
	ErrAttachmentURLOnStored = errors.New("an attachment that is already stored cannot be given a url; add a new attachment instead")
)
