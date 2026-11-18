WITH entries AS (
    SELECT p.tenant_id, p.order_id, 'payment' AS entry_kind, p.id AS entry_id,
           p.amount_cents AS signed_cents
    FROM billing.payments p
    UNION ALL
    SELECT p.tenant_id, p.order_id, 'refund' AS entry_kind, r.id AS entry_id,
           -r.amount_cents AS signed_cents
    FROM billing.refunds r
    JOIN billing.payments p ON p.tenant_id = r.tenant_id AND p.id = r.payment_id
)
SELECT entry_kind, entry_id, signed_cents
FROM entries
WHERE tenant_id = :tenant_id AND order_id = :order_id
ORDER BY entry_kind, entry_id
