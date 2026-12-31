-- LOSSY: the record of which bills were charged and how it went (bill_collections) is dropped; the payments stay in Account Payment and the allocations in billing. Back up before rolling back past 000011.
DROP TABLE IF EXISTS bill_collections;
