package domain

import (
	"errors"
	"fmt"
	"sort"
	"time"
)

// ErrCatalogNotLoaded means the replica of the service catalog has not been loaded yet, so no
// order can be decomposed: unlike ErrInvalidEvent it is transient (the caller retries), because
// treating every offering as "no rule" would silently drop the order's services.
var ErrCatalogNotLoaded = errors.New("service catalog replica not loaded yet")

// Lifecycle statuses of a catalog specification an order may be decomposed into (TMF633
// lifecycleStatus): one still in design, or retired, is not offered.
const (
	statusActive   = "Active"
	statusLaunched = "Launched"
)

// relDependency is the TMF633 relationship type by which a CFS names the RFSs that realise it.
const relDependency = "dependency"

// ServiceSpec is the replica's view of a TMF633 ServiceSpecification: what decomposition needs
// of it, not the whole specification.
type ServiceSpec struct {
	ID              string
	Type            string
	LifecycleStatus string
	// LastUpdate orders the changes of one specification (the catalog's own clock).
	LastUpdate time.Time
	// Dependencies are the specifications it depends on (serviceSpecRelationship of type
	// dependency), in catalog order: for a CFS the RFSs that realise it.
	Dependencies []string
	// Offerings are the product offerings it is the service of (productOffering).
	Offerings []string
	// Characteristics are the names of the characteristics it declares (serviceSpecCharacteristic).
	Characteristics []string
}

// usable reports whether orders may be decomposed into the specification.
func (s ServiceSpec) usable() bool {
	return s.LifecycleStatus == statusActive || s.LifecycleStatus == statusLaunched
}

// SpecDocument is the TMF633 ServiceSpecification as the service catalog publishes it
// (evt.service.specification.created|updated, and the REST API): the fields decomposition reads.
type SpecDocument struct {
	ID              string `json:"id"`
	Type            string `json:"@type"`
	LifecycleStatus string `json:"lifecycleStatus"`
	LastUpdate      string `json:"lastUpdate"`
	Characteristics []struct {
		Name string `json:"name"`
	} `json:"serviceSpecCharacteristic"`
	Relationships []struct {
		ID               string `json:"id"`
		RelationshipType string `json:"relationshipType"`
	} `json:"serviceSpecRelationship"`
	ProductOfferings []struct {
		ID string `json:"id"`
	} `json:"productOffering"`
}

// ToSpec converts the document; one that can never be stored (no id, an unknown @type, no valid
// lastUpdate to order it by) is an ErrInvalidEvent.
func (d SpecDocument) ToSpec() (ServiceSpec, error) {
	if d.ID == "" {
		return ServiceSpec{}, fmt.Errorf("%w: service specification without an id", ErrInvalidEvent)
	}
	if d.Type != TypeCFS && d.Type != TypeRFS {
		return ServiceSpec{}, fmt.Errorf("%w: service specification %q has the unknown @type %q", ErrInvalidEvent, d.ID, d.Type)
	}
	updated, err := time.Parse(time.RFC3339, d.LastUpdate)
	if err != nil {
		return ServiceSpec{}, fmt.Errorf("%w: service specification %q has no valid lastUpdate", ErrInvalidEvent, d.ID)
	}
	spec := ServiceSpec{ID: d.ID, Type: d.Type, LifecycleStatus: d.LifecycleStatus, LastUpdate: updated.UTC()}
	for _, c := range d.Characteristics {
		spec.Characteristics = append(spec.Characteristics, c.Name)
	}
	for _, r := range d.Relationships {
		if r.RelationshipType == relDependency {
			spec.Dependencies = append(spec.Dependencies, r.ID)
		}
	}
	for _, o := range d.ProductOfferings {
		spec.Offerings = append(spec.Offerings, o.ID)
	}
	return spec, nil
}

// Catalog is a snapshot of the replica of the service catalog: the decomposition rules are read
// from it (docs/ANALYSIS_BROADBAND.md s.5.2). Ready is false until the replica was first loaded.
type Catalog struct {
	Ready      bool
	specs      map[string]ServiceSpec
	byOffering map[string]string
}

// NewCatalog indexes specs by id and by the product offerings they are the service of.
func NewCatalog(ready bool, specs []ServiceSpec) Catalog {
	c := Catalog{Ready: ready, specs: map[string]ServiceSpec{}, byOffering: map[string]string{}}
	for _, s := range specs {
		c.specs[s.ID] = s
		for _, o := range s.Offerings {
			c.byOffering[o] = s.ID
		}
	}
	return c
}

// Rule decomposes one product offering: the service the offering is (a CFS, or an RFS linked
// straight to the offering), then the resource facing services that realise it.
type Rule struct {
	Service ServiceRef
	RFS     []ServiceRef
	// Characteristics are the names the service's specification declares; only a matrix attribute
	// among them is set on the service order item (matrix.go).
	Characteristics []string
}

// RuleFor resolves the rule of a product offering from the catalog: the specification linked to
// the offering, and the RFSs it depends on, in the catalog's order. There is no rule when the
// offering is not linked, when its specification (or an RFS it depends on) is missing or not
// Active or Launched: an order must not be decomposed into half a service. A dependency that is
// not an RFS is not decomposed (this slice goes one level down).
func (c Catalog) RuleFor(offeringID string) (Rule, bool) { return c.rule(offeringID, true) }

// TerminationRuleFor is RuleFor for a product that ends: the services it was sold with must be taken
// down whatever the catalog says of them today, so a specification that has since been retired (no
// longer Active or Launched) still counts. A specification the replica does not hold at all (deleted)
// is still no rule.
func (c Catalog) TerminationRuleFor(offeringID string) (Rule, bool) { return c.rule(offeringID, false) }

func (c Catalog) rule(offeringID string, onlyUsable bool) (Rule, bool) {
	root, ok := c.specs[c.byOffering[offeringID]]
	if !ok || (onlyUsable && !root.usable()) {
		return Rule{}, false
	}
	rule := Rule{Service: ServiceRef{ID: root.ID, Type: root.Type}, Characteristics: root.Characteristics}
	for _, id := range root.Dependencies {
		dep, ok := c.specs[id]
		if !ok || (onlyUsable && !dep.usable()) {
			return Rule{}, false
		}
		if dep.Type == TypeRFS {
			rule.RFS = append(rule.RFS, ServiceRef{ID: dep.ID, Type: dep.Type})
		}
	}
	return rule, true
}

// Specifications returns the specifications of the snapshot ordered by id.
func (c Catalog) Specifications() []ServiceSpec {
	out := make([]ServiceSpec, 0, len(c.specs))
	for _, s := range c.specs {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}
