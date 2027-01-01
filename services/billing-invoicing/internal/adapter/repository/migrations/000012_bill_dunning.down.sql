SET LOCAL lock_timeout = '5s';
-- LOSSY: the record of which bills were overdue, the reminders sent and the suspension requests (bill_dunning) is dropped; the bills are untouched and the next dunning pass would start over (new reminders). Back up before rolling back past 000012.
DROP TABLE IF EXISTS bill_dunning;
