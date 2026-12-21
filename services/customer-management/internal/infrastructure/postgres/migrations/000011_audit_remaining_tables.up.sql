-- Migration 000003 attached audit_trigger only to the tables that existed then. Attach it to the
-- tables created afterwards. Idempotent: any existing trigger is replaced.
-- outbox_events is deliberately not audited (POSTGRES_STANDARDS.md section 5: all public tables
-- except outbox_events usually; qualification, shopping-cart and pocv do not audit it either).

DROP TRIGGER IF EXISTS audit_trigger ON customer_characteristics;
CREATE TRIGGER audit_trigger AFTER INSERT OR UPDATE OR DELETE ON customer_characteristics FOR EACH ROW EXECUTE PROCEDURE audit.if_modified_func();

DROP TRIGGER IF EXISTS audit_trigger ON privacy_consents;
CREATE TRIGGER audit_trigger AFTER INSERT OR UPDATE OR DELETE ON privacy_consents FOR EACH ROW EXECUTE PROCEDURE audit.if_modified_func();

DROP TRIGGER IF EXISTS audit_trigger ON related_parties;
CREATE TRIGGER audit_trigger AFTER INSERT OR UPDATE OR DELETE ON related_parties FOR EACH ROW EXECUTE PROCEDURE audit.if_modified_func();

DROP TRIGGER IF EXISTS audit_trigger ON payment_methods;
CREATE TRIGGER audit_trigger AFTER INSERT OR UPDATE OR DELETE ON payment_methods FOR EACH ROW EXECUTE PROCEDURE audit.if_modified_func();

DROP TRIGGER IF EXISTS audit_trigger ON market_segments;
CREATE TRIGGER audit_trigger AFTER INSERT OR UPDATE OR DELETE ON market_segments FOR EACH ROW EXECUTE PROCEDURE audit.if_modified_func();

DROP TRIGGER IF EXISTS audit_trigger ON customer_interactions;
CREATE TRIGGER audit_trigger AFTER INSERT OR UPDATE OR DELETE ON customer_interactions FOR EACH ROW EXECUTE PROCEDURE audit.if_modified_func();
