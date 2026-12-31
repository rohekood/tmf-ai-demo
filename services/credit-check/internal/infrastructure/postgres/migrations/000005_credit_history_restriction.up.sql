-- Restricted processing of a credit-history row kept after an erasure (docs/architecture/PERSONAL_DATA.md
-- 4.7). On evt.customer.deleted the row is deleted unless there are open arrears or a recent default;
-- a row that is kept stays under the customer id, is marked here, is no longer updated from the customer
-- events and is deleted by the retention job when nothing justifies it any more or the retention period
-- (CREDIT_RESTRICTED_RETENTION_MONTHS, default 24) after the request has passed.
-- erasure_requested_at is the time of the erasure request (the erase transaction); NULL = a live row.
ALTER TABLE credit_history ADD COLUMN erasure_requested_at TIMESTAMPTZ;

-- The retention job reads only the restricted rows.
CREATE INDEX idx_credit_history_restricted ON credit_history (erasure_requested_at) WHERE erasure_requested_at IS NOT NULL;
