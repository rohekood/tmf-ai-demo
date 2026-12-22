package domain

import (
	"slices"
	"time"
)

const (
	LifecycleStatusDraft     = "Draft"
	LifecycleStatusActive    = "Active"
	LifecycleStatusRetired   = "Retired"
	LifecycleStatusSuspended = "Suspended"
)

type ProductOffering struct {
	ID                     string                 `json:"id"`
	Name                   string                 `json:"name"`
	Description            string                 `json:"description,omitempty"`
	LifecycleStatus        string                 `json:"lifecycleStatus"`
	ValidFor               TimePeriod             `json:"validFor"`
	LastUpdate             time.Time              `json:"lastUpdate"`
	IsBundle               bool                   `json:"isBundle"`
	IsSellable             bool                   `json:"isSellable"`
	ProductSpecificationID *string                `json:"productSpecificationId,omitempty"`
	ProductOfferingPrice   []ProductOfferingPrice `json:"productOfferingPrice,omitempty"`
	CategoryIDs            []string               `json:"categoryIds,omitempty"` // simplified link
	Attachments            []Attachment           `json:"attachments,omitempty"`

	// Enriched Data (Populated if requested)
	ProductSpecification *ProductSpecification `json:"productSpecification,omitempty"`
	Categories           []Category            `json:"categories,omitempty"`
}

type Attachment struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	URL         string `json:"url"`
	Type        string `json:"type"` // e.g. "Picture", "Document"
}

type ProductOfferingPrice struct {
	ID              string           `json:"id"`        // optional, might be embedded
	PriceType       string           `json:"priceType"` // recurring, one_time, usage
	Price           Money            `json:"price"`
	UnitOfMeasure   string           `json:"unitOfMeasure,omitempty"` // e.g. "month", "GB"
	PriceAlteration *PriceAlteration `json:"priceAlteration,omitempty"`
}

type PriceAlteration struct {
	Name string `json:"name"`
	Type string `json:"type"` // discount, fee
}

// Validate checks the whole offering, attachments included (used on create).
func (o *ProductOffering) Validate() error {
	if err := o.ValidateFields(); err != nil {
		return err
	}
	return o.ValidateAttachments()
}

// ValidateAttachments rejects an attachment whose url is not a safe absolute http(s) URL.
// Update calls it only when the request replaces the attachments, so a legacy unsafe attachment
// already stored does not block an unrelated change (see UpdateProductOffering).
func (o *ProductOffering) ValidateAttachments() error {
	return o.ValidateChangedAttachments(nil)
}

// ValidateChangedAttachments is ValidateAttachments for an update: an attachment that is
// byte-identical (every field equal) to one of the stored attachments is an echo of data already
// held and is not validated again, so a client that sends back the stored attachments (the UI
// edit form does) is not blocked by a legacy unsafe one. A new or changed attachment is always
// validated; there is no partial match, so changing the url of a stored attachment is rejected.
func (o *ProductOffering) ValidateChangedAttachments(stored []Attachment) error {
	// Attachment URLs are rendered as links: only absolute http(s) URLs are accepted.
	for _, a := range o.Attachments {
		if slices.Contains(stored, a) {
			continue
		}
		if err := ValidateAttachmentURL(a.URL); err != nil {
			return err
		}
	}
	return nil
}

// ValidateFields checks everything except the attachments.
func (o *ProductOffering) ValidateFields() error {
	if o.Name == "" {
		return NewValidationError("name is required")
	}

	// Lifecycle Validation
	switch o.LifecycleStatus {
	case LifecycleStatusDraft, LifecycleStatusActive, LifecycleStatusRetired, LifecycleStatusSuspended, "Created": // Allow "Created" for initial state if used
		// valid
	default:
		return NewValidationError("lifecycleStatus is invalid")
	}

	// Price Validation
	for _, p := range o.ProductOfferingPrice {
		if p.Price.Value < 0 {
			return NewValidationError("price must not be negative")
		}
		if p.Price.Unit == "" {
			return NewValidationError("price currency is required")
		}
	}

	return nil
}
