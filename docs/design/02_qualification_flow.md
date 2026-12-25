# Design 02: Async Serviceability Check (Qualification)

## 1. Overview
This design details the strictly asynchronous implementation of the **Qualification Process** (TMF679 CheckEligibility). Unlike the synchronous Analysis, this flow uses a **Scatter-Gather** pattern to query multiple backends (GIS, Inventory, History) in parallel without blocking.

## 2. The Logic Flow (Scatter-Gather)
The `qualification-service` does not own the data. It orchestrates queries to domains that do.

```mermaid
sequenceDiagram
    participant BFF
    participant Q as Qual Svc
    participant GIS as GIS Svc
    participant Inv as Inventory Svc
    
    BFF->>Q: cmd.qual.eligibility.check (Addr: Berlin)
    activate Q
    
    par Scatter Queries
        Q->>GIS: query.gis.geography.check (Addr)
        Q->>Inv: query.inventory.resource.capacity (Addr)
    and
        GIS-->>Q: Result: Fiber_Zone_A
        Inv-->>Q: Result: FreePorts=5
    end
    
    Q->>Q: Apply Rules (Zone=A && Ports>0 -> Fiber=OK)
    
    Q->>BFF: evt.qual.checked (Result: FiberQualified)
    deactivate Q
```

### 2.1 Services required to complete a check (docker compose)

The diagram above shows the technical scatter. The check also prices the offers, which makes an
RPC to `product-catalog-management` (catalog pricing). To drive `cmd.qual.eligibility.check` to
`evt.qual.checked` with `docker compose`, run at least:

`qualification`, `mock-gis` (or `geo-address`), `resource-allocation` (answers the capacity query
from its pools), `product-catalog-management`, plus their infrastructure (`postgres`, `rabbitmq`,
`valkey`).

Without `product-catalog-management` GIS and inventory both reply, but the check ends in
`Catalog Check failed ... context deadline exceeded` after the 10 s RPC timeout. This is a
runtime dependency, not a startup one: `qualification` starts and stays healthy without the
catalog, so `docker-compose.yml` deliberately has no `depends_on` for it (it would force the
catalog and its database on every qualification run, and the RPC timeout already degrades
cleanly).

## 3. Topics & Payloads

### 3.1 Command: `cmd.qual.eligibility.check`
**Queue**: `q.qual.command`
**Payload**:
```json
{
  "address": {
    "street": "Main St",
    "number": "123",
    "city": "Berlin",
    "zip": "10115"
  },
  "categoryFilter": ["Internet", "TV"]
}
```

**Idempotency and redelivery** (at-least-once delivery):

- The session id is `sessionId` from the command when present (the BFF always sets it). Otherwise it
  is a UUIDv5 derived from `correlationId`, so a redelivered message maps to the same session and
  the result is written once (`CreateIfAbsent` reports an existing session and the use case then writes nothing more).
- A redelivered command whose stored session has a different customer or address (compared
  byte-exactly, no trimming or case folding) is a conflict and is dead-lettered, not retried.
- **Limitation:** a command with neither `sessionId` nor `correlationId` gets a random session id,
  so a redelivery duplicates the session and the `evt.qual.checked` event. The use case
  logs a warning in that case. Rejecting such commands would drop valid requests from publishers
  that omit both, and deriving a key from the content would merge distinct checks of the same
  address into one stale result, so publishers other than the BFF should set one of the two ids.

### 3.2 Query: `query.inventory.resource.capacity`
**Topic**: `query.inventory.resource.capacity` on `ex.domain.market` (RPC Pattern). Answered by
`services/resource-allocation` from its `RS_PORT` pool (`gap-025-resource-inventory-followups`):
`OLT_PORT` and `GPON_PORT` both read that pool and `locationId` is ignored (the pools have no
location), so the answer is the free ports of the whole pool; a drained pool answers `free: 0`.
**Payload**:
```json
{
  "locationId": "CABINET_BERLIN_05", // Resolved from Address (accepted, not used by the pools)
  "resourceType": "OLT_PORT"
}
```
**Response**:
```json
{
  "total": 16,
  "used": 11,
  "reserved": 0,
  "free": 5
}
```

> Session and RPC responses carry `qualifiedOffers[]` with `eligibility` (`QUALIFIED` | `NOT_AVAILABLE`)
> and `constraints[]` for every catalog offer, including those of `Unqualified` sessions; see
> `services/qualification/docs/ARCHITECTURE.md` section 5.3. A session is `Qualified` only if at least one
> offer is `QUALIFIED`; otherwise it is `Unqualified`.

### 3.3 Event: `evt.qual.checked`
**Topic**: `evt.qual.checked`
**Payload**:
```json
{
  "qualificationId": "Q_123",
  "status": "Qualified",
  "eligibleCategories": [
    {
      "id": "CAT_FIBER",
      "characteristics": [
         {"name": "MaxSpeed", "value": "1000Mbps"}
      ]
    }
  ]
}
```

**Delivery and duplicates** (transactional outbox, at-least-once):

- The event is relayed from the `outbox_events` table. The relay abandons a publish after a timeout
  (10 s) but cannot interrupt the underlying socket write, so a timed-out publish may still complete
  in the background. The row is then released and published again, so the same
  `evt.qual.checked` can reach the broker twice. A shutdown (parent context cancelled) during a
  publish has the same effect and is logged separately from a timeout.
- Consumers must tolerate duplicates. The BFF hub does **not** dedupe: a duplicate event is pushed
  to the UI a second time (a harmless repeat of the same result, but visible as a duplicate push).
- **Decision:** no dedupe key is added to the event yet. The outbox row id would be the natural
  key, but the publisher sends the stored payload as-is and carrying the id needs a message header
  or payload change plus BFF support to use it; that is out of scope until the BFF dedupes.
  When it does, add the outbox event id as the AMQP message id and drop repeats in the hub.

## 4. Internal Implementation (Go)

### 4.1 Coroutine Management
The `UseCase.CheckEligibility` function will spawn goroutines for each query.

```go
func (u *QualUseCase) Check(ctx context.Context, cmd CheckCmd) {
    g, ctx := errgroup.WithContext(ctx)
    
    // 1. GIS Query
    var gisResult GISData
    g.Go(func() error {
        gisResult = u.gisClient.QueryPolygon(ctx, cmd.Address)
        return nil
    })

    // 2. Inventory Query
    var invResult InvData
    g.Go(func() error {
        invResult = u.invClient.QueryCapacity(ctx, cmd.Address)
        return nil
    })

    // Wait
    if err := g.Wait(); err != nil {
        u.publisher.PublishError(ctx, err)
        return
    }

    // 3. Aggregate & Decide
    eligibility := u.ruleEngine.Evaluate(gisResult, invResult)
    
    // 4. Publish Event
    u.publisher.PublishEvent(ctx, "evt.qual.checked", eligibility)
}
```

## 5. Performance Considerations
*   **Timeouts**: The Scatter-Gather must have a strict timeout (e.g., 500ms). If `Inventory` is slow, return "Check Unavailable" or fallback to "Cached Data".
*   **Caching**: GIS Polygon results should be heavily cached (Redis) as they change rarely.
