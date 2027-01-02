# Analysis: Ordering Mechanism – UI & BFF

> **Scope**: This document covers the three use cases required to add an ordering mechanism to the Demo UI:
> 1. **UC-01 — Search Offerings via Qualification** (TMF679): Customer enters an address and sees only eligible, priced offerings.
> 2. **UC-02 — Add to Shopping Cart** (TMF663): Customer adds a qualified offering to their cart, with session-backed pricing and validations.
> 3. **UC-03 — Place Product Order** (TMF C002 / POCV Saga): Customer checks out the cart, triggering the orchestrated order flow.

---

## 0. System Context

The system follows a strict BFF → RabbitMQ → Backend pattern.
The UI never speaks directly to backend services; the BFF translates REST calls into RabbitMQ RPC or commands.

```mermaid
graph TD
    U[Browser / React UI]
    BFF[Golang BFF]
    RMQ((RabbitMQ))
    QUAL[Qualification Service\nTMF679]
    CART[Shopping Cart Service\nTMF663]
    POCV[POCV Saga\nTMF C002]
    CAT[Product Catalog\nTMF620]
    CUST[Customer Mgmt\nTMF629]

    U -->|HTTP/REST| BFF
    BFF -->|RabbitMQ RPC/CMD| RMQ
    RMQ <--> QUAL
    RMQ <--> CART
    RMQ <--> POCV
    RMQ <--> CAT
    RMQ <--> CUST
```

### Existing RabbitMQ Topics (from `pkg/rabbitmq/topics.go`)

| Topic | Direction | Owner |
|:------|:----------|:------|
| `cmd.qual.eligibility.check` | BFF → Qualification | BFF sends, Qual consumes |
| `query.qual.session.get` | Cart/BFF → Qualification | RPC for session lookup |
| `cmd.cart.item.add` | BFF → Cart | Add item with session pricing |
| `cmd.order.checkout.submit` | BFF → POCV | Start the saga |
| `evt.cart.session.updated` | Cart → * | Cart changed |
| `evt.inventory.resource.reserved` | Inventory → POCV | Saga step |
| `evt.payment.transaction.authorized` | Payment → POCV | Saga step |
| `evt.order.management.created` | OrderMgmt → POCV | Saga complete |

---

## 1. Use Case: UC-01 — Search Offerings via Qualification (TMF679)

### 1.1 Description

The customer enters a service address. The UI sends a qualification request to the BFF, which forwards it as a command to the **Qualification Service (TMF679)**. The service performs a scatter-gather across GIS (coverage polygon), Inventory (free ports), and Catalog (eligible offerings), then reads the catalog base price per offer (customer-tier discounts and tax are applied by Pricing in the cart). The result — a `QualificationSession` — is persisted for 24 hours and its ID is returned to the UI so offerings can be displayed with locked-in prices.

### 1.2 Actors

| Actor | Role |
|:------|:-----|
| Customer | Enters service address and customer context |
| React UI | Renders address form, loading states, and result cards |
| Golang BFF | Translates POST → RabbitMQ RPC |
| Qualification Service | Scatter-gather, eligibility evaluation, session persistence |
| GIS Service | Coverage polygon check |
| Inventory Service | Port capacity check |
| Product Catalog | Returns available offerings for the eligible category |

### 1.3 Preconditions

- Customer must be authenticated and have a `customerId`.
- A valid `categoryFilter` can optionally be provided (defaults to `"Fiber"`).
- The address must have `street`, `number`, `city`, `zip` fields.

### 1.4 Postconditions

- **Success**: `QualificationSession` created with 24-hour TTL. UI receives `sessionId` + list of `QualifiedOffers` each with `offeringId`, `offeringName`, `price {amount, currency, taxIncluded}`, and `eligibility`.
- **Unqualified**: Address outside service area, address not recognised (GIS reason `INVALID_ADDRESS`, for example a missing street), or no capacity. UI shows the reason.
  The constraint text reaches the UI unchanged: [`contracts/qualification-session-invalid-address.json`](contracts/qualification-session-invalid-address.json) is asserted by the qualification usecase test, the BFF handler tests and `QualifyPage.contract.test.tsx`.
- **Error**: Dependency failure. UI shows retry prompt.

### 1.5 Business Rules

- Qualification shows the catalog base price (`priceType` `generic`) whether or not `customerId` is present; customer-tier discounts and tax are applied by the Pricing service when the cart is priced.
- A `QualifiedOffer.eligibility` of anything other than `"QUALIFIED"` must prevent adding to cart.
- Session expires after 24 hours; the UI must handle `expired` states gracefully.
- Price shown during qualification **must** match price used in cart (legal requirement, guaranteed by session).
- Only offerings from the eligible category are returned (filtering done inside Qualification service).

### 1.6 State Diagram

```mermaid
stateDiagram-v2
    [*] --> Idle : Page Load
    Idle --> AddressEntry : User navigates to /order/qualify
    AddressEntry --> Checking : User submits address form
    Checking --> QualifiedResult : Qualification = "Qualified"
    Checking --> UnqualifiedResult : Qualification = "Unqualified"
    Checking --> ErrorState : Dependency failure
    UnqualifiedResult --> AddressEntry : User changes address
    ErrorState --> AddressEntry : User retries
    QualifiedResult --> AddingToCart : User clicks "Add to Cart" (UC-02)
    QualifiedResult --> AddressEntry : User searches again (new session)
```

### 1.7 Sequence Diagram

```mermaid
sequenceDiagram
    autonumber
    actor U as Customer
    participant UI as React UI
    participant BFF as Golang BFF
    participant RMQ as RabbitMQ
    participant QUAL as Qualification Service
    participant GIS as GIS Client (mock)
    participant INV as Inventory Client (mock)
    participant CAT as Catalog RPC Client

    U->>UI: Fill address form + click "Check Availability"
    UI->>BFF: POST /api/qualification/check\n{ address, customerId, categoryFilter }
    Note over BFF: Build CheckEligibilityCommand\nAdd correlationId + replyTo
    BFF->>RMQ: Publish cmd.qual.eligibility.check\n(RPC pattern with reply-to queue)
    RMQ->>QUAL: Deliver command

    par Scatter-Gather
        QUAL->>GIS: CheckPolygon(address)
        GIS-->>QUAL: inPolygon = true/false
    and
        QUAL->>INV: GetPortCapacity(address)
        INV-->>QUAL: freePorts = N
    and
        QUAL->>CAT: GetOffersByCategory("Fiber")
        CAT-->>QUAL: [EligibleCategory...]
    end

    QUAL->>QUAL: EvaluateEligibility(inPolygon, freePorts)

    alt Qualified
        QUAL->>CAT: GetOffering(offeringId) per eligible offer
        CAT-->>QUAL: { basePrice, currency }
        QUAL->>DB: Create QualificationSession (TTL 24h)
        QUAL->>RMQ: Publish evt.qual.checked (Qualified)\n{ sessionId, qualifiedOffers[] }
    else Unqualified
        QUAL->>RMQ: Publish evt.qual.checked (Unqualified)\n{ reason }
    end

    RMQ-->>BFF: Deliver reply to exclusive reply queue
    BFF-->>UI: 200 { sessionId, status, qualifiedOffers[] }
    UI->>U: Display offering cards with prices
```

### 1.8 Activity Diagram

```mermaid
flowchart TD
    Start([User enters address]) --> ValidateForm{Form valid?}
    ValidateForm -->|No| ShowFormErrors[Show validation errors]
    ShowFormErrors --> Start
    ValidateForm -->|Yes| PostBFF[POST /api/qualification/check]
    PostBFF --> ShowLoader[Show loading spinner]
    ShowLoader --> WaitReply[Wait for BFF reply]
    WaitReply --> CheckStatus{Status?}
    CheckStatus -->|Qualified| ShowOfferCards[Render QualifiedOffer cards\nwith prices + sessionId stored in state]
    CheckStatus -->|Unqualified| ShowReason[Show reason\n'Outside service area' / 'No capacity']
    CheckStatus -->|Error| ShowRetry[Show error + retry button]
    ShowReason --> Start
    ShowRetry --> Start
    ShowOfferCards --> UserAction{User action}
    UserAction -->|Add to Cart| UC02([UC-02: Add to Cart])
    UserAction -->|Search Again| Start
```

### 1.9 BFF Implementation Requirements

**New BFF Endpoint**: `POST /api/qualification/check`

```
Request Body:
{
  "address": { "street": "string", "number": "string", "city": "string", "zip": "string" },
  "customerId": "string",
  "categoryFilter": ["string"]  // optional, defaults to ["Fiber"]
}

Response 200:
{
  "sessionId": "uuid",
  "status": "Qualified" | "Unqualified" | "Error",
  "qualifiedOffers": [
    {
      "offeringId": "string",
      "offeringName": "string",
      "price": { "amount": 0.0, "currency": "EUR", "taxIncluded": false },
      "eligibility": "QUALIFIED",
      "constraints": ["string"]
    }
  ],
  "unavailabilityReason": "string"  // not set by the BFF: the reason is in each offer's constraints
}
// qualifiedOffers lists every catalog offer. Offers that cannot be ordered carry
// "eligibility": "NOT_AVAILABLE" and human-readable "constraints" (outside service area, address not recognised (GIS reason INVALID_ADDRESS, TMF673 validation), no
// free ports, pricing unavailable); an "Unqualified" session still lists them.
```

**BFF Handler Pattern**: Uses existing `RPCClient.CallRPC()` pattern (same as catalog handlers).
- Exchange: `"ex.domain.market"` (or qualification-specific exchange — verify with QUAL service config)
- Routing Key: `cmd.qual.eligibility.check`
- Headers: pass-through auth headers from request
- Timeout: 30 seconds (qualification is async scatter-gather — longer than catalog 10s)

**New BFF Endpoint**: `GET /api/qualification/session/{sessionId}`

Maps to `query.qual.session.get` RPC. Returns `QualificationSession` for display/reuse.

### 1.10 UI Implementation Requirements

**New Route**: `/order/qualify`

**New Feature Directory**: `services/self-service/ui/src/features/ordering/`

**Components**:

| Component | Description |
|:----------|:------------|
| `AddressForm` | Controlled form with `street`, `number`, `city`, `zip`. Validates required fields before submit. |
| `QualificationResultPanel` | Conditional render: Loading / Qualified offers / Unqualified message / Error |
| `OfferingCard` | Displays `offeringName`, `price.amount` + `price.currency`, `eligibility` badge. "Add to Cart" button. |
| `SessionExpiryBanner` | Shows countdown/warning when session < 1h from expiry |

**State Management**:
- `qualificationSessionId` stored in React state (or URL search param for shareability)
- `qualifiedOffers[]` stored in TanStack Query cache (`['qualification', sessionId]`)
- Re-check triggers new session; old session discarded

**TypeScript Types**:
```typescript
interface QualificationRequest {
  address: { street: string; number: string; city: string; zip: string };
  customerId: string;
  categoryFilter?: string[];
}

interface QualifiedOffer {
  offeringId: string;
  offeringName: string;
  price: { amount: number; currency: string; taxIncluded: boolean };
  eligibility: 'QUALIFIED' | 'NOT_AVAILABLE';
  constraints?: string[];
}

interface QualificationResult {
  sessionId: string;
  status: 'Qualified' | 'Unqualified' | 'Error';
  qualifiedOffers: QualifiedOffer[];
  unavailabilityReason?: string;
}
```

**Debug View Additions**:

| Type | Topic |
|:-----|:------|
| Command | `cmd.qual.eligibility.check` |
| Event | `evt.qual.checked` |
| Query | `query.qual.session.get` |

---

## 2. Use Case: UC-02 — Add to Shopping Cart (TMF663)

### 2.1 Description

After receiving qualified offerings from UC-01, the customer selects an offering and adds it to their shopping cart. The UI sends an "add item" command to the BFF, which publishes `cmd.cart.item.add` with the `qualificationSessionId`. The Shopping Cart service validates eligibility against the qualification session (via RPC to Qualification service), uses the session's locked price, persists the cart item, and emits `evt.cart.session.updated`. The UI then reflects the updated cart.

### 2.2 Actors

| Actor | Role |
|:------|:-----|
| Customer | Clicks "Add to Cart" on an offering card |
| React UI | Manages cart state, shows feedback |
| Golang BFF | Translates REST → RabbitMQ command |
| Shopping Cart Service | Validates session, locks price, persists item |
| Qualification Service | RPC server for `query.qual.session.get` |

### 2.3 Preconditions

- UC-01 has been completed: a valid, non-expired `QualificationSession` exists.
- `offeringId` must be in the session's `QualifiedOffers` with `eligibility = "QUALIFIED"`.
- Customer has a `customerId` (from auth context).

### 2.4 Postconditions

- **Success**: Cart item created with price from qualification session. Cart `version` incremented. `evt.cart.session.updated` published.
- **Session Expired**: Error returned. UI prompts re-qualification.
- **Offering Not Eligible**: Error returned. UI shows "offering not available for your location".
- **Cart Not Found**: New cart created automatically (Cart service creates on first add).

### 2.5 Business Rules

- The cart `AddItem` use case **must** receive `qualificationSessionId` to validate eligibility and use session price (legal requirement — price consistency).
- If `qualificationSessionId` is absent, fallback to internal price lookup (legacy path — not preferred for ordering flow).
- Multiple offerings from the same session can be added to the same cart.
- Cart `status` must be `"Active"` to accept new items.
- Quantity defaults to `1` but must be validated `> 0`.
- Same offering can appear multiple times with different `productConfig` (identified by UUID, not offeringId).

### 2.6 Validations Supported by Backend

From `manage_items.go` and `qualification_client.go`:

| Validation | Where Enforced | Error |
|:-----------|:---------------|:------|
| Session exists | `qualClient.GetSession()` | "failed to get qualification session" |
| Session not expired | `QualificationClient.GetSession()` + `RPCHandler.HandleGetSession()` | "qualification session has expired" |
| Offering in session | `session.GetOfferingPrice(offeringId)` | "offering X not found in qualification session" |
| Offering is eligible | `offering.Eligible == "QUALIFIED"` | "offering X is not eligible in this session" |
| Cart is Active | implicit (new cart created if not found) | — |

### 2.7 State Diagram

```mermaid
stateDiagram-v2
    [*] --> CartEmpty : Customer visits /order/cart
    CartEmpty --> AddingItem : "Add to Cart" clicked
    AddingItem --> ValidatingSession : BFF publishes cmd.cart.item.add
    ValidatingSession --> SessionExpired : Session TTL exceeded
    ValidatingSession --> OfferingNotEligible : Offering not in session
    ValidatingSession --> CartUpdated : Validation passed + item saved
    SessionExpired --> [*] : UI prompts re-qualification
    OfferingNotEligible --> [*] : UI shows error
    CartUpdated --> CartWithItems : Cart has 1+ items
    CartWithItems --> AddingItem : Customer adds more items
    CartWithItems --> Checkout : Customer clicks "Proceed to Checkout" (UC-03)
    CartWithItems --> RemovingItem : Customer removes item
    RemovingItem --> CartWithItems : Item removed (cart version++)
    RemovingItem --> CartEmpty : Last item removed
    CartWithItems --> CartAbandoned : TTL (24h) exceeded without checkout
```

### 2.8 Sequence Diagram

```mermaid
sequenceDiagram
    autonumber
    actor U as Customer
    participant UI as React UI
    participant BFF as Golang BFF
    participant RMQ as RabbitMQ
    participant CART as Shopping Cart Service
    participant QUAL as Qualification Service

    U->>UI: Click "Add to Cart" on OfferingCard
    UI->>UI: Read sessionId from state\nRead customerId from auth context
    UI->>BFF: POST /api/cart/items\n{ cartId?, offeringId, quantity, qualificationSessionId }

    Note over BFF: Build cmd.cart.item.add payload
    BFF->>RMQ: Publish cmd.cart.item.add\n{ cartId, offeringId, qty, qualificationSessionId }
    RMQ->>CART: Deliver command

    CART->>CART: Load cart (create if not exists)
    
    alt qualificationSessionId provided
        CART->>RMQ: RPC query.qual.session.get\n{ sessionId }
        RMQ->>QUAL: Deliver RPC request
        QUAL->>DB: Get session by ID
        alt Session not expired
            QUAL->>RMQ: Reply with QualificationSession
            RMQ->>CART: Deliver session
            CART->>CART: GetOfferingPrice(offeringId)
            alt Offering found and eligible
                CART->>CART: Use session price (locked)
            else Not found or not eligible
                CART->>RMQ: Publish error event
                RMQ-->>BFF: Error reply
                BFF-->>UI: 422 { error: "offering not eligible" }
                UI->>U: Toast: "Offering not available"
            end
        else Session expired
            QUAL->>RMQ: Reply with error
            RMQ->>CART: Error
            CART->>RMQ: Publish error
            BFF-->>UI: 422 { error: "session expired" }
            UI->>U: Banner: "Session expired – please re-check availability"
        end
    else No session (fallback)
        CART->>DB: Look up price by offeringId
    end

    CART->>CART: Append CartItem\nRecalculate totals\nIncrement version
    CART->>DB: Atomic save (cart + outbox event)
    CART->>RMQ: Publish evt.cart.session.updated
    RMQ-->>BFF: Success reply (via RPC or polling)
    BFF-->>UI: 200 { cart }
    UI->>UI: Invalidate cart query cache
    UI->>U: Cart icon updates with item count
```

### 2.9 Activity Diagram

```mermaid
flowchart TD
    Start([Offering Card: 'Add to Cart' clicked]) --> HasSession{sessionId in state?}
    HasSession -->|No| PromptRequalify[Show: 'Please check availability first']
    HasSession -->|Yes| PostItem[POST /api/cart/items]
    PostItem --> ShowItemLoader[Disable button + spinner]
    ShowItemLoader --> WaitResponse[Await BFF response]
    WaitResponse --> ResponseCheck{HTTP status?}
    ResponseCheck -->|200 OK| UpdateCartState[Update cart badge\nShow success toast]
    ResponseCheck -->|422 Session Expired| ShowExpiredBanner[Banner: 'Session expired'\nOffer re-qualification link]
    ResponseCheck -->|422 Not Eligible| ShowEligibilityError[Toast: 'Not available at your address']
    ResponseCheck -->|5xx| ShowGenericError[Toast: 'Failed to add item – try again']
    UpdateCartState --> ViewCart{View cart?}
    ViewCart -->|Yes| NavigateCart[Navigate to /order/cart]
    ViewCart -->|No| End([Continue browsing])
```

### 2.10 BFF Implementation Requirements

**New BFF Endpoint**: `POST /api/cart/items`

```
Request Body:
{
  "cartId": "string",             // optional UUID: omit to let service create/auto-assign
  "customerId": "string",         // optional: the caller's customer comes from the token; another one is 403
  "offeringId": "string",         // required
  "quantity": 1,                  // required, > 0
  "qualificationSessionId": "string"  // required for ordering flow
}

Response 200:
{
  "cartId": "string",
  "items": [...],
  "totalPriceAmount": 0.0,
  "totalPriceCurrency": "EUR",
  "version": 2
}

Response 422:
{
  "error": "session expired" | "offering not eligible" | "offering not found in session"
}
```

**Add failure after the 202 (implemented)**: the BFF answers `POST /api/cart/items` as soon as it has published the command, so a failure the cart service only discovers later (no price synced after the retries, an expired or unusable qualification session, an offering not in or not eligible in the session) cannot be an HTTP error. The cart service publishes `evt.cart.item.add_failed` `{eventType, cartId, offeringId, quantity, reason, message, failedAt}` (reasons in `docs/interfaces/shopping-cart.json`) with the command's `X-User-ID`; the BFF's `/ws/events` binds that routing key on `ex.domain.commerce` and delivers it only to the connections of that user (like every event on that socket, routing is by the user id the event carries, never by a client-controlled id). The UI (`CartAddFailureNotifier`, mounted app-wide in `main.tsx`) shows a toast saying why the item was not added and refetches the cart. Owner decision 2026-12-24 (the alternative, accepting the silent failure, was rejected).

**BFF Handler**: Publishes `cmd.cart.item.add` as an **RPC command** to get back an updated cart or error.
- Exchange: `"ex.domain.market"` (cart service exchange)
- Routing Key: `cmd.cart.item.add`
- Timeout: 15 seconds

**New BFF Endpoint**: `GET /api/cart/{cartId}`
- RPC to `query.cart.get` (Shopping Cart `HandleGetCart` already supports this via `query.cart.get` routing pattern)
- Returns current cart state

**New BFF Endpoint**: `DELETE /api/cart/{cartId}/items/{itemId}`
- RPC to `cmd.cart.item.remove` (implemented in the Cart service). The cart replies once the removal is committed, and an item already gone (a redelivery) is answered as a success. An unknown cart is answered with `{"error":"cart not found","code":"NOT_FOUND"}`, which the BFF maps to 404; the command is then acked (not dead-lettered), since the caller already has its answer. The request must carry a `replyTo` (a request without one is dead-lettered).

### 2.11 UI Implementation Requirements

**New Route**: `/order/cart`

**Components**:

| Component | Description |
|:----------|:------------|
| `CartPage` | Full cart view: items list + totals + "Proceed to Checkout" button |
| `CartItem` row | Shows offering name, price, quantity, remove button |
| `CartSummary` | Total amount, currency, item count |
| `SessionExpiryGuard` | Checks session TTL before allowing "Checkout"; shows warning if < 30 min |
| `CartBadge` (in nav) | Global cart item count indicator |

**State Management**:
- Cart state managed by TanStack Query (`['cart', cartId]`) with `refetchOnWindowFocus`
- `cartId` persisted in `localStorage` (survives page refresh)
- `qualificationSessionId` linked to cart in UI state

**TypeScript Types**:
```typescript
interface CartItem {
  id: string;
  offeringId: string;
  offeringName?: string;  // joined from catalog on display
  quantity: number;
  price: { amount: number; currency: string };
}

interface Cart {
  id: string;
  customerId: string;
  status: 'Active' | 'Pricing' | 'Closed' | 'Abandoned';
  items: CartItem[];
  totalPriceAmount: number;
  totalPriceCurrency: string;
  version: number;
  validForEnd: string; // ISO date
}

interface AddCartItemRequest {
  cartId?: string;
  offeringId: string;
  quantity: number;
  qualificationSessionId: string;
}
```

**Debug View Additions**:

| Type | Topic |
|:-----|:------|
| Command | `cmd.cart.item.add` |
| Query | `query.cart.get` |
| Event | `evt.cart.session.updated` |

---

## 3. Use Case: UC-03 — Place Product Order (POCV Saga)

### 3.1 Description

After reviewing the cart, the customer clicks "Place Order". The UI sends a checkout command to the BFF, which publishes `cmd.order.checkout.submit` to the **POCV Saga Orchestrator**. The Saga creates a `SagaInstance`, snapshots the cart, and drives a compensating transaction across Inventory reservation → Payment authorization → Product Order creation. The UI polls for Saga status (or receives WebSocket push events) and shows progress. On completion, an order confirmation is displayed.

### 3.2 Actors

| Actor | Role |
|:------|:-----|
| Customer | Confirms order on checkout page |
| React UI | Shows checkout wizard, order status, confirmation |
| Golang BFF | Publishes checkout command; exposes order status endpoint |
| POCV Service | Saga orchestrator |
| Shopping Cart | Source of truth for cart contents |
| Inventory Service | Reserves stock (mocked) |
| Payment Service | Authorizes payment (mocked with `tok_visa_mock`) |
| Product Order Mgmt | Creates final order record |

### 3.3 Preconditions

- Cart must be in `"Active"` status with at least one item.
- `customerId` is known (from auth context).
- Qualification session is still valid (or UI warns before proceeding).

### 3.4 Postconditions

- **Happy Path**: Saga reaches `COMPLETED`. An order record is created. Cart transitions to `Closed`. Customer shown confirmation.
- **Inventory Failed**: Saga transitions to `FAILED`. Cart remains modifiable. UI shows reason.
- **Payment Declined**: Saga transitions to `COMPENSATING` → releases inventory → `FAILED`. UI shows payment failure.
- **Timeout**: Saga stuck `> N minutes` triggers timeout/compensation (backend monitor).

### 3.5 Business Rules

- Idempotency: If customer clicks "Place Order" twice with same `cartId`, POCV detects existing Saga and returns current status (no double order).
- Cart snapshot taken at Saga start — subsequent cart changes do NOT affect the ongoing Saga.
- Cart is set to `"Closed"` (or locked) upon Saga creation.
- The UI must show real-time Saga progression (Inventory → Payment → Order Created).
- Compensation steps are transparent to the user (they see failure reason, not internals).

### 3.6 Saga State Machine

```mermaid
stateDiagram-v2
    [*] --> PENDING : StartSaga (cmd.order.checkout.submit)
    PENDING --> IN_PROGRESS : Saga initialized + cmd.inventory.resource.reserve sent
    IN_PROGRESS --> IN_PROGRESS_PAYMENT : evt.inventory.resource.reserved received\ncmd.payment.transaction.authorize sent
    IN_PROGRESS_PAYMENT --> IN_PROGRESS_ORDER : evt.payment.transaction.authorized received\ncmd.order.management.create sent
    IN_PROGRESS_ORDER --> COMPLETED : evt.order.management.created received
    IN_PROGRESS --> FAILED : evt.inventory.resource.failed received
    IN_PROGRESS_PAYMENT --> COMPENSATING : evt.payment.transaction.declined received\ncmd.inventory.resource.release sent
    COMPENSATING --> FAILED : Compensation complete
    IN_PROGRESS --> TIMED_OUT : Background monitor: Saga stuck > N min
    IN_PROGRESS_PAYMENT --> TIMED_OUT : Background monitor
    TIMED_OUT --> FAILED : Auto-compensation
    COMPLETED --> [*]
    FAILED --> [*]
```

*Note: The existing `domain/saga.go` defines `PENDING`, `IN_PROGRESS`, `COMPLETED`, `FAILED`, `COMPENSATING`. `TIMED_OUT` is a planned extension per POCV analysis.*

### 3.7 Sequence Diagram

```mermaid
sequenceDiagram
    autonumber
    actor U as Customer
    participant UI as React UI
    participant BFF as Golang BFF
    participant RMQ as RabbitMQ
    participant POCV as POCV Saga Service
    participant CART as Shopping Cart
    participant INV as Inventory Service (mock)
    participant PAY as Payment Service (mock)
    participant ORD as Order Management

    U->>UI: Review cart + click "Place Order"
    UI->>BFF: POST /api/orders/checkout\n{ cartId, customerId }
    BFF->>RMQ: Publish cmd.order.checkout.submit\n{ cartId, customerId }
    BFF-->>UI: 202 Accepted { sagaId, status: "PENDING" }
    UI->>UI: Show "Processing…" with step tracker

    RMQ->>POCV: Deliver cmd.order.checkout.submit
    POCV->>POCV: Check idempotency (GetByCartID)
    POCV->>CART: RPC query.cart.get { cartId }
    CART-->>POCV: Cart snapshot
    POCV->>DB: Create SagaInstance (IN_PROGRESS)\n+ Outbox: cmd.inventory.resource.reserve
    POCV->>RMQ: Publish cmd.inventory.resource.reserve

    RMQ->>INV: Reserve inventory
    alt Inventory reserved
        INV->>RMQ: evt.inventory.resource.reserved { sagaId }
        RMQ->>POCV: Deliver event
        POCV->>DB: Update Saga → StepPayment\n+ Outbox: cmd.payment.transaction.authorize
        POCV->>RMQ: Publish cmd.payment.transaction.authorize

        RMQ->>PAY: Authorize payment
        alt Payment authorized
            PAY->>RMQ: evt.payment.transaction.authorized { sagaId }
            RMQ->>POCV: Deliver event
            POCV->>DB: Update Saga → StepOrderCreation\n+ Outbox: cmd.order.management.create
            POCV->>RMQ: Publish cmd.order.management.create

            RMQ->>ORD: Create order
            ORD->>RMQ: evt.order.management.created { orderId }
            RMQ->>POCV: Deliver event
            POCV->>DB: Update Saga → COMPLETED

            UI->>BFF: GET /api/orders/saga/{sagaId} (polling)
            BFF->>RMQ: query.pocv.saga.get
            BFF-->>UI: { status: "COMPLETED", orderId }
            UI->>U: Show order confirmation 🎉

        else Payment declined
            PAY->>RMQ: evt.payment.transaction.declined { sagaId }
            RMQ->>POCV: Deliver event
            POCV->>DB: Saga → COMPENSATING\n+ Outbox: cmd.inventory.resource.release
            POCV->>RMQ: Publish cmd.inventory.resource.release
            INV->>RMQ: Inventory released
            POCV->>DB: Saga → FAILED
            UI->>U: Show: "Payment declined" + retry options
        end
    else Inventory failed
        INV->>RMQ: evt.inventory.resource.failed { sagaId }
        RMQ->>POCV: Deliver event
        POCV->>DB: Saga → FAILED
        UI->>U: Show: "Not enough inventory – try again later"
    end
```

### 3.8 Activity Diagram

```mermaid
flowchart TD
    Start([Customer clicks 'Place Order']) --> ValidateCart{Cart has items?}
    ValidateCart -->|No| ShowEmptyCart[Show: 'Your cart is empty']
    ValidateCart -->|Yes| CheckSession{Session valid?}
    CheckSession -->|Expired| WarnSession[Warn: 'Prices may have changed'\nOffer re-qualification]
    CheckSession -->|Valid or ignored| PostCheckout[POST /api/orders/checkout]
    WarnSession -->|User proceeds| PostCheckout
    PostCheckout --> Show202[Show step tracker: Inventory → Payment → Order]
    Show202 --> PollStatus[GET /api/orders/saga/id every 3s]
    PollStatus --> CheckSagaStatus{Saga status?}
    CheckSagaStatus -->|PENDING / IN_PROGRESS| PollStatus
    CheckSagaStatus -->|COMPLETED| ShowConfirmation[Show order confirmation\norderId, summary]
    CheckSagaStatus -->|FAILED - Inventory| ShowInventoryFail[Show: 'Service not available'\nKeep cart]
    CheckSagaStatus -->|FAILED - Payment| ShowPaymentFail[Show: 'Payment declined'\nOffer retry / update payment]
    CheckSagaStatus -->|TIMED_OUT| ShowTimeout[Show: 'Order timed out'\nContact support]
    ShowConfirmation --> ClearCart[Clear cart from localStorage]
    ClearCart --> End([Navigate to /orders/id])
```

### 3.9 BFF Implementation Requirements

**New BFF Endpoint**: `POST /api/orders/checkout`

```
Request Body:
{
  "cartId": "string",            // a UUID
  "customerId": "string",        // optional: ignored when it is the caller's, 403 when not
  "paymentDetails": {            // required unless the cart is free (total 0): the provider's token
    "method": "card",            //   from the hosted capture; never card data
    "token": "string"            //   8-100 chars of letters, digits and _ . : -; 422 PAYMENT_METHOD_REQUIRED
  }                              //   when missing, PAYMENT_METHOD_INVALID when malformed
}

Response 202:
{
  "sagaId": "string",
  "status": "PENDING",
  "cartId": "string"
}
```

- **Every checkout has an owner, and it is the caller** (gap-025-product-inventory-order-completed-event-followups-followups).
  The order is created from the cart, and Order Management's `evt.order.management.completed`
  carries the cart's customer to Product Inventory (and Agreement); a product with no owner is
  invisible to `GET /api/me/products`. The BFF therefore resolves the caller's customer from the
  verified email claim of the JWT, exactly as `/api/me/*` does (`query.party.search` by email, then
  `query.customer.search` by party id; an ambiguous match fails closed with 409), and never from
  the body. Before anything else, with the pre-check on or off:
  - `cartId` must be a UUID (`400 cartId must be a UUID`, no RPC is made).
  - No verified email is `401`; a caller with no party or no customer yet is
    `403 CUSTOMER_NOT_PROVISIONED`.
  - `customerId` in the body is **optional**: absent, empty or the caller's own is accepted, and
    the command carries the token's customer; any other value is `403 CUSTOMER_MISMATCH` and the
    cart is not even read. The self-service still sends it.
  - The BFF reads the cart (`query.cart.get`) and refuses with `422 {"error", "code",
    "correlationId"}` when the cart has no customer (`CART_HAS_NO_CUSTOMER`, e.g. items added before
    provisioning: add them again) or another customer's (`CART_OF_OTHER_CUSTOMER`). Nothing is
    published for a refused checkout.
  - Cost: two extra RPCs per checkout (party and customer lookup), not cached.
- **Cart ownership.** `POST /api/cart/items` takes the cart's customer from the token the same way
  (the body `customerId` is optional and a different one is `403 CUSTOMER_MISMATCH`; the command
  always carries the token's customer), and when a `cartId` is supplied it reads the cart first: a
  cart that is new, anonymous or the caller's is accepted, another customer's is
  `422 CART_OF_OTHER_CUSTOMER` (the cart service keeps the latest non-empty customer, so without
  this check anyone could take over a cart). `cartId` and `itemId` in the cart routes
  (`GET /api/cart/{cartId}`, `DELETE /api/cart/{cartId}/items/{itemId}`) must be UUIDs (400).
  `GET /api/cart/{cartId}` and the item removal are owner-checked too (the same token-derived
  customer; a cart that is anonymous or the caller's is served, another customer's is
  `422 CART_OF_OTHER_CUSTOMER` and is neither revealed nor changed; a caller with no customer yet
  owns nothing; 401 without a verified email). Cost: the party and customer lookups per call (the
  removal also reads the cart first).
  Not yet fixed, tracked in `gap-025-product-inventory-order-completed-event-followups-followups-followups`: the public
  `POST /api/qualification/check` forwards a body `customerId` to Qualification (it only stores it on
  the session) instead of deriving it from the token, and, tracked in `gap-010-backend-scope-enforcement`, the staff CRM routes
  `/api/customers/{id}...` and `/api/parties/{id}...` (role/scope enforcement).
- The **credit pre-check** is switched by the BFF setting `CREDIT_PRECHECK_ENABLED` (default `true`, owner
  decision 2026-12-28; chart value `env.creditPrecheckEnabled`, `true` in `docker-compose.yml`; production needs
  credit-check deployed, see `services/credit-check/docs/ARCHITECTURE.md` s.5). Explicitly `false`: there is no
  customer or credit RPC (the cart read above still happens). The rest of this bullet
  describes the on state.
- Before publishing, the BFF runs the **credit pre-check**
  (`services/credit-check/docs/ARCHITECTURE.md` s.5): it reads the customer (the cart is already read), asks Credit
Check over RPC, and only an `approved` or `referred` answer goes on. `declined` is `422`
  (`{"error", "decision", "reasons", "correlationId"}`, the UI shows the credit notice), and no answer
  (timeout, error, unreadable) refuses the checkout (fail closed, `504`/`502`). A `referred` checkout is
  accepted like an approved one (`202`) but the command carries `creditReferral {reasons}` (a client-sent one is dropped):
  the saga holds the order and the order status page shows `HELD` ("under review") until an operator
  decides (`docs/design/04_order_capture_saga.md` s.7).
- Publishes `cmd.order.checkout.submit` as a **fire-and-forget command** (no RPC reply needed for submission).
- Returns `202 Accepted` immediately after publishing.
- The `sagaId` is generated by the BFF (UUID) and included in the message headers so POCV can use it — or the BFF polls for the saga created for this `cartId`.

**New BFF Endpoint**: `GET /api/orders/saga/{sagaId}`

Response 200 (the POCV saga instance, forwarded unchanged; a completed example is
[`contracts/saga-status-completed.json`](contracts/saga-status-completed.json), asserted by the
POCV, BFF and UI tests):

```
{
  "id": "string",                  // the sagaId returned by POST /api/orders/checkout
  "cartId": "string",
  "customerId": "string" | null,
  "orderId": "string",             // only once status is COMPLETED: the order Order Management created
  "status": "PENDING" | "IN_PROGRESS" | "COMPLETED" | "FAILED" | "COMPENSATING" | "TIMED_OUT",
  "currentStep": "INIT" | "INVENTORY" | "PAYMENT" | "ORDER_CREATION",
  "payload": { ... },              // the cart the saga was started from
  "history": null,
  "createdAt": "RFC 3339",
  "updatedAt": "RFC 3339"
}
Response 404: the saga id is unknown (POCV replies {"error":"saga not found"}).
```

- The saga id is `id` (not `sagaId`). `failureReason` is the stable reason code of a `FAILED` saga when one was recorded (see `docs/design/04_order_capture_saga.md` s.7); with `PAYMENT_FAILED`, `declineReason` is the provider's decline code (for example `AmountAboveThreshold`) when known; otherwise a failed saga is reported by
  `status: "FAILED"` and the `currentStep` it failed at.
- `orderId` is not known to POCV before Order Management replies: the saga's `ORDER_CREATION` step
  sends `cmd.order.management.create` (the cart plus the `sagaId`), and Order Management answers
  `evt.order.management.created` with `{"sagaId", "orderId"}`. POCV stores the `orderId` on the
  saga (`saga_instances.order_id`) when it completes the saga, and the BFF does not alter the body.
  `OrderStatusPage` redirects to `/order/confirmation/:orderId` when `status` is `COMPLETED` and
  `orderId` is present.
- RPC to `query.pocv.saga.get` (POCV's `RPCHandler`).

**New BFF Endpoint** (optional, alternative to polling): WebSocket push
- POCV publishes `evt.pocv.saga.updated` on each Saga state transition.
- BFF Debug Consumer subscribes and forwards to `/ws/debug`.
- UI can use the existing WebSocket debug channel to detect saga completion.

### 3.10 UI Implementation Requirements

**New Routes**:

| Route | Page | Description |
|:------|:-----|:------------|
| `/order/checkout` | `CheckoutPage` | Order review + confirmation step |
| `/order/confirmation/:orderId` | `OrderConfirmationPage` | Success screen |
| `/order/status/:sagaId` | `OrderStatusPage` | Polling status tracker |

**Components**:

| Component | Description |
|:----------|:------------|
| `CheckoutPage` | Summary of cart items, total price, customer info. "Place Order" CTA. |
| `OrderStepTracker` | Visual step progress: Inventory → Payment → Order Created. Shows current step from saga status. |
| `OrderConfirmationPage` | Order ID and the summary (items, monthly total, one-time fee) read from the TMF622 productOrder through `GET /api/me/orders/{id}` (not from the cart, which expires after 24h and is not closed by the order); a short note when the order cannot be read. The BFF relays the order only to its own customer (relatedParty role `customer` == the caller's customer) and answers 404 for anyone else's, an unknown id or a caller with no customer; the route exists when `ORDER_MANAGEMENT_URL` is set (compose sets it). A cancelled order (state `cancelled`) is titled "Order cancelled" with a notice, and offers neither the cancel nor the installation step. See "Cancelling an order" below. |
| `SessionExpiryWarning` | Dialog warning if qualification session expired before checkout. |
| `PaymentDeclinedPanel` | Friendly error with "Update Payment" action (mock: no actual payment form yet). |

**Polling Logic** (using TanStack Query):
```typescript
useQuery({
  queryKey: ['saga', sagaId],
  queryFn: () => fetchSagaStatus(sagaId),
  refetchInterval: (data) =>
    data?.status === 'COMPLETED' || data?.status === 'FAILED' ? false : 3000,
  enabled: !!sagaId,
});
```

**TypeScript Types**:
```typescript
type SagaStatus = 'PENDING' | 'IN_PROGRESS' | 'COMPLETED' | 'FAILED' | 'COMPENSATING' | 'TIMED_OUT';
type SagaStep = 'INIT' | 'INVENTORY' | 'PAYMENT' | 'ORDER_CREATION';

interface SagaStatusResponse {
  id: string;
  cartId: string;
  status: SagaStatus;
  currentStep: SagaStep;
  orderId?: string;
  // createdAt/updatedAt are sent by POCV but not declared in ui/src/features/ordering/types.ts.
  createdAt: string;
  updatedAt: string;
}

interface CheckoutRequest {
  cartId: string;
  customerId: string;
}

interface CheckoutResponse {
  sagaId: string;
  status: 'PENDING';
  cartId: string;
}
```

**Debug View Additions**:

| Type | Topic |
|:-----|:------|
| Command | `cmd.order.checkout.submit` |
| Query | `query.pocv.saga.get` |
| Event | `evt.inventory.resource.reserved` |
| Event | `evt.payment.transaction.authorized` |
| Event | `evt.order.management.created` |

---

## 4. Cross-Cutting Concerns

### 4.1 Navigation Flow

The three use cases form a linear wizard-like flow:

```mermaid
flowchart LR
    A["/order/qualify<br/>UC-01"] -->|sessionId obtained| B["/order/cart<br/>UC-02"]
    B -->|cart has items| C["/order/checkout<br/>UC-03"]
    C -->|COMPLETED| D["/order/confirmation/:orderId"]
    C -->|FAILED| B
    B --> A
```

**Navigation guard**: Each step should guard against missing state:
- `/order/cart` requires `cartId` (in localStorage or URL param).
- `/order/checkout` requires cart to be non-empty.
- `/order/status/:sagaId` requires `sagaId`.

### 4.2 Left Navigation Updates

Add an "Ordering" section to the sidebar:

```
Ordering
  ├── Check Availability       /order/qualify
  ├── Shopping Cart            /order/cart
  └── My Orders                /orders  (future)
```

### 4.3 Error Handling

All BFF endpoints must return structured JSON errors:
```json
{ "error": "human-readable string", "code": "MACHINE_CODE" }
```

UI error codes to handle:

| Code | Scenario | UI Action |
|:-----|:---------|:----------|
| `SESSION_EXPIRED` | Qualification session TTL exceeded | Show banner + re-qualify link |
| `OFFERING_NOT_ELIGIBLE` | Offering not in session | Toast error |
| `OFFERING_NOT_IN_SESSION` | Session doesn't contain offering | Toast error |
| `CART_INACTIVE` | Cart closed or abandoned | Prompt new session |
| `SAGA_IDEMPOTENT` | Double checkout | Return existing saga status |
| `DEPENDENCY_FAILURE` | Backend scatter-gather failed | Show retry + support info |

### 4.4 Session Lifecycle

```mermaid
sequenceDiagram
    participant UI as React UI
    participant BFF as BFF
    participant QUAL as Qualification

    Note over UI: UC-01 completes
    UI->>UI: Store sessionId in state\nStore expiresAt in state
    
    loop Every 60 seconds
        UI->>UI: Check expiresAt
        alt < 60 minutes remaining
            UI->>UI: Show SessionExpiryBanner
        end
        alt Expired
            UI->>UI: Disable "Add to Cart"\nPrompt re-qualification
        end
    end

    Note over UI,QUAL: On page reload
    UI->>BFF: GET /api/qualification/session/{sessionId}
    BFF->>QUAL: RPC query.qual.session.get
    alt Session valid
        QUAL-->>BFF: QualificationSession
        BFF-->>UI: 200 session data
    else Expired or not found
        BFF-->>UI: 422 { error: "SESSION_EXPIRED" }
        UI->>UI: Clear state, prompt re-qualify
    end
```

### 4.5 RabbitMQ Topic Summary for Ordering Flow

| Topic | Type | Publisher | Consumer |
|:------|:-----|:----------|:---------|
| `cmd.qual.eligibility.check` | Command (RPC) | BFF | Qualification |
| `evt.qual.checked` | Event / RPC Reply | Qualification | BFF |
| `query.qual.session.get` | Query (RPC) | Cart / BFF | Qualification |
| `cmd.cart.item.add` | Command (RPC) | BFF | Cart |
| `query.cart.get` | Query (RPC) | BFF / POCV | Cart |
| `evt.cart.session.updated` | Event | Cart | Debug / POCV |
| `evt.cart.item.add_failed` | Event | Cart | BFF (`/ws/events`, to the user whose add failed) |
| `cmd.order.checkout.submit` | Command | BFF | POCV |
| `cmd.inventory.resource.reserve` | Command | POCV | Inventory |
| `evt.inventory.resource.reserved` | Event | Inventory | POCV |
| `evt.inventory.resource.failed` | Event | Inventory | POCV |
| `cmd.payment.transaction.authorize` | Command | POCV | Payment |
| `evt.payment.transaction.authorized` | Event | Payment | POCV |
| `evt.payment.transaction.declined` | Event | Payment | POCV |
| `cmd.inventory.resource.release` | Command | POCV | Inventory |
| `cmd.order.management.create` | Command | POCV | Order Mgmt |
| `evt.order.management.created` | Event | Order Mgmt | POCV |
| `query.pocv.saga.get` | Query (RPC, NEW) | BFF | POCV |

### 4.6 BFF Route Summary

| Method | Path | UC | Maps To |
|:-------|:-----|:---|:--------|
| POST | `/api/qualification/check` | UC-01 | `cmd.qual.eligibility.check` (RPC) |
| GET | `/api/qualification/session/{id}` | UC-01 | `query.qual.session.get` (RPC) |
| POST | `/api/cart/items` | UC-02 | `cmd.cart.item.add` (RPC) |
| GET | `/api/cart/{cartId}` | UC-02 | `query.cart.get` (RPC) |
| DELETE | `/api/cart/{cartId}/items/{itemId}` | UC-02 | `cmd.cart.item.remove` (RPC command, replies) |
| POST | `/api/orders/checkout` | UC-03 | `cmd.credit.check.assess` (RPC pre-check), then `cmd.order.checkout.submit` (CMD fire-and-forget) |
| GET | `/api/orders/saga/{sagaId}` | UC-03 | `query.pocv.saga.get` (RPC, NEW) |

### 4.7 UI Page Map Update

| Page | Route | Use Case |
|:-----|:------|:---------|
| Qualification / Availability Check | `/order/qualify` | UC-01 |
| Shopping Cart | `/order/cart` | UC-02 |
| Checkout | `/order/checkout` | UC-03 |
| Order Status | `/order/status/:sagaId` | UC-03 |
| Order Confirmation | `/order/confirmation/:orderId` | UC-03 |

---

## 5. Architecture Compliance

All new BFF handlers must follow the existing pattern established in `catalog_handlers.go`:
- Use `RPCClient.CallRPC(ctx, exchange, routingKey, payload, headers)`.
- Set timeout context: 30s for qualification, 15s for cart, 30s for saga status.
- Return structured JSON errors on failure.
- No business logic in BFF handlers — they are pure translators.

All new UI features must follow the existing pattern in `features/catalog/`:
- `api.ts`: TanStack Query hooks wrapping `apiClient`.
- `types.ts`: TypeScript interfaces.
- Components use `screen.getByRole()` in tests (per ARCHITECTURE.md testing standards).
- Feature directory: `features/ordering/` with sub-directories per page.

---

## 6. Gap Analysis

### 6.1 Gaps in Backend (need implementation)

| Gap | Service | Priority | Description |
|:----|:--------|:---------|:------------|
| `query.pocv.saga.get` RPC handler | POCV | **HIGH** | Required for BFF to poll saga status |
| `cmd.cart.item.remove` handler | Shopping Cart | MEDIUM | Allows item removal from cart |
| `query.cart.get` RPC routing registration | Cart | **HIGH** | Verify routing key `query.cart.get` is registered in Consumer |
| `evt.pocv.saga.updated` event publication | POCV | MEDIUM | For WebSocket push instead of polling |
| Qualification exchange name | Qualification | **HIGH** | Confirm exchange name for `cmd.qual.eligibility.check` |

### 6.2 Gaps in BFF (need implementation)

| Gap | Priority | Description |
|:----|:---------|:------------|
| `POST /api/qualification/check` handler | **HIGH** | UC-01 entry point |
| `GET /api/qualification/session/{id}` handler | **HIGH** | Session reuse / validation |
| `POST /api/cart/items` handler | **HIGH** | UC-02 entry point |
| `GET /api/cart/{cartId}` handler | **HIGH** | Cart view |
| `DELETE /api/cart/{cartId}/items/{itemId}` handler | MEDIUM | Cart management |
| `POST /api/orders/checkout` handler | **HIGH** | UC-03 entry point |
| `GET /api/orders/saga/{sagaId}` handler | **HIGH** | Saga status polling |
| Ordering topic constants | **HIGH** | Add to BFF constants (mirror `pkg/rabbitmq/topics.go`) |

### 6.3 Gaps in UI (need implementation)

| Gap | Priority | Description |
|:----|:---------|:------------|
| `features/ordering/` feature directory | **HIGH** | All new ordering components |
| Qualification address form | **HIGH** | UC-01 entry |
| Offering cards with prices | **HIGH** | UC-01 results |
| Cart page | **HIGH** | UC-02 |
| Checkout page | **HIGH** | UC-03 |
| Order status polling | **HIGH** | UC-03 |
| Order confirmation page | HIGH | UC-03 success |
| Sidebar navigation for Ordering | HIGH | Discoverability |
| Session expiry tracking | MEDIUM | User experience |
| Cart badge in nav header | MEDIUM | Cart awareness |

---

## 7. GitHub Issues

The following issues should be created to implement the ordering mechanism.

---

### Issue 1 — [BFF] Add Qualification Check endpoint (UC-01)

**Title**: `[BFF] Implement POST /api/qualification/check – forward to Qualification Service (TMF679)`

**Labels**: `bff`, `qualification`, `uc-01`, `ordering`

**Description**:

Add a new BFF HTTP handler that accepts a qualification check request from the UI and forwards it as an RPC command to the Qualification Service.

**Acceptance Criteria**:
- `POST /api/qualification/check` accepts `{ address, customerId, categoryFilter }`.
- BFF publishes `cmd.qual.eligibility.check` with correct payload and reply-to queue.
- BFF waits for reply on exclusive reply queue (timeout: 30s).
- Returns `200` with `{ sessionId, status, qualifiedOffers[] }` on success.
- Returns `504` on timeout, `500` on dependency error.
- Unit tests for handler covering success and timeout scenarios.
- Exchange and routing key added as BFF constants.

---

### Issue 2 — [BFF] Add Qualification Session retrieval endpoint (UC-01)

**Title**: `[BFF] Implement GET /api/qualification/session/{sessionId} – RPC to Qualification Service`

**Labels**: `bff`, `qualification`, `uc-01`, `ordering`

**Description**:

The UI needs to validate or re-load a qualification session (e.g., on page refresh). This endpoint maps to the existing `query.qual.session.get` RPC.

**Acceptance Criteria**:
- `GET /api/qualification/session/{sessionId}` proxies to `query.qual.session.get`.
- Returns full `QualificationSession` including `qualifiedOffers[]` and `expiresAt`.
- Returns `422` with `{ error: "SESSION_EXPIRED" }` when session is past TTL.
- Unit tests for handler.

---

### Issue 3 — [BFF] Add Cart management endpoints (UC-02)

**Title**: `[BFF] Implement Cart endpoints – POST /api/cart/items, GET /api/cart/{id}, DELETE /api/cart/{id}/items/{itemId}`

**Labels**: `bff`, `shopping-cart`, `uc-02`, `ordering`

**Description**:

Expose cart operations to the UI via BFF. Uses `cmd.cart.item.add` and `query.cart.get` RabbitMQ topics.

**Acceptance Criteria**:
- `POST /api/cart/items` publishes `cmd.cart.item.add` with `{ cartId, offeringId, quantity, qualificationSessionId }`.
- `GET /api/cart/{cartId}` calls `query.cart.get` RPC and returns cart state.
- `DELETE /api/cart/{cartId}/items/{itemId}` sends `cmd.cart.item.remove` as an RPC and waits for the cart's reply (204 on success, 404 for an unknown cart, 504 if the cart does not answer within 15s).
- Proper error propagation for `SESSION_EXPIRED`, `OFFERING_NOT_ELIGIBLE` etc.
- Unit tests for all three handlers.

---

### Issue 4 — [BFF] Add Order Checkout endpoints (UC-03)

**Title**: `[BFF] Implement POST /api/orders/checkout + GET /api/orders/saga/{sagaId}`

**Labels**: `bff`, `pocv`, `uc-03`, `ordering`

**Description**:

The BFF needs to initiate the POCV Saga and expose a status polling endpoint.

**Acceptance Criteria**:
- `POST /api/orders/checkout` publishes `cmd.order.checkout.submit` as a fire-and-forget command.
- Returns `202 Accepted` with `{ sagaId, status: "PENDING", cartId }`.
- `GET /api/orders/saga/{sagaId}` polls POCV via `query.pocv.saga.get` RPC.
- Returns `SagaStatusResponse` with `id`, `cartId`, `status`, `currentStep` and, once `COMPLETED`, `orderId`. `failureReason` is present for a `FAILED` saga with a recorded reason code (credit review, inventory, payment, refused handover). The BFF answers only the customer the saga belongs to and caches the caller's customer id for 30 s per subject+email.
- Unit tests for both handlers.

---

### Issue 5 — [Backend] Add `query.pocv.saga.get` RPC handler to POCV (UC-03)

**Title**: `[POCV] Implement RPC handler for query.pocv.saga.get – Saga status query`

**Labels**: `backend`, `pocv`, `uc-03`, `ordering`

**Description**:

The BFF needs to query Saga status by `sagaId`. POCV must expose a query RPC handler similar to how the Qualification service exposes `query.qual.session.get`.

**Acceptance Criteria**:
- New `RPCHandler` in POCV `adapter/handler/` that handles `query.pocv.saga.get`.
- Input: `{ sagaId: "string" }`.
- Output: `SagaInstance` JSON with `id`, `cartId`, `status`, `currentStep`, `payload`, `updatedAt`.
- If saga not found, return `{ error: "saga not found" }`.
- Registered in Consumer in `cmd/server/main.go`.
- Unit tests.

---

### Issue 6 — [UI] Implement Qualification Flow page (UC-01)

**Title**: `[UI] Add /order/qualify page – Address form + Offering results display`

**Labels**: `ui`, `qualification`, `uc-01`, `ordering`

**Description**:

Create the qualification user flow: address input form, loading state, qualified offering cards with prices, and unqualified/error states.

**Acceptance Criteria**:
- Route `/order/qualify` renders `QualifyPage`.
- `AddressForm` component with fields: street, number, city, zip. Submit button.
- Form validation: all fields required.
- On submit: calls `POST /api/qualification/check`, shows loading spinner.
- On success (`Qualified`): renders `OfferingCard` list with `offeringName`, price, currency, "Add to Cart" button.
- On `Unqualified`: shows reason message with option to re-check.
- On error: shows retry button.
- `sessionId` stored in component state.
- TanStack Query hook: `useCheckQualification()`.
- TypeScript types in `features/ordering/types.ts`.
- Unit tests: form validation, success render, error render, unqualified render.

---

### Issue 7 — [UI] Implement Shopping Cart page (UC-02)

**Title**: `[UI] Add /order/cart page – Cart items display, add/remove, proceed to checkout`

**Labels**: `ui`, `shopping-cart`, `uc-02`, `ordering`

**Description**:

Create the shopping cart page, the "Add to Cart" integration from the offering cards, and the checkout CTA.

**Acceptance Criteria**:
- Route `/order/cart` renders `CartPage`.
- Calls `GET /api/cart/{cartId}` on load (cartId from localStorage).
- Displays cart items with offering name, quantity, unit price, total price, remove button.
- Cart badge in nav header showing item count.
- `POST /api/cart/items` called when "Add to Cart" clicked on `OfferingCard` (from UC-01).
- Error handling: session expired banner, not eligible toast.
- `DELETE /api/cart/{cartId}/items/{itemId}` on remove click.
- "Proceed to Checkout" button navigates to `/order/checkout`.
- `cartId` persisted in `localStorage`.
- TanStack Query hooks: `useCart()`, `useAddCartItem()`, `useRemoveCartItem()`.
- Unit tests: empty cart, item list render, add item success, add item session-expired error.

---

### Issue 8 — [UI] Implement Checkout and Order Status flow (UC-03)

**Title**: `[UI] Add /order/checkout, /order/status/:sagaId, /order/confirmation/:orderId pages`

**Labels**: `ui`, `pocv`, `uc-03`, `ordering`

**Description**:

Create the checkout confirmation page, the real-time saga status tracker, and the order confirmation page.

**Acceptance Criteria**:
- Route `/order/checkout` renders `CheckoutPage` with cart summary and "Place Order" button.
- On "Place Order": calls `POST /api/orders/checkout`, navigates to `/order/status/:sagaId`.
- Route `/order/status/:sagaId` renders `OrderStatusPage` with `OrderStepTracker`.
- `OrderStepTracker` shows steps: Inventory, Payment, Order Created. Highlights current step.
- TanStack Query polls `GET /api/orders/saga/{sagaId}` every 3 seconds.
- Polling stops when status is `COMPLETED` or `FAILED`.
- On `COMPLETED`: navigate to `/order/confirmation/:orderId`.
- On `FAILED`: show failure reason + "Modify Cart" link back to `/order/cart`.
- Route `/order/confirmation/:orderId` shows success screen with order ID.
- TanStack Query hook: `useSagaStatus(sagaId)` with `refetchInterval`.
- Unit tests: checkout page render, status polling (COMPLETED), status polling (FAILED).

---

### Issue 9 — [UI] Add Ordering navigation section to sidebar

**Title**: `[UI] Add 'Ordering' navigation section to sidebar with UC-01, UC-02 links`

**Labels**: `ui`, `ordering`, `navigation`

**Description**:

Update the Layout sidebar to include a new "Ordering" section.

**Acceptance Criteria**:
- Sidebar shows section: "Ordering" with:
  - "Check Availability" → `/order/qualify`
  - "Shopping Cart" → `/order/cart`
- Cart link shows item count badge if cart has items.
- Active route highlighted.
- Router updated with new routes.
- Unit tests for navigation rendering.

---

### Issue 10 — [UI+BFF] Add Ordering topics to Debug Console

**Title**: `[UI+BFF] Extend Debug Console with Ordering RabbitMQ topics`

**Labels**: `ui`, `bff`, `debug`, `ordering`

**Description**:

The Debug Console must show all ordering-related messages so the async flow is visible.

**Acceptance Criteria**:
- BFF Debug Consumer subscribes to all ordering topics listed in §4.5.
- Debug Console filter adds: "Ordering" as a service filter option.
- Topics included: `cmd.qual.eligibility.check`, `evt.qual.checked`, `cmd.cart.item.add`, `evt.cart.session.updated`, `cmd.order.checkout.submit`, saga step events.
- Color coding: Commands = Blue, Events = Purple, Queries = Green.

---

*Document version 1.0 — Created 2026-04-19*
*Services covered: Qualification (TMF679), Shopping Cart (TMF663), POCV (TMF C002), Product Catalog (TMF620), Customer Management (TMF629)*

## Cancelling an order (`real-bff-order-cancel`)
**BFF route: `POST /api/me/orders/{id}/cancel`** (no body), registered with `GET /api/me/orders/{id}` when `ORDER_MANAGEMENT_URL` is set;
it needs a valid JWT (not in the public allowlist). `{id}` must be a UUID (400 otherwise).

| Step | Detail |
|:-----|:-------|
| Caller | The customer is resolved from the verified email claim (party, then customer), never from the request. No customer answers 404. |
| Ownership | The BFF reads the order as itself (`order:read:any`) and continues only when its `customer` relatedParty is the caller's customer. A foreign, unowned or unknown order answers one and the same 404 `Order not found`, and is never cancelled. A caller with no customer gets that 404 too, after the same order lookup (its answer dropped): see "Timing" below. |
| Cancel | TMF622 `POST .../cancelProductOrder` `{productOrder: {id}, cancellationReason: "Cancelled by the customer"}` as the BFF, with its own client-credentials token of scope `order:cancel:any` (a token of its own, so the read token never carries the cancel scope). Same `ORDER_MANAGEMENT_CLIENT_ID`/`_SECRET`; on Auth0 the application must be allowed `order:cancel:any` on the Order Management API. |

| Order Management answers | BFF answers | Body |
|:--|:--|:--|
| `201` | `200` | `{id, state: "cancelled"}`. **Idempotent:** a repeat cancel of an already cancelled order is answered `201` by Order Management (it queues the event again) and so is the same `200 {id, state: "cancelled"}` here (pinned by `TestMeOrderCancel_RepeatCancelOfACancelledOrderIsTheSame200`): a double click or a retry after a lost answer ends on the same page. |
| `404` (gone between the read and the cancel) | `404` | `{error: "Order not found", correlationId}` |
| `409` (fulfilled or installed, held for credit review, already in another terminal state, or a termination order) | `409` | `{error: "This order can no longer be cancelled. ...", correlationId}`: a fixed text; Order Management's own reason names internal states, so it is logged (Info, with the correlation id) and not relayed |
| anything else, a failed token, a timeout, an unreachable service | `502` | `{error: "Failed to cancel the order. Reference: <id>", correlationId}` (details logged only) |

**Timing (accepted, partly closed).** A caller with no customer used to answer about 3x faster (4 vs 12 ms in compose) than one asking for a foreign or unknown order, because it returned before the order lookup. The lookup is now done for that caller too and its answer (and any failure) dropped, on both `GET /api/me/orders/{id}` and the cancel, so the three 404 cases cost the same upstream read. What is left is accepted: the customer resolution itself (party, then customer search) is cheaper for an unknown email than for a known one, which tells a caller only about their own account, never about an order id. The cost is one extra read of Order Management for a caller with no customer.

**UI.** `OrderConfirmationPage` shows `CancelOrderSection` once the order is read and `canOfferCancel(state)` (`orderCancellable.ts`) is true: a "Cancel order" button
that opens the shared confirmation dialog (`useConfirm`, the `Modal`: focus moves into it, starts on the safe "Keep order" button, is trapped,
Escape and "Keep order" leave the order alone, focus returns to the button). **When it is offered (decision, TMF622 productOrder states):** not for `cancelled` (the page shows the cancelled notice), `rejected` and `failed` (final), `assessingCancellation` and `pendingCancellation` (TMF622's own states for a cancel already under way), nor `held` (TMF622 would allow it, but Order Management decides a held order by the credit review and always answers 409). Every other state, and an order without a state, offers it: whether fulfilment has completed or an installation is recorded is Order Management's rule and is not copied to the UI, so a late 409 is still shown as the server's reason. The dialog says that the order is cancelled and cannot be restarted
(a new order is placed instead), that the payment taken at checkout for this order is refunded in full to the payment method it was taken from, and that an order already being fulfilled or
installed can no longer be cancelled. **Refund wording (decision):** Account Payment refunds the checkout (saga) payment of a cancelled order in full, automatically (`real-payment-refund-on-cancel`, `services/account-payment/docs/ARCHITECTURE.md` s.5 "Order cancelled"; no fee, no partial cancel), so the text says "refunded in full". It says nothing about bills already collected or rating charges (Account Payment's `CancelSagaPayment` refunds only the checkout payment, `services/account-payment/internal/usecase/saga.go`; the bill-payment refund is a separate follow-up task), and names **no date or amount**: when the money shows is the bank's, and a refund the gateway definitely refuses is logged and dead-lettered for an operator (the customer is not told). The owner's "Refund on request only" answer (2026-12-29) is about paying out an account-credit balance, not a payment of a cancelled order, so it does not make this refund on request. On success the order is refetched, the page turns
into "Order cancelled" (a status notice) and focus moves to its heading. A refusal (409 and the rest) shows the server's reason in an alert,
focuses it, and leaves the order as it is. The hint sits a `0.75rem` above the button (`.cancel-order .field-hint`); the browser smoke (`order-cancel`, `order-cancel-refused`, `order-cancel-not-offered`) checks the gap, the dialog text, Keep versus confirm, the refusal alert and the held order.

**Operator-wide token (not done here).** The BFF still cancels with an operator-wide `order:cancel:any` token because Auth0's access token has no customer id; forwarding the customer token with Order Management's per-customer `order:cancel` waits for `real-auth0-customer-id-claim` (see `real-bff-order-cancel-followups` decisions).

## Ending a product (`real-product-termination-self-service`)
**BFF route: `POST /api/me/products/{id}/terminate`** (no body), registered with `GET /api/me/products[/{id}]` when `PRODUCT_INVENTORY_URL`
**and** `ORDER_MANAGEMENT_URL` are set (compose sets both); it needs a valid JWT. `{id}` must be a UUID (400 otherwise). Order Management
side: `services/order-management/docs/ARCHITECTURE.md` s.1.7.

| Step | Detail |
|:-----|:-------|
| Caller | The customer is resolved from the verified email claim (party, then customer), never from the request. No customer answers 404. |
| Ownership | The BFF reads the product from Product Inventory as itself (`product:read:any`) scoped with `relatedParty.id=<the caller's customer>`. A foreign, unowned or unknown product answers one and the same 404 `Product not found` and nothing is ordered. A product already `terminated` is a 409 (`This product has already ended.`) without calling Order Management. |
| End | TMF622 `POST .../productOrder` with one item `{action: "delete", product: {id}}` and the note `Ended by the customer`, as the BFF, with its own client-credentials token of scope `order:create:any` (a token of its own, so the read token never carries it). Same `ORDER_MANAGEMENT_CLIENT_ID`/`_SECRET`; on Auth0 the application must be allowed `order:create:any` on the Order Management API. This scope reaches any customer's products, which is why the ownership check above must come first. |

| Order Management answers | BFF answers | Body |
|:--|:--|:--|
| `201` | `200` | `{id: <product id>, orderId, state: "terminating"}`: the termination order is accepted; Product Inventory shows the product `terminated` a moment later (it consumes the order's event) |
| `404` (gone between the read and the end) | `404` | `{error: "Product not found", correlationId}` |
| `409` (the sale is still being fulfilled or installed, another termination claimed it) | `409` | `{error: "This product cannot be ended right now. ...", correlationId}`: a fixed text; Order Management's reason names internal orders and states, so it is logged (Info, with the correlation id) and not relayed |
| `501` (Order Management has no `PRODUCT_INVENTORY_URL`) | `501` | `{error: "Ending a product is not available at the moment.", correlationId}` |
| anything else (400, 401, 403, 5xx), a failed token, a timeout, an unreachable service | `502` | `{error: "Failed to end the product. Reference: <id>", correlationId}` (details logged only) |

**UI.** `MyProductsPage` (`/my-products`) has an "End product" button (`aria-label` "End product <offering>") on every product that is not
`terminated`. It opens the shared confirmation dialog (`useConfirm`: focus moves into it and starts on the safe "Keep product" button, is
trapped, Escape and "Keep product" leave the product alone, focus returns to the button). The dialog states the commercial rule the owner
decided (2026-12-28), exactly as Billing and Invoicing implements it (`services/billing-invoicing` credit notes, s.9):
the product is taken out of service now and cannot be restarted; the customer is **credited pro-rata for the unused days of the billing
period already started** (the day the product is ended counts as used); the credit **appears on the next bill**; a credit larger than
what is due on that bill **stays on the account as credit and offsets future bills**; it is **not paid back to the card automatically**, a refund of any
credit left is made **on request**. The text names no amount. On success the row reads "Ending...", a status notice
("<offering> is being ended. Any credit for its unused days will appear on your next bill.") takes focus, and the list is polled every
2 s until Product Inventory shows the product terminated. A refusal (409 and the rest) shows the server's reason in an alert and focuses it.

## Installation step (`gap-025-appointment-order-integration`)
`OrderConfirmationPage` renders `InstallationStep`: an optional card "Schedule your installation" (city and postcode of the area, the free
slots grouped by UTC day as radio buttons, "Book selected slot"), replaced by "Installation booked" once the order has an appointment. The
BFF routes (`POST /api/me/orders/{id}/appointment/slots`, `GET` and `POST .../appointment`, registered when `APPOINTMENT_URL` and
`ORDER_MANAGEMENT_URL` are set; compose sets both) check that the order's customer relatedParty is the caller's (404 otherwise; Order Management is read with the BFF's own service credential, `ORDER_MANAGEMENT_CLIENT_ID`/`_SECRET`, scope `order:read:any`), call Appointment Management as the BFF itself (it answers a bearer token only: `APPOINTMENT_CLIENT_ID`/`_SECRET` at `AUTH_TOKEN_URL`, scopes `appointment:read:any appointment:create:any appointment:update:any`; startup fails when `APPOINTMENT_URL` is set without the id; a token failure is a generic 502), refuse
orders whose state takes no installation (409), answer 409 for a taken slot or an order that has an appointment already, and reply with the
slot and status only (no technician, no place). The area is never logged. Times are UTC, as the appointment service has no time zone model.

**Change or cancel (`gap-025-appointment-order-integration-followups`).** A confirmed appointment's card offers "Change time" (the same area form
and free slots, "Move to selected slot", `POST .../appointment/reschedule {startDateTime, endDateTime}`, 409 when the slot is gone or the visit
can no longer move) and "Cancel appointment" (an "are you sure" step, then `POST .../appointment/cancel`, after which the booking form is offered
again; 409 once the visit has started or is done). Both check the order is the caller's, find the appointment through the order (never an id
from the caller) and PATCH it as the BFF with `appointment:update:any`. The slots of a reschedule are searched for the area the customer types, but
the technician must cover the place the appointment was booked for: another area may offer slots the service then refuses (409, search again).
