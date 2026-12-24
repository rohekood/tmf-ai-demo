package domain

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestProductOffering_Validate_Lifecycle(t *testing.T) {
	tests := []struct {
		name    string
		status  string
		wantErr bool
	}{
		{"Draft", "Draft", false},
		{"Active", "Active", false},
		{"Retired", "Retired", false},
		{"Suspended", "Suspended", false},
		{"Invalid", "InvalidStatus", true},
		{"Empty", "", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := ProductOffering{Name: "O1", LifecycleStatus: tt.status}
			err := o.Validate()
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestProductOffering_Validate_Price(t *testing.T) {
	tests := []struct {
		name    string
		price   []ProductOfferingPrice
		wantErr bool
	}{
		{
			name: "Valid Price",
			price: []ProductOfferingPrice{
				{Price: Money{Value: 10, Unit: "EUR"}},
			},
			wantErr: false,
		},
		{
			name: "Negative Price",
			price: []ProductOfferingPrice{
				{Price: Money{Value: -10, Unit: "EUR"}},
			},
			wantErr: true,
		},
		{
			name: "Tax category",
			price: []ProductOfferingPrice{
				{Price: Money{Value: 10, Unit: "EUR"}, Tax: []TaxItem{{TaxCategory: "reduced"}, {TaxCategory: "Books_2.x-y"}}},
			},
			wantErr: false,
		},
		{
			name: "Empty tax category",
			price: []ProductOfferingPrice{
				{Price: Money{Value: 10, Unit: "EUR"}, Tax: []TaxItem{{TaxCategory: ""}}},
			},
			wantErr: true,
		},
		{
			name: "Tax category with a separator of the rate table",
			price: []ProductOfferingPrice{
				{Price: Money{Value: 10, Unit: "EUR"}, Tax: []TaxItem{{TaxCategory: "reduced@FI"}}},
			},
			wantErr: true,
		},
		{
			name: "Tax category too long",
			price: []ProductOfferingPrice{
				{Price: Money{Value: 10, Unit: "EUR"}, Tax: []TaxItem{{TaxCategory: strings.Repeat("a", 65)}}},
			},
			wantErr: true,
		},
		{
			name: "Missing Currency",
			price: []ProductOfferingPrice{
				{Price: Money{Value: 10, Unit: ""}},
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := ProductOffering{
				Name:                 "O1",
				LifecycleStatus:      "Active",
				ProductOfferingPrice: tt.price,
			}
			err := o.Validate()
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestProductOffering_Validate_AttachmentURL(t *testing.T) {
	for _, ok := range []string{"", "https://example.com/a.pdf", "http://example.com/a.pdf"} {
		o := ProductOffering{Name: "O1", LifecycleStatus: "Draft", Attachments: []Attachment{{URL: ok}}}
		assert.NoError(t, o.Validate(), ok)
	}
	for _, bad := range []string{
		"javascript:alert(1)", "JaVaScRiPt:alert(1)", "data:text/html,<script>alert(1)</script>",
		"vbscript:msgbox(1)", "mailto:a@b.c", "ftp://example.com/a", "/relative/a.pdf", "//example.com/a",
		"not a url", "https://", " https://example.com", "https://exa mple.com", "java\nscript:alert(1)",
		"https://example.com/\x00", "http://[::1", "%zz",
	} {
		o := ProductOffering{Name: "O1", LifecycleStatus: "Draft", Attachments: []Attachment{{URL: "https://ok.example/a"}, {URL: bad}}}
		err := o.Validate()
		assert.ErrorIs(t, err, ErrInvalidInput, bad)
		var ve *ValidationError
		assert.ErrorAs(t, err, &ve, bad)
	}
}
