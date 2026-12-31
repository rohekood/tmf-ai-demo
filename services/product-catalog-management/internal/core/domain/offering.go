package domain

import (
	"regexp"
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
	// Tax is the TMF620 v5 ProductOfferingPrice.tax: the tax items of the price. The catalog
	// names only the tax category (what kind of supply the offering is); the rate is Pricing's
	// to decide, so taxRate and taxAmount are not carried. An offering without one is taxed at
	// Pricing's default rate.
	Tax []TaxItem `json:"tax,omitempty"`
}

// TaxItem is the TMF620 TaxItem of a price, reduced to its taxCategory.
type TaxItem struct {
	// TaxCategory is a short code such as "reduced" or "books": 1 to 64 letters, digits, '_', '.'
	// or '-', starting with a letter or digit, so it can be a key of Pricing's rate table.
	TaxCategory string `json:"taxCategory"`
}

var taxCategoryPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)

type PriceAlteration struct {
	Name string `json:"name"`
	Type string `json:"type"` // discount, fee
}

// Validate checks the whole offering, attachments included (used on create).
func (o *ProductOffering) Validate() error {
	if err := o.ValidateFields(); err != nil {
		return err
	}
	if err := o.ValidateFeeCurrency(); err != nil {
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

// ValidateFields checks everything except the attachments and the fee currency.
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
		for _, t := range p.Tax {
			if !taxCategoryPattern.MatchString(t.TaxCategory) {
				return NewValidationError("tax category must be 1 to 64 letters, digits, '_', '.' or '-', starting with a letter or digit")
			}
		}
	}

	return nil
}

// ValidateFeeCurrency requires every one_time price (an install fee) of an offering that has a
// recurring price to be in that price's currency: Pricing totals the fee into a cart in the
// currency of the recurring price and never converts, so a fee in another currency could never
// be charged. The recurring price Pricing uses is the first one, so it is the reference.
// Update calls it only when the request replaces the prices, so an offering stored with a
// mismatched fee (earlier code allowed it) can still be renamed or retired.
func (o *ProductOffering) ValidateFeeCurrency() error {
	prices := o.ProductOfferingPrice
	currency := ""
	for _, p := range prices {
		if p.PriceType == "recurring" {
			currency = p.Price.Unit
			break
		}
	}
	if currency == "" {
		return nil
	}
	for _, p := range prices {
		if p.PriceType == "one_time" && p.Price.Unit != currency {
			return NewValidationError("one_time price currency must be the recurring price currency " + currency)
		}
	}
	return nil
}
