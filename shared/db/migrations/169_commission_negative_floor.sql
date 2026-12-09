-- A partner may work down to the market's approved negative floor
-- (operating_balance_policies.allow_negative / maximum_negative_kobo), so a new
-- partner with no top-up can take jobs; referral rewards and top-ups repay it.
-- Before this, only statutory charges, no-show transfers and debt settlements
-- used the floor: offers needed available >= minimum and the delivery
-- commission hold needed available >= commission.

-- The approved negative allowance for a market in kobo; 0 when the market has
-- no single approved policy or does not allow a negative balance.
CREATE OR REPLACE FUNCTION operating_negative_floor_kobo(target_market TEXT) RETURNS BIGINT AS $$
 SELECT CASE WHEN COUNT(*)=1 AND BOOL_AND(p.allow_negative) THEN MIN(p.maximum_negative_kobo) ELSE 0 END
 FROM operating_balance_policies p WHERE p.market_code=target_market AND p.status='approved'
 AND p.effective_from<=NOW() AND (p.effective_until IS NULL OR p.effective_until>NOW())
$$ LANGUAGE sql STABLE;

-- Eligible for offers: available >= the market minimum, or, where the market
-- allows a negative balance, still above its floor. Unpaid statutory arrears
-- still block, as before.
CREATE OR REPLACE FUNCTION driver_balance_eligible(target_driver UUID,target_market TEXT) RETURNS BOOLEAN AS $$
 SELECT target_market IS NOT NULL AND COUNT(*)=1
 AND (MIN(a.available)>=MIN(p.minimum_kobo)
  OR (BOOL_AND(p.allow_negative) AND MIN(a.available)>-MIN(p.maximum_negative_kobo)))
 AND COALESCE((SELECT SUM(c.amount_kobo-COALESCE(r.repaid_kobo,0)) FROM trip_statutory_charges c LEFT JOIN
 (SELECT charge_id,SUM(amount_kobo) repaid_kobo FROM statutory_charge_repayments GROUP BY charge_id) r ON r.charge_id=c.id
 WHERE c.driver_id=target_driver AND c.bearer='driver' AND c.funding_source='operating_balance'),0)=0
 FROM operating_balance_policies p
 CROSS JOIN (SELECT COALESCE((SELECT balance_kobo-refund_reserved_kobo-commission_reserved_kobo
  FROM driver_operating_accounts WHERE driver_id=target_driver),0) available) a
 WHERE p.market_code=target_market AND p.status='approved'
 AND p.effective_from<=NOW() AND (p.effective_until IS NULL OR p.effective_until>NOW())
$$ LANGUAGE sql STABLE;

-- Whether the partner can take this trip's delivery commission within the
-- floor. Same amount commission.ReserveDelivery holds; prepaid jobs and
-- trips without a delivery commission are always coverable. Used by matching
-- so offers only go to partners who can accept them.
CREATE OR REPLACE FUNCTION driver_commission_coverable(target_driver UUID,target_trip UUID) RETURNS BOOLEAN AS $$
 SELECT COALESCE((
  SELECT CASE WHEN j.payment_method='prepaid' OR q.commission_policy_id IS NULL THEN 0
   ELSE COALESCE(q.fare_kobo*p.commission_bps/10000,0) END
   -COALESCE((SELECT r.reserved_kobo FROM service_commission_reservations r
     WHERE r.trip_id=j.trip_id AND r.driver_id=target_driver AND r.state='held'),0)
  <=COALESCE((SELECT balance_kobo-refund_reserved_kobo-commission_reserved_kobo
     FROM driver_operating_accounts WHERE driver_id=target_driver),0)
   +operating_negative_floor_kobo(t.market_code)
  FROM delivery_jobs j JOIN delivery_quotes q ON q.id=j.quote_id JOIN trips t ON t.id=j.trip_id
  LEFT JOIN service_commission_policies p ON p.id=q.commission_policy_id
  WHERE j.trip_id=target_trip),TRUE)
$$ LANGUAGE sql STABLE;

-- Held commissions may use the floor of the markets their trips are in;
-- refund reservations stay fully funded (admin refunds check that themselves).
CREATE OR REPLACE FUNCTION protect_refund_reservation() RETURNS TRIGGER AS $$
DECLARE
 floor_kobo BIGINT := 0;
BEGIN
 IF NEW.commission_reserved_kobo>0 THEN
  SELECT COALESCE(MAX(operating_negative_floor_kobo(t.market_code)),0) INTO floor_kobo
  FROM service_commission_reservations r JOIN trips t ON t.id=r.trip_id
  WHERE r.driver_id=NEW.driver_id AND r.state='held';
 END IF;
 IF NEW.refund_reserved_kobo+NEW.commission_reserved_kobo>0
  AND NEW.balance_kobo+floor_kobo<NEW.refund_reserved_kobo+NEW.commission_reserved_kobo THEN
  RAISE EXCEPTION 'operating balance is reserved for pending refunds or commissions';
 END IF;
 RETURN NEW;
END;
$$ LANGUAGE plpgsql;
