ALTER TABLE service_specifications DISABLE TRIGGER audit_trigger;
ALTER TABLE service_specification_offerings DISABLE TRIGGER audit_trigger;
DELETE FROM service_specification_offerings WHERE offering_id = 'PO_WIFI6_ROUTER' AND spec_id = 'RFS_CPE';
DELETE FROM service_specifications WHERE id = 'RFS_CPE';
ALTER TABLE service_specification_offerings ENABLE TRIGGER audit_trigger;
ALTER TABLE service_specifications ENABLE TRIGGER audit_trigger;
