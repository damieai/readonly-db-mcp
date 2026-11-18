-- Provision in a new, disposable billing schema with a separate setup identity.
CREATE TABLE billing.orders (
    tenant_id INTEGER NOT NULL, id INTEGER NOT NULL, due_cents INTEGER NOT NULL,
    PRIMARY KEY (tenant_id, id)
);
CREATE TABLE billing.payments (
    tenant_id INTEGER NOT NULL, id INTEGER NOT NULL, order_id INTEGER NOT NULL, amount_cents INTEGER NOT NULL,
    PRIMARY KEY (tenant_id, id),
    CONSTRAINT payments_order FOREIGN KEY (tenant_id, order_id) REFERENCES billing.orders (tenant_id, id)
);
CREATE TABLE billing.refunds (
    tenant_id INTEGER NOT NULL, id INTEGER NOT NULL, payment_id INTEGER NOT NULL, amount_cents INTEGER NOT NULL,
    PRIMARY KEY (tenant_id, id),
    CONSTRAINT refunds_payment FOREIGN KEY (tenant_id, payment_id) REFERENCES billing.payments (tenant_id, id)
);
-- A matching column name alone supplies no declared join.
CREATE TABLE billing.provider_notes (id INTEGER PRIMARY KEY, order_id INTEGER);
-- The example target denies this table even if the database reader can select it.
CREATE TABLE billing.private_adjustments (
    tenant_id INTEGER NOT NULL, order_id INTEGER NOT NULL,
    CONSTRAINT adjustments_order FOREIGN KEY (tenant_id, order_id) REFERENCES billing.orders (tenant_id, id)
);
-- The reader only receives SELECT(tenant_id) on this child.
CREATE TABLE billing.partial_allocations (
    tenant_id INTEGER NOT NULL, order_id INTEGER NOT NULL,
    CONSTRAINT allocations_order FOREIGN KEY (tenant_id, order_id) REFERENCES billing.orders (tenant_id, id)
);
INSERT INTO billing.orders VALUES (1, 10, 9000), (1, 11, 4500), (2, 10, 7000), (2, 12, 2000);
INSERT INTO billing.payments VALUES (1, 21, 10, 6000), (1, 22, 10, 5000), (1, 23, 11, 5000), (2, 21, 10, 7500);
INSERT INTO billing.refunds VALUES (1, 31, 21, 1200), (1, 32, 21, 800), (1, 33, 23, 1000);
