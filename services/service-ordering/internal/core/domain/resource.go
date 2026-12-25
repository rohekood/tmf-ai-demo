package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"
)

// Resource order request states. A request is the resource order this service asked Resource
// Allocation for, for one resource facing service (RFS) item of a service order. It is requested
// until the answer arrives, then completed (the resources are held) or failed (the pool had
// none); released means this service asked for the resources back (cmd.resource.order.cancel)
// because the service order failed or was cancelled.
const (
	RequestRequested = "requested"
	RequestCompleted = "completed"
	RequestFailed    = "failed"
	RequestReleased  = "released"
)

// Resource specifications of Resource Allocation's catalog (docs/interfaces/resource-allocation.json).
const (
	ResourcePort = "RS_PORT"
	ResourceVLAN = "RS_VLAN"
	ResourceONT  = "RS_ONT"
)

// resourcePlan is what each resource facing service specification needs from the resource pools,
// kept in code like the decomposition matrix (the catalogs hold neither side of it): a GPON
// access service takes an OLT port, a service VLAN id and an ONT (docs/ANALYSIS_BROADBAND.md
// s.5.2). A specification that is not listed (RFS_CPE: a device that is shipped, not taken from
// a pool) needs no resource order.
var resourcePlan = map[string][]string{
	"RFS_GPON": {ResourcePort, ResourceVLAN, ResourceONT},
}

// maxResourceExternalIDLen is the longest externalId Resource Allocation accepts.
const maxResourceExternalIDLen = 128

// ResourceRequest is the resource order requested for one RFS item.
type ResourceRequest struct {
	// ExternalID is the idempotency key of the resource order (ResourceExternalID).
	ExternalID     string
	ServiceOrderID string
	ItemID         string
	// Specifications are the resource specifications the order asks one resource of each for.
	Specifications []string
	State          string
	// Reason is why the request failed, as Resource Allocation stated it.
	Reason    string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// ResourceExternalID is the externalId of the resource order of an RFS item: the service order's
// id and the item's id, so it is stable for the item however often the command is redelivered,
// and unique across orders (item ids are only unique inside their order). An item id that would
// make it longer than Resource Allocation accepts is replaced by its SHA-256.
func ResourceExternalID(serviceOrderID, itemID string) string {
	id := serviceOrderID + ":" + itemID
	if len(id) <= maxResourceExternalIDLen {
		return id
	}
	sum := sha256.Sum256([]byte(itemID))
	return fmt.Sprintf("%s:sha256-%s", serviceOrderID, hex.EncodeToString(sum[:])[:32])
}

// PlanResourceRequests returns one request per resource facing item of o that needs resources,
// in item order. An item needs resources when its specification is in resourcePlan.
func PlanResourceRequests(o Order, now time.Time) []ResourceRequest {
	var out []ResourceRequest
	for _, it := range o.Items {
		specs, ok := resourcePlan[it.SpecificationID]
		if !ok {
			continue
		}
		out = append(out, ResourceRequest{
			ExternalID: ResourceExternalID(o.ID, it.ID), ServiceOrderID: o.ID, ItemID: it.ID,
			Specifications: append([]string(nil), specs...), State: RequestRequested,
			CreatedAt: stamp(now), UpdatedAt: stamp(now),
		})
	}
	return out
}

// ResourceAnswer is evt.resource.order.completed or .failed as this service reads it.
type ResourceAnswer struct {
	ExternalID string
	// State is RequestCompleted or RequestFailed.
	State  string
	Reason string
}

// Validate refuses an answer that names no order.
func (a ResourceAnswer) Validate() error {
	if a.ExternalID == "" || tooLong(a.ExternalID, maxResourceExternalIDLen) {
		return invalid("resourceOrder.externalId is required, at most %d characters", maxResourceExternalIDLen)
	}
	return nil
}

// FailureReason is the reason of a service order that failed because a resource order did.
func (a ResourceAnswer) FailureReason() string {
	reason := "resource allocation failed"
	if a.Reason != "" {
		reason += ": " + strings.TrimSpace(a.Reason)
	}
	r := []rune(reason)
	if len(r) > maxReasonLen {
		r = r[:maxReasonLen]
	}
	return string(r)
}
