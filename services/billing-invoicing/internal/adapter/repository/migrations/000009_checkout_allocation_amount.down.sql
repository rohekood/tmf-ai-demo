UPDATE payment_allocations SET amount_minor = amount_minor - rounding_minor
 WHERE kind = 'checkout' AND rounding_minor <> 0;
