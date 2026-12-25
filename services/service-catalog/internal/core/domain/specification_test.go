package domain_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/service-catalog/internal/core/domain"
)

func validCFS() domain.ServiceSpecification {
	return domain.ServiceSpecification{
		Name:            "High Speed Internet CFS",
		Type:            domain.TypeCFS,
		Version:         "1.0",
		LifecycleStatus: domain.StatusActive,
		Characteristics: []domain.Characteristic{{Name: "VlanID", ValueType: "string"}},
		Relationships:   []domain.Relationship{{ID: "RFS_GPON", RelationshipType: domain.RelDependency}},
	}
}

func TestApplyDefaults_FillsVersionStatusAndValueType(t *testing.T) {
	s := domain.ServiceSpecification{Name: "x", Type: domain.TypeRFS, Characteristics: []domain.Characteristic{{Name: "c"}}}
	s.ApplyDefaults()
	assert.Equal(t, "1.0", s.Version)
	assert.Equal(t, domain.StatusInDesign, s.LifecycleStatus)
	assert.Equal(t, "string", s.Characteristics[0].ValueType)

	kept := domain.ServiceSpecification{Version: "2.1", LifecycleStatus: domain.StatusActive, Characteristics: []domain.Characteristic{{Name: "c", ValueType: "integer"}}}
	kept.ApplyDefaults()
	assert.Equal(t, "2.1", kept.Version)
	assert.Equal(t, domain.StatusActive, kept.LifecycleStatus)
	assert.Equal(t, "integer", kept.Characteristics[0].ValueType)
}

func TestValidate_AcceptsAValidSpecification(t *testing.T) {
	s := validCFS()
	assert.NoError(t, s.Validate())
}

func TestValidate_RejectsInvalidSpecifications(t *testing.T) {
	start := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	end := start.Add(-time.Hour)
	tests := []struct {
		name   string
		mutate func(s *domain.ServiceSpecification)
		want   string
	}{
		{"blank name", func(s *domain.ServiceSpecification) { s.Name = "  " }, "name is required"},
		{"name too long", func(s *domain.ServiceSpecification) { s.Name = strings.Repeat("a", 256) }, "name must be at most 255"},
		{"missing type", func(s *domain.ServiceSpecification) { s.Type = "" }, "@type must be"},
		{"unknown type", func(s *domain.ServiceSpecification) { s.Type = "ProductSpecification" }, "@type must be"},
		{"unknown status", func(s *domain.ServiceSpecification) { s.LifecycleStatus = "Done" }, "lifecycleStatus"},
		{"blank version", func(s *domain.ServiceSpecification) { s.Version = "" }, "version is required"},
		{"period ends before it starts", func(s *domain.ServiceSpecification) {
			s.ValidFor = domain.TimePeriod{StartDateTime: &start, EndDateTime: &end}
		}, "validFor"},
		{"blank characteristic name", func(s *domain.ServiceSpecification) {
			s.Characteristics = []domain.Characteristic{{Name: ""}}
		}, "serviceSpecCharacteristic[0].name is required"},
		{"duplicate characteristic", func(s *domain.ServiceSpecification) {
			s.Characteristics = []domain.Characteristic{{Name: "a"}, {Name: "a"}}
		}, "duplicate serviceSpecCharacteristic name \"a\""},
		{"blank relationship id", func(s *domain.ServiceSpecification) {
			s.Relationships = []domain.Relationship{{RelationshipType: domain.RelDependency}}
		}, "serviceSpecRelationship[0].id is required"},
		{"unknown relationship type", func(s *domain.ServiceSpecification) {
			s.Relationships = []domain.Relationship{{ID: "x", RelationshipType: "friend"}}
		}, "relationshipType"},
		{"self relationship", func(s *domain.ServiceSpecification) {
			s.ID = "me"
			s.Relationships = []domain.Relationship{{ID: "me", RelationshipType: domain.RelDependency}}
		}, "cannot relate to itself"},
		{"duplicate relationship", func(s *domain.ServiceSpecification) {
			s.Relationships = []domain.Relationship{
				{ID: "x", RelationshipType: domain.RelDependency}, {ID: "x", RelationshipType: domain.RelDependency}}
		}, "duplicate serviceSpecRelationship"},
		{"blank product offering", func(s *domain.ServiceSpecification) {
			s.ProductOfferings = []string{"PO_A", " "}
		}, "productOffering[1].id is required"},
		{"duplicate product offering", func(s *domain.ServiceSpecification) {
			s.ProductOfferings = []string{"PO_A", "PO_A"}
		}, "duplicate productOffering \"PO_A\""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := validCFS()
			tc.mutate(&s)
			err := s.Validate()
			require.Error(t, err)
			var verr *domain.ValidationError
			require.True(t, errors.As(err, &verr), "want a ValidationError, got %T", err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestValidate_AllowsOneTargetWithTwoRelationshipTypes(t *testing.T) {
	s := validCFS()
	s.Relationships = []domain.Relationship{
		{ID: "x", RelationshipType: domain.RelDependency}, {ID: "x", RelationshipType: domain.RelSubstitution}}
	assert.NoError(t, s.Validate())
}

func TestCheckRelationshipTarget_AnRFSCannotRelateToACFS(t *testing.T) {
	rfs := domain.ServiceSpecification{ID: "r", Type: domain.TypeRFS}
	cfs := domain.ServiceSpecification{ID: "c", Type: domain.TypeCFS}
	otherRFS := domain.ServiceSpecification{ID: "r2", Type: domain.TypeRFS}

	err := rfs.CheckRelationshipTarget(cfs)
	var verr *domain.ValidationError
	require.ErrorAs(t, err, &verr)
	assert.Contains(t, err.Error(), "resource facing")

	assert.NoError(t, rfs.CheckRelationshipTarget(otherRFS))
	assert.NoError(t, cfs.CheckRelationshipTarget(rfs), "CFS to RFS is the decomposition")
	assert.NoError(t, cfs.CheckRelationshipTarget(cfs))
}

func TestPatchApply_ChangesOnlyTheGivenFields(t *testing.T) {
	base := validCFS()
	base.ID = "id-1"
	base.Description = "old"

	name, desc, version, status, bundle := "New", "", "2.0", domain.StatusRetired, true
	period := domain.TimePeriod{}
	chars := []domain.Characteristic{{Name: "n"}}
	rels := []domain.Relationship{}
	offerings := []string{"PO_NEW"}
	got := domain.SpecificationPatch{ProductOfferings: &offerings,
		Name: &name, Description: &desc, Version: &version, LifecycleStatus: &status, IsBundle: &bundle,
		ValidFor: &period, Characteristics: &chars, Relationships: &rels,
	}.Apply(base)

	assert.Equal(t, "id-1", got.ID)
	assert.Equal(t, "New", got.Name)
	assert.Empty(t, got.Description)
	assert.Equal(t, "2.0", got.Version)
	assert.Equal(t, domain.StatusRetired, got.LifecycleStatus)
	assert.True(t, got.IsBundle)
	assert.Equal(t, []domain.Characteristic{{Name: "n", ValueType: "string"}}, got.Characteristics)
	assert.Empty(t, got.Relationships)
	assert.Equal(t, []string{"PO_NEW"}, got.ProductOfferings)
	assert.Equal(t, domain.TypeCFS, got.Type, "the type is not patchable")
	assert.Len(t, base.Relationships, 1, "Apply must not modify its receiver's input")

	same := domain.SpecificationPatch{}.Apply(base)
	assert.Equal(t, base, same)
}

func TestErrors_AreDistinct(t *testing.T) {
	assert.NotErrorIs(t, domain.ErrNotFound, domain.ErrAlreadyExists)
	assert.NotErrorIs(t, domain.ErrInUse, domain.ErrNotFound)
	assert.NotErrorIs(t, domain.ErrOfferingLinked, domain.ErrAlreadyExists)
	verr := &domain.ValidationError{Message: "boom"}
	assert.Equal(t, "boom", verr.Error())
	assert.True(t, domain.IsValidation(verr))
	assert.False(t, domain.IsValidation(domain.ErrNotFound))
}
