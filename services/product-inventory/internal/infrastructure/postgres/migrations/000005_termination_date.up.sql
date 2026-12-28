-- An ended product: status terminated (TMF637) and the date it ended (terminationDate), set together.
ALTER TABLE products
    ADD COLUMN termination_date timestamp with time zone,
    ADD CONSTRAINT products_termination_date_check CHECK ((status = 'terminated') = (termination_date IS NOT NULL));
