# UI Architecture Document

## 1. Executive Summary
This document outlines the architecture for the `self-service` service, a modern web application designed to demonstrate the capabilities of the TMF API microservices. The architecture prioritizes type safety, maintainability, and clean separation of concerns using a Backend-for-Frontend (BFF) pattern.

## 2. Technology Stack

### Frontend
-   **Framework**: React 19 (via Vite)
-   **Language**: TypeScript (Strict Mode)
-   **Build Tool**: Vite
-   **Package Manager**: Yarn 4 (Berry)
-   **State Management**: React Hooks (Context, `useState`) + TanStack Query (v5); no reducer
-   **Data Grid**: TanStack Table (v8). TanStack Virtual is not used (removed by ui-016, PR #574); add it back only when a list needs windowing
-   **Component Primitives**: Radix Dialog (`@radix-ui/react-dialog`, used by `src/components/dialogs/Modal.tsx`); the other Radix packages were removed by ui-016 (PR #574)
-   **Icons**: Lucide React
-   **Styling**: Vanilla CSS (CSS Modules or utility classes if needed)
-   **Testing**: Vitest (Unit), React Testing Library (Component). There is no Playwright/E2E harness in the repository yet (UI-026)

### Backend-for-Frontend (BFF)
-   **Language**: Go (Golang) 1.24+
-   **Framework**: Standard Library (`net/http`) or lightweight router (e.g., `chi` or `gorilla/mux`)
-   **Role**: Proxy, Aggregation, Authentication Handler, Static File Server

### Infrastructure
-   **Containerization**: Docker (Multi-stage builds)
-   **Orchestration**: Docker Compose (Local Development)

### High-Level Architecture

```mermaid
graph TD
    User[User Browser] 
    User -->|HTTPS - Static Assets| UI_Server["UI Service (Nginx)"]
    User -->|HTTPS - API| BFF[Golang BFF Service]
    
    subgraph "Demo UI Layer"
        UI_Server -->|Serve| UI[React App Files]
    end
    
    subgraph "BFF Layer"
       BFF -->|RPC / Events| Rabbit[RabbitMQ]
    end
    
    subgraph "Internal Network"
        Rabbit <-->|Consumer/Publisher| Cust[Customer Management Service]
        Rabbit <-->|Consumer/Publisher| Party[Party Management Service]
    end
    
    BFF <-->|OIDC| Auth0[Auth0 Identity Provider]
```

### 3.1 Backend-for-Frontend (BFF) Pattern
The BFF behaves as an API Gateway for the Frontend.
-   **Separation**: The UI and BFF are deployed separately.
    -   **Demo UI Container**: Nginx server hosting the compiled React application.
    -   **BFF Container**: Golang service handling API requests.
-   **Responsibilities**:
    -   **Auth**: the SPA signs in with Auth0 (Authorization Code + PKCE, `@auth0/auth0-react`) or the dev local token issuer and sends the access token as a Bearer token; the BFF only validates it (it does not run the OIDC login or redirect).
    -   **RabbitMQ RPC Client**: BFF converts HTTP requests from the UI into RabbitMQ messages.
    -   **CORS**: BFF must allow requests from the UI domain.

## 4. Key Design Decisions

### 4.1 State Management (No Redux/MobX)
-   **Server State (Data Sync)**: usage of **TanStack Query (React Query)**. This handles caching, deduplication, loading states, and refetching logic for all API data.
-   **Client State (UI)**: **React Context** for the two global concerns (`AuthContext`, `NotificationContext` for toasts); there is no `useReducer`, no theme switching, and the sidebar toggle is local `useState` in `Layout.tsx`.

### 4.2 Authentication & Authorization
-   **Provider**: Auth0.
-   **Flow**: Authorization Code Flow with PKCE.
-   **Implementation**:
    -   **Stateless Auth**: The Client (Browser) holds the tokens (localStorage or HTTP-only cookies).
    -   The BFF validates the Access Token (JWT) statelessly on every request.
    -   *Decision*: **Client-Side / Stateless Auth**. No server-side session storage (Redis) is required.

### 4.3 Payment method capture
The checkout page never handles card data. It loads `GET /api/payment/config` (`{provider, publishableKey, mock}`, from the BFF's `PAYMENT_CAPTURE_PROVIDER`, `PAYMENT_CAPTURE_PUBLISHABLE_KEY` and `PAYMENT_CAPTURE_ALLOW_MOCK`; the BFF refuses to start on the mock under `APP_ENV=production` unless allowed, as account-payment does for its gateway) and renders the provider's hosted capture from the registry `features/ordering/payment/providers.ts` (`captureProviders`; today `mock`, the `MockCapture` that issues `tok_mock_*` test tokens and says "Test mode"). The capture hands the page a provider token; the page sends it as `paymentDetails.token`, and the BFF validates it (422 `PAYMENT_METHOD_REQUIRED` / `PAYMENT_METHOD_INVALID`; a free cart needs none) and forwards it as `paymentMethodToken` in `cmd.order.checkout.submit`, through the saga to the payment gateway port (`docs/interfaces/external/payment-gateway.md` s.9). Tokens are masked in the BFF's logs and its debug console. A real provider is one more entry in `captureProviders`.

### 4.4 Stateless Architecture & Cluster Deployment

Both the **UI** and **BFF** components are designed to be **stateless** and **horizontally scalable**.

#### UI (React/Nginx)
-   **Stateless by Design**: The React app is a static build served by Nginx. No server-side state.
-   **CDN-Ready**: Static assets can be distributed via CDN for global availability.
-   **Cluster Deployment**: Multiple Nginx pods can run behind a load balancer with no session affinity required.

#### BFF (Golang)
-   **No Local State**: All state is externalized:
    -   **Session Data**: None (Stateless JWT validation).
    -   **Correlation Data**: Stored in RabbitMQ reply queues (auto-deleted).
-   **Stateless Request Handling**: Each HTTP request is independent; any BFF instance can handle any request.
-   **Rate limiting**: per user (token `sub`) on `/api`, per client address for anonymous calls and websocket connects, per connection for websocket frames; `429` with `Retry-After`. The buckets are in memory and per replica, so the cluster-wide ceiling is the limit times the replica count. See [BFF_RATE_LIMITING.md](BFF_RATE_LIMITING.md).
-   **Horizontal Scaling**:
    -   Deploy multiple BFF replicas behind a Kubernetes Service or Load Balancer.
    -   No session affinity (sticky sessions) required.
    -   Probes: `GET /healthz` (liveness) and `GET /readyz` (readiness, RabbitMQ RPC connection open). See [BFF_RUNBOOK.md](BFF_RUNBOOK.md).

#### Deployment Requirements
| Component | Scaling Strategy | Session Affinity | State Storage |
|:----------|:-----------------|:-----------------|:--------------|
| UI (Nginx) | Horizontal (N replicas) | Not Required | None (static files) |
| BFF (Go) | Horizontal (N replicas) | Not Required | RabbitMQ (RPC) |

#### Kubernetes Considerations
-   **ReplicaSet/Deployment**: Both UI and BFF should be deployed as Kubernetes Deployments with `replicas >= 2` for high availability.
-   **Service Type**: Use `ClusterIP` for internal services, `LoadBalancer` or `Ingress` for external access.
-   **Pod Disruption Budget**: Configure PDBs to ensure availability during rolling updates.
-   **Resource Limits**: Define CPU/memory requests and limits for predictable scaling.

## 5. Folder Structure

```
services/
├── self-service/
│   ├── ui/                  # Frontend React App (formerly direct under self-service)
│   │   ├── src/
│   │   ├── Dockerfile
│   │   └── package.json
│   │
│   └── bff/                 # Golang API Gateway/BFF
│       ├── cmd/server/
│       ├── internal/
│       ├── go.mod
│       └── Dockerfile
```

## 6. Implementation Plan - Next Steps
Done: the BFF is `services/self-service/bff`, the UI is `services/self-service/ui`, and `docker-compose.yml` at the repository root runs BFF, UI and the backends (see section 5 for the layout and `services/self-service/docs/IMPLEMENTATION_PLAN.md` for the UI plan).

## 7. Testing Strategy

We follow the [Testing Library Guiding Principles](https://testing-library.com/docs/guiding-principles) and [Common Mistakes](https://kentcdodds.com/blog/common-mistakes-with-react-testing-library) by Kent C. Dodds.

### 7.1 Core Principles
"The more your tests resemble the way your software is used, the more confidence they can give you."

1.  **Test Behavior, Not Implementation**: Do not test strict execution details (e.g., function names, variable states). Test what the user interacts with (buttons, inputs, text).
2.  **Accessibility First**: Querying by accessibility roles ensures the app is usable by everyone.

### 7.2 Best Practices (Do's and Don'ts)

#### Queries
-   ✅ **DO** use `screen.getByRole()` as your primary query. Use the `name` option to narrow down (e.g., `getByRole('button', { name: /submit/i })`).
-   ✅ **DO** use `screen.getByLabelText()`, `screen.getByPlaceholderText()`, or `screen.getByText()` if roles are not applicable.
-   ⚠️ **AVOID** `getByTestId()` unless absolutely necessary. It decouples the test from the user experience.
-   ❌ **DON'T** use `container.querySelector()`. It creates brittle tests tied to DOM structure.

#### User Interaction
-   ✅ **DO** use `@testing-library/user-event` for interactions (`userEvent.click()`, `userEvent.type()`). It simulates strict browser events better than `fireEvent`.
-   ❌ **DON'T** use `fireEvent` unless `user-event` cannot handle the specific scenario.

#### Async Utilities
-   ✅ **DO** use `findBy*` queries (e.g., `screen.findByRole`) to wait for elements to appear.
-   ✅ **DO** use `waitFor()` for assertions that might take time.
-   ❌ **DON'T** wrap things in `act()` manually usually. React Testing Library handles this for you most of the time.
-   ❌ **DON'T** wait for side effects blindly. Wait for the UI change that results from the side effect.

#### Debugging
-   ✅ **DO** use `screen.logTestingPlaygroundURL()` to get a URL to an interactive sandbox for query debugging.
