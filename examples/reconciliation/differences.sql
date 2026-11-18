WITH refunds_by_payment AS (
    SELECT tenant_id, payment_id, SUM(amount_cents) AS refunded_cents
    FROM billing.refunds
    GROUP BY tenant_id, payment_id
),
cash_by_order AS (
    SELECT p.tenant_id, p.order_id, SUM(p.amount_cents) AS paid_cents,
           SUM(COALESCE(r.refunded_cents, 0)) AS refunded_cents
    FROM billing.payments p
    LEFT JOIN refunds_by_payment r ON r.tenant_id = p.tenant_id AND r.payment_id = p.id
    GROUP BY p.tenant_id, p.order_id
),
balances AS (
    SELECT o.tenant_id, o.id AS order_id, o.due_cents,
           COALESCE(c.paid_cents, 0) AS paid_cents, COALESCE(c.refunded_cents, 0) AS refunded_cents
    FROM billing.orders o
    LEFT JOIN cash_by_order c ON c.tenant_id = o.tenant_id AND c.order_id = o.id
),
differences AS (
    SELECT b.*, paid_cents - refunded_cents - due_cents AS difference_cents
    FROM balances b
)
SELECT tenant_id, order_id, due_cents, paid_cents, refunded_cents, difference_cents,
       SUM(difference_cents) OVER () AS total_difference_cents
FROM differences
WHERE difference_cents <> 0
ORDER BY tenant_id, order_id
