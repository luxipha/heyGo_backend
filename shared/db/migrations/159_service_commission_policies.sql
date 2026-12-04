-- Rates are deliberately not seeded: enabling a commercial fee requires an
-- explicit audited policy. Old quotes retain their historical rate contract.
ALTER TABLE delivery_rate_policies DROP CONSTRAINT delivery_zero_commission;
CREATE TABLE service_commission_policies (
 id UUID PRIMARY KEY, service TEXT NOT NULL CHECK(length(service) BETWEEN 1 AND 64),
 market_code TEXT NOT NULL, version BIGINT GENERATED ALWAYS AS IDENTITY UNIQUE,
 enabled BOOLEAN NOT NULL,
 commission_bps INT NOT NULL CHECK(commission_bps BETWEEN 0 AND 10000),
 cancellation_before_pickup_bps INT NOT NULL CHECK(cancellation_before_pickup_bps=0),
 return_fare_bps INT NOT NULL CHECK(return_fare_bps BETWEEN 0 AND 10000),
 reason TEXT NOT NULL CHECK(length(trim(reason)) BETWEEN 1 AND 500),
 created_by UUID NOT NULL REFERENCES admin_users(id), created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX service_commission_latest ON service_commission_policies(service,market_code,version DESC);
CREATE TRIGGER service_commission_immutable BEFORE UPDATE OR DELETE ON service_commission_policies FOR EACH ROW EXECUTE FUNCTION heroes_immutable_record();
ALTER TABLE delivery_quotes ADD COLUMN commission_policy_id UUID REFERENCES service_commission_policies(id);
CREATE TABLE service_commission_reservations (
 trip_id UUID PRIMARY KEY REFERENCES trips(id), driver_id UUID NOT NULL REFERENCES users(id),
 policy_id UUID NOT NULL REFERENCES service_commission_policies(id),
 reserved_kobo BIGINT NOT NULL CHECK(reserved_kobo>=0),
 state TEXT NOT NULL CHECK(state IN('held','settled','released')), updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
ALTER TABLE driver_operating_accounts ADD COLUMN commission_reserved_kobo BIGINT NOT NULL DEFAULT 0 CHECK(commission_reserved_kobo>=0);
CREATE OR REPLACE FUNCTION protect_refund_reservation() RETURNS TRIGGER AS $$
BEGIN
 IF NEW.refund_reserved_kobo+NEW.commission_reserved_kobo>0 AND NEW.balance_kobo<NEW.refund_reserved_kobo+NEW.commission_reserved_kobo THEN
  RAISE EXCEPTION 'operating balance is reserved for pending refunds or commissions';
 END IF;
 RETURN NEW;
END;
$$ LANGUAGE plpgsql;
CREATE OR REPLACE FUNCTION driver_balance_eligible(target_driver UUID,target_market TEXT) RETURNS BOOLEAN AS $$
 SELECT target_market IS NOT NULL AND COUNT(*)=1
 AND COALESCE((SELECT balance_kobo-refund_reserved_kobo-commission_reserved_kobo FROM driver_operating_accounts WHERE driver_id=target_driver),0)>=MIN(p.minimum_kobo)
 AND COALESCE((SELECT SUM(c.amount_kobo-COALESCE(r.repaid_kobo,0)) FROM trip_statutory_charges c LEFT JOIN
 (SELECT charge_id,SUM(amount_kobo) repaid_kobo FROM statutory_charge_repayments GROUP BY charge_id) r ON r.charge_id=c.id
 WHERE c.driver_id=target_driver AND c.bearer='driver' AND c.funding_source='operating_balance'),0)=0
 FROM operating_balance_policies p WHERE p.market_code=target_market AND p.status='approved'
 AND p.effective_from<=NOW() AND (p.effective_until IS NULL OR p.effective_until>NOW())
$$ LANGUAGE sql STABLE;
ALTER TABLE driver_operating_entries DROP CONSTRAINT driver_operating_entries_kind_check;
ALTER TABLE driver_operating_entries DROP CONSTRAINT driver_operating_entries_check;
ALTER TABLE driver_operating_entries ADD CHECK(kind IN('topup','statutory_charge','reversal','no_show_transfer','rider_credit_payment','referral_reward','trip_collection','delivery_collection','delivery_commission','service_commission'));
ALTER TABLE driver_operating_entries ADD CHECK((kind IN('topup','referral_reward','rider_credit_payment','trip_collection','delivery_collection') AND delta_kobo>0) OR (kind IN('statutory_charge','delivery_commission','service_commission') AND delta_kobo<0) OR kind IN('reversal','no_show_transfer'));
CREATE OR REPLACE FUNCTION delivery_metadata(trip UUID) RETURNS JSONB LANGUAGE SQL STABLE AS $$
 SELECT jsonb_build_object('express',p.service='express','size',q.draft->>'size','weightKg',(q.draft->>'weightGrams')::numeric/1000,
 'description',q.draft->>'contents','instructions',q.draft->>'instructions','senderName',q.draft->>'senderName','recipientName',q.draft->>'recipientName',
 'paymentStatus',CASE WHEN j.payment_method='prepaid' THEN CASE WHEN pay.status='paid' THEN 'prepaid' ELSE 'unknown' END ELSE j.payment_method END,
 'collectKobo',CASE WHEN j.payment_method='prepaid' THEN 0 WHEN j.stage IN('returning','returned') THEN COALESCE(q.fare_kobo*cp.return_fare_bps/10000,0) ELSE q.fare_kobo END,
 'commissionBps',COALESCE(cp.commission_bps,p.commission_bps),
 'commissionKobo',q.fare_kobo*COALESCE(cp.commission_bps,p.commission_bps)/10000,'status',j.stage)
 FROM delivery_jobs j JOIN delivery_quotes q ON q.id=j.quote_id JOIN delivery_rate_policies p ON p.version=q.policy_version
 LEFT JOIN service_commission_policies cp ON cp.id=q.commission_policy_id LEFT JOIN delivery_payments pay ON pay.trip_id=j.trip_id WHERE j.trip_id=trip
$$;
