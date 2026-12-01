-- Preserve HeyGo's existing zero-commission product contract. A future fee
-- launch requires its own collection/arrears contract and frontend disclosure.
ALTER TABLE delivery_rate_policies ADD CONSTRAINT delivery_zero_commission CHECK(commission_bps=0);
