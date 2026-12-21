-- Remove the audit triggers added by the matching up migration (000003 owns the others).
DROP TRIGGER IF EXISTS audit_trigger ON customer_characteristics;
DROP TRIGGER IF EXISTS audit_trigger ON privacy_consents;
DROP TRIGGER IF EXISTS audit_trigger ON related_parties;
DROP TRIGGER IF EXISTS audit_trigger ON payment_methods;
DROP TRIGGER IF EXISTS audit_trigger ON market_segments;
DROP TRIGGER IF EXISTS audit_trigger ON customer_interactions;
