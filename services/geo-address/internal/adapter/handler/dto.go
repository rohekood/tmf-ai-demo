package handler

import "tmf/services/geo-address/internal/core/domain"

// geographicAddress is the TMF673 GeographicAddress resource (the fields this service uses).
type geographicAddress struct {
	ID         string `json:"id,omitempty"`
	Href       string `json:"href,omitempty"`
	Type       string `json:"@type,omitempty"`
	StreetName string `json:"streetName"`
	StreetNr   string `json:"streetNr,omitempty"`
	City       string `json:"city"`
	Postcode   string `json:"postcode,omitempty"`
	Country    string `json:"country,omitempty"`
}

func (g geographicAddress) domain() domain.Address {
	return domain.Address{Street: g.StreetName, Number: g.StreetNr, City: g.City, Zip: g.Postcode, Country: g.Country}
}

// fields are the text fields of the address, named under prefix.
func (g geographicAddress) fields(prefix string) []field {
	return []field{
		{prefix + ".streetName", g.StreetName}, {prefix + ".streetNr", g.StreetNr}, {prefix + ".city", g.City},
		{prefix + ".postcode", g.Postcode}, {prefix + ".country", g.Country},
	}
}

func fromDomain(a domain.Address) geographicAddress {
	return geographicAddress{Type: "GeographicAddress", StreetName: a.Street, StreetNr: a.Number, City: a.City, Postcode: a.Zip, Country: a.Country}
}

// validationRequest is the body of POST geographicAddressValidation.
type validationRequest struct {
	Submitted *geographicAddress `json:"submittedGeographicAddress"`
	// ProvideAlternative asks a partial answer to list the candidates.
	ProvideAlternative bool `json:"provideAlternative"`
}

// validationResponse is the TMF673 GeographicAddressValidation resource, stored, so it has an
// href that serves it. ValidationFailures is an extension: it
// names the fields that failed, the TMF resource has no place for them. Submitted is the
// address as normalized, not as received.
type validationResponse struct {
	ID               string `json:"id"`
	Href             string `json:"href"`
	Type             string `json:"@type"`
	ValidationState  string `json:"validationState"`
	ValidationResult string `json:"validationResult"`
	ValidationDate   string `json:"validationDate"`
	// ProvideAlternative echoes the request flag (omitted when false, its default).
	ProvideAlternative bool               `json:"provideAlternative,omitempty"`
	Submitted          geographicAddress  `json:"submittedGeographicAddress"`
	Valid              *geographicAddress `json:"validGeographicAddress,omitempty"`
	ValidationFailures []domain.Failure   `json:"validationFailures,omitempty"`
	// ValidationMissing (an extension, like ValidationFailures) names what a partial address
	// lacks. Alternates are the candidates of provideAlternative: addresses without id or href,
	// none is registered until the client submits the one it picks.
	ValidationMissing []domain.Failure    `json:"validationMissing,omitempty"`
	Alternates        []geographicAddress `json:"alternateGeographicAddress,omitempty"`
}

// checkRequest is the body of POST checkServiceQualification (TMF645). Only the first place of a
// item is read; the installation address is the place that matters for feasibility.
type checkRequest struct {
	Items []checkItem `json:"serviceQualificationItem"`
}

type checkItem struct {
	ID      string       `json:"id"`
	Service checkService `json:"service"`
}

type checkService struct {
	Specification  *ref             `json:"serviceSpecification,omitempty"`
	Place          []place          `json:"place"`
	Characteristic []characteristic `json:"serviceCharacteristic,omitempty"`
}

type ref struct {
	ID string `json:"id"`
}

// place is a RelatedPlaceRefOrValue carrying the address by value.
type place struct {
	Role string `json:"role,omitempty"`
	geographicAddress
}

type characteristic struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// checkResponse is the TMF645 CheckServiceQualification resource, stored, so it has an href that
// serves it.
type checkResponse struct {
	ID                         string       `json:"id"`
	Href                       string       `json:"href"`
	Type                       string       `json:"@type"`
	State                      string       `json:"state"`
	EffectiveQualificationDate string       `json:"effectiveQualificationDate"`
	Items                      []resultItem `json:"serviceQualificationItem"`
}

type resultItem struct {
	ID                  string       `json:"id"`
	State               string       `json:"state"`
	QualificationResult string       `json:"qualificationResult"`
	Unavailability      []reason     `json:"eligibilityUnavailabilityReason,omitempty"`
	Service             checkService `json:"service"`
}

type reason struct {
	Code  string `json:"code"`
	Label string `json:"label"`
}

// apiError is the TMF error body.
type apiError struct {
	Code    string `json:"code"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
	Status  string `json:"status"`
}
