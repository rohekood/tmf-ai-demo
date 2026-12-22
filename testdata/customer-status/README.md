# customer-status fixture

`statuses.json` is the single source of the "active customer" rule for party deletion: a customer
blocks the deletion of its party unless its status is one of the listed statuses with
`blocksPartyDeletion: false` (any status not listed blocks, see `unlistedStatusBlocksPartyDeletion`).
Two services implement the rule and both read this file in their own test suites:

- `services/party-management/internal/infrastructure/rabbitmq/customer_status_contract_test.go`
  (the pre-check, `CustomerCheckerRPC.HasCustomers`)
- `services/customer-management/internal/transport/rabbitmq/customer_status_contract_test.go`
  (the saga, `handlePartyDeletionInitiated`; also fails if a `domain.CustomerStatus*` constant is
  missing from this file, or listed here but not defined)

It lives outside `pkg/` and outside any Go module so no module depends on another. To add a customer
status, add it here first: both suites then fail until both implementations agree.
