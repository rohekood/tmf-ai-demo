-- A table this migration created is dropped with every row in it (the links, seeded or added
-- later): a down of a creating migration reverts the whole feature, and nothing else references
-- the table. The QoS and SiteID characteristics the up used to add to CFS_HSI are not touched: the up
-- no longer adds them, and a down must not edit a specification an operator owns.
DROP TABLE IF EXISTS service_specification_offerings; -- its audit trigger goes with it
