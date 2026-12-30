-- A checkout allocation's amount_minor is what it took off the bill (the lines' gross), so the
-- amounts of a bill's checkout allocations add up to bills.prepaid_minor. Within rounding it used to
-- hold the payment's remaining amount, with the cents of the difference in rounding_minor alone:
-- rounding_minor = lines' gross - remaining, so the gross is their sum. What the allocation used of
-- its payment is amount_minor - rounding_minor.
UPDATE payment_allocations SET amount_minor = amount_minor + rounding_minor
 WHERE kind = 'checkout' AND rounding_minor <> 0;
