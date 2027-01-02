SET LOCAL lock_timeout = '5s';
-- LOSSY: the record of which accounts the periodic bill run has done for which period (bill_cycle_runs) is dropped; the bills are untouched and the next cycle pass asks every account again (its runs bill nothing twice). Back up before rolling back past 000013.
DROP TABLE IF EXISTS bill_cycle_runs;
