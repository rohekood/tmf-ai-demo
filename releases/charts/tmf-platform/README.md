# tmf-platform umbrella chart

This chart deploys all TMF platform application charts in one Helm release.

## Included subcharts

- agreement (disabled by default; its API has no authentication yet)
- appointment (disabled by default; needs appointment.env.authIssuerUrl and authAudience; the BFF reaches it through bff.env.appointment, and the render fails when that url is set while appointment is disabled (unless bff.env.appointment.external=true), without bff.env.orderManagement.url (the routes check order ownership through it), or with bff.networkPolicy.enabled and appointment.service.port missing from bff.networkPolicy.egress.appointment.ports; appointment enabled with an empty bff url is allowed)
- assurance (disabled by default; needs assurance.env.authIssuerUrl and authAudience)
- bff (reads orders from order-management through bff.env.orderManagement: url, clientId, client secret key; the render fails when the url is set while order-management is disabled, unless bff.env.orderManagement.external=true for an order-management of another release; shows the customer's products from product-inventory through bff.env.productInventory: url, clientId, client secret key, with the same external opt-out, and the render fails when the url is set while product-inventory is disabled, or while product-inventory.networkPolicy is enabled and admits no bff)
- billing-invoicing (disabled by default; needs billing-invoicing.env.ratingUrl, accountPaymentUrl, authIssuerUrl, authAudience, rating.tokenUrl, rating.clientId and accountPayment.clientId, plus the RATING_CLIENT_SECRET and ACCOUNT_PAYMENT_CLIENT_SECRET secret keys)
- credit-check (disabled by default)
- customer-engagement (disabled by default; needs customer-engagement.env.authIssuerUrl and authAudience)
- customer-management
- geo-address (disabled by default; replaces mock-gis, never enable both; needs geo-address.env.idKey.secretKey)
- self-service
- mock-billing (disabled by default)
- mock-gis (disabled by default)
- order-decomposition (disabled by default; needs order-decomposition.env.serviceCatalogUrl, and a service-catalog in this release unless serviceCatalogExternal=true; serves only the probes: no API, no auth, no Service, no ingress; with networkPolicy on, the catalog egress and service-catalog.networkPolicy.ingress.orderDecompositionPods (or ingress.from) must agree)
- order-management (disabled by default; needs order-management.env.authIssuerUrl and authAudience)
- party-management
- pocv (the checkout saga's INVENTORY step is answered only by resource-allocation: a release that runs checkouts must also enable resource-allocation, or every saga times out; there is no mock-inventory any more)
- pricing (disabled by default)
- product-catalog-management
- product-configurator (disabled by default; the cart calls it with shopping-cart.env.configuratorUrl, see values.yaml for the NetworkPolicy pairing)
- product-inventory (disabled by default; needs product-inventory.env.authIssuerUrl and authAudience; ClusterIP only, no ingress; networkPolicy.ingress.bffPods and orderManagementPods need bff and order-management enabled in this release, and bffPods needs bff.env.productInventory.url)
- qualification
- quote (disabled by default)
- rating (disabled by default; needs rating.env.authIssuerUrl and authAudience)
- recommendation (disabled by default; stateless, no database; needs recommendation.env.authTokenUrl, authAudience, productInventory.url and productInventory.clientId, and a product-inventory in this release unless productInventory.external=true; its API has no auth yet: ClusterIP only, no ingress; with the product-inventory networkPolicy on, ingress.recommendationPods (or ingress.from) must admit it; the bff calls it when bff.env.recommendation.url is set, and with the recommendation networkPolicy on, ingress.bffPods (or ingress.from) must admit the bff)
- resource-allocation (disabled by default; required by pocv's checkout saga (capacity hold) and qualification's capacity query; needs resource-allocation.env.authIssuerUrl and authAudience; ClusterIP only, no ingress; no in-cluster HTTP caller, list one under networkPolicy.ingress.from)
- resource-inventory (disabled by default; needs resource-inventory.env.authIssuerUrl and authAudience; ClusterIP only, no ingress; no in-cluster HTTP caller, list one under networkPolicy.ingress.from)
- service-activation (disabled by default; needs service-activation.env.authIssuerUrl and authAudience; ClusterIP only, no ingress; no in-cluster HTTP caller, list one under networkPolicy.ingress.from; mock NMS only)
- service-catalog (disabled by default; its only in-cluster HTTP caller is order-decomposition: networkPolicy.ingress.orderDecompositionPods)
- service-inventory (disabled by default; needs service-inventory.env.authIssuerUrl and authAudience; ClusterIP only, no ingress; no in-cluster HTTP caller, list one under networkPolicy.ingress.from)
- service-ordering (disabled by default; needs service-ordering.env.authIssuerUrl and authAudience; ClusterIP only, no ingress; no in-cluster HTTP caller, list one under networkPolicy.ingress.from)
- shopping-cart

## Usage

```bash
helm dependency update releases/charts/tmf-platform

helm upgrade --install tmf-platform releases/charts/tmf-platform \
  --namespace tmf \
  --create-namespace
```

## Overriding child values

Each child chart is configured under its alias key in `values.yaml`:

- `agreement`
- `appointment`
- `assurance`
- `bff`
- `billing-invoicing`
- `credit-check`
- `customer-engagement`
- `customer-management`
- `geo-address`
- `self-service`
- `mock-billing`
- `mock-gis`
- `order-decomposition`
- `order-management`
- `party-management`
- `pocv`
- `pricing`
- `product-catalog-management`
- `product-configurator`
- `product-inventory`
- `qualification`
- `quote`
- `rating`
- `recommendation`
- `resource-allocation`
- `resource-inventory`
- `service-activation`
- `service-catalog`
- `service-inventory`
- `service-ordering`
- `shopping-cart`

Example:

```bash
helm upgrade --install tmf-platform releases/charts/tmf-platform \
  --namespace tmf \
  --set bff.image.tag=main-123 \
  --set customer-management.image.tag=main-123
```

## Emissary ingress

You can expose both UI and BFF through Emissary with one host/IP.

Enable Emissary resources in this chart:

```bash
helm upgrade --install tmf-platform releases/charts/tmf-platform \
  --namespace tmf \
  --set emissary.enabled=true
```

This renders:

- `Mapping` for `/api/` -> `tmf-platform-bff:8080`
- `Mapping` for `/` -> `tmf-platform-self-service:80`

Optional:

- `--set emissary.hostname=<dns-or-ip>` to require a specific host header.
- `--set emissary.createHost=true` to create an Emissary `Host` resource.
- `--set emissary.host.tlsSecretName=<secret>` for TLS on that Host.
