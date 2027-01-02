# party-status fixture

`statuses.json` lists every party status and the party types (`Individual`, `Organization`) that may
hold it. Two implementations read it in their own test suites, so neither can drift silently:

- `services/party-management/internal/domain/status_transition_contract_test.go` (`statusesFor`)
- `services/self-service/ui/src/features/parties/types.test.ts` (`PARTY_STATUSES`)

It lives outside any Go module so no module depends on another. To add or change a status, change
this file first: both suites then fail until both implementations agree.
