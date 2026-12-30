{
  "title": "Follow-ups from gap-025-invoicing-payment-allocation-followups-followups-followups review",
  "description": "Non-blocking findings from the review of PR #881 (https://github.com/rohekood/tmf-ai-demo/pull/881) of gap-025-invoicing-payment-allocation-followups-followups-followups.",
  "status": "inprogress",
  "milestone": "M5",
  "area": "services/billing-invoicing, docs/interfaces",
  "depends_on": [
    "gap-025-invoicing-payment-allocation-followups-followups-followups"
  ],
  "checklist": [
    {
      "step": "docs/interfaces/billing-invoicing.json says every path but the probes (/health, /healthz, /readyz) needs a token, but only GET on those paths is open (cmd/server/main.go mounts 'GET /healthz' etc.; cmd/server/auth_test.go asserts POST /healthz is 401); say 'GET of the probes'",
      "done": true
    },
    {
      "step": "docs/interfaces/billing-invoicing.json promises lastUpdate currently equals billDate; the DTO has no real update time (bill state changes on payment allocation do not move it), so document that lastUpdate does not yet track state changes, or make it track them",
      "done": true
    }
  ],
  "questions": [],
  "decisions": [],
  "stage": "in_review"
}
