# attachment-url fixture

`cases.json` is the shared table of attachment-url edge cases. Three implementations of the same
rule (absolute http/https URL with a host, no whitespace or control characters, at most 2048
characters) read it in their own test suites:

- `services/party-management/internal/domain/attachment_url_test.go`
- `services/product-catalog-management/internal/core/domain/attachment_url_test.go`
- `services/self-service/ui/src/lib/claims.test.ts` (`safeHref`)

It lives here, outside `pkg/` (a shared area) and outside any Go module, so no module takes a
dependency on another. Add an edge case to the JSON, not to one suite.
