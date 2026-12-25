-- policies is the policy store the configurator reads (TMF644-style Policy Management subset).
-- rules is a JSON array of rule objects (ruleType, subject, target, max, message); the service
-- validates them on write. Only Active policies are evaluated. version counts the changes.
CREATE TABLE policies (
    id VARCHAR(64) PRIMARY KEY,
    name VARCHAR(255) NOT NULL,
    description TEXT NOT NULL DEFAULT '',
    lifecycle_status VARCHAR(20) NOT NULL CHECK (lifecycle_status IN ('Active', 'Inactive')),
    version INTEGER NOT NULL DEFAULT 1,
    rules JSONB NOT NULL DEFAULT '[]',
    created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE INDEX idx_policies_status_name ON policies(lifecycle_status, name, id);
