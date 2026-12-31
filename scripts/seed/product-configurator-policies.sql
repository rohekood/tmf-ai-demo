-- Product Configurator reference policies over the catalog that scripts/seed/seed-catalog.sh
-- creates. The catalog generates its offering ids, so the rules name the offerings and categories
-- ("Wifi 6 Router" in Devices; "Fiber Internet 1000" and "Fiber Internet 500 Installed" in Internet
-- and Fiber). They are ordinary policies: edit, deactivate or delete them through the API. A
-- catalog without these names is simply never matched by them.
--
-- Idempotent: ON CONFLICT (id) DO NOTHING, so a re-run keeps a policy an operator edited, and a
-- database that already holds the rows (the old seed migration 000003 inserted the same ones) is
-- left unchanged. A policy an operator deleted comes back on the next run: do not schedule it.
-- The audit trigger stays on, so the rows are in the audit log under the login that ran the script.
-- Run it with scripts/seed/seed-reference-data.sh policies (see scripts/seed/README.md).
INSERT INTO policies (id, name, description, lifecycle_status, rules) VALUES
('router-requires-access', 'Router needs an access line',
 'A Wifi 6 Router is customer premises equipment: it is sold with an internet access offering.',
 'Active',
 '[{"ruleType":"requires","subject":{"offering":"Wifi 6 Router"},"target":{"category":"Internet"}}]'),
('single-access-line', 'One fiber access line per configuration',
 'Fiber Internet 1000 and Fiber Internet 500 Installed are alternative access lines, never both.',
 'Active',
 '[{"ruleType":"excludes","subject":{"offering":"Fiber Internet 1000"},"target":{"offering":"Fiber Internet 500 Installed"}}]'),
('one-device-per-order', 'At most one device per configuration',
 'At most one device is shipped per order.',
 'Active',
 '[{"ruleType":"maxQuantity","subject":{"category":"Devices"},"max":1}]')
ON CONFLICT (id) DO NOTHING;
