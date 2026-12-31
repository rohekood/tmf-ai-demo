-- Verbatim 000003_demo_policies.up.sql as it was before the seed moved out (git history of
-- services/product-configurator/internal/infrastructure/postgres/migrations). Test fixture: the
-- seed script must produce the rows this produces. Do not edit (the text still says "demo":
-- existing databases hold it).
-- Demo policies over the demo catalog seed (scripts/seed/seed-catalog.sh). The seed's offering
-- ids are generated, so the rules name the offerings and the categories the seed creates
-- ("Wifi 6 Router" in Devices; "Fiber Internet 1000" and "Fiber Internet 500 Installed" in
-- Internet and Fiber). They are ordinary policies: edit, deactivate or delete them through the
-- API. A catalog without these names is simply never matched by them.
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
 'The demo ships one device per order.',
 'Active',
 '[{"ruleType":"maxQuantity","subject":{"category":"Devices"},"max":1}]')
ON CONFLICT (id) DO NOTHING;
