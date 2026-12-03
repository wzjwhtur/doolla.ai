-- Run once as the fixture owner DOOLLA_DEMO in the test PDB.
-- DOOLLA_READER is the service account used by the Trino connector.
CREATE TABLE order_quantity_class (
    class_code VARCHAR2(1) PRIMARY KEY,
    class_name VARCHAR2(16) NOT NULL
);

INSERT INTO order_quantity_class VALUES ('P', 'POSITIVE');
INSERT INTO order_quantity_class VALUES ('Z', 'ZERO');
INSERT INTO order_quantity_class VALUES ('N', 'NEGATIVE');
INSERT INTO order_quantity_class VALUES ('U', 'UNKNOWN');
COMMIT;

GRANT SELECT ON order_quantity_class TO doolla_reader;
