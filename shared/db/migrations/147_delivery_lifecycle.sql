-- Delivery records share the proven trip dispatch reservation, but own custody,
-- payment and scheduled lifecycle. No commercial policy is enabled implicitly.
ALTER TABLE trips DROP CONSTRAINT trips_status_check;
ALTER TABLE trips ADD CONSTRAINT trips_status_check CHECK(status IN('delivery_waiting','pending','assigned','accepted','arrived','started','completed','cancelled'));
CREATE TABLE delivery_rate_policies (
 version BIGSERIAL PRIMARY KEY, market_code TEXT NOT NULL, service TEXT NOT NULL CHECK(service IN('express','scheduled')),
 size TEXT NOT NULL CHECK(size IN('envelope','small','medium','large')), enabled BOOLEAN NOT NULL DEFAULT FALSE,
 base_kobo BIGINT NOT NULL CHECK(base_kobo BETWEEN 1 AND 100000000), per_km_kobo BIGINT NOT NULL CHECK(per_km_kobo BETWEEN 0 AND 1000000),
 max_weight_grams INT NOT NULL CHECK(max_weight_grams BETWEEN 1 AND 100000), max_distance_meters INT NOT NULL CHECK(max_distance_meters BETWEEN 100 AND 500000),
 minimum_advance_hours INT NOT NULL CHECK(minimum_advance_hours BETWEEN 1 AND 720),
 commission_bps INT NOT NULL CHECK(commission_bps BETWEEN 0 AND 10000), return_earning_bps INT NOT NULL CHECK(return_earning_bps BETWEEN 0 AND 10000),
 payment_methods TEXT[] NOT NULL CHECK(cardinality(payment_methods)>0 AND payment_methods<@ARRAY['prepaid','cash_on_delivery','transfer_on_delivery']::text[]),
 created_by UUID NOT NULL REFERENCES admin_users(id), reason TEXT NOT NULL CHECK(length(trim(reason)) BETWEEN 1 AND 500), created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE TRIGGER delivery_rates_immutable BEFORE UPDATE OR DELETE ON delivery_rate_policies FOR EACH ROW EXECUTE FUNCTION heroes_immutable_record();
CREATE TABLE delivery_quotes (
 id UUID PRIMARY KEY, rider_id UUID NOT NULL REFERENCES users(id), policy_version BIGINT NOT NULL REFERENCES delivery_rate_policies(version),
 draft JSONB NOT NULL, route JSONB NOT NULL, fare_kobo BIGINT NOT NULL CHECK(fare_kobo BETWEEN 1 AND 100000000),
 created_at TIMESTAMPTZ NOT NULL DEFAULT now(), expires_at TIMESTAMPTZ NOT NULL, booked_trip_id UUID UNIQUE REFERENCES trips(id)
);
CREATE INDEX delivery_quote_owner ON delivery_quotes(rider_id,created_at DESC);
CREATE TABLE delivery_jobs (
 trip_id UUID PRIMARY KEY REFERENCES trips(id), quote_id UUID NOT NULL UNIQUE REFERENCES delivery_quotes(id),
 stage TEXT NOT NULL CHECK(stage IN('awaiting_payment','scheduled','searching','collected','returning','returned','delivered','cancelled','expired')),
 payment_method TEXT NOT NULL CHECK(payment_method IN('prepaid','cash_on_delivery','transfer_on_delivery')),
 pickup_at TIMESTAMPTZ NOT NULL, claim_by TIMESTAMPTZ NOT NULL, claimed_driver_id UUID REFERENCES users(id),
 version BIGINT NOT NULL DEFAULT 1, pickup_secret BYTEA NOT NULL, delivery_secret BYTEA NOT NULL, return_secret BYTEA NOT NULL,
 tracking_hash BYTEA NOT NULL UNIQUE, tracking_secret BYTEA NOT NULL,
 pickup_attempts INT NOT NULL DEFAULT 0 CHECK(pickup_attempts BETWEEN 0 AND 5), delivery_attempts INT NOT NULL DEFAULT 0 CHECK(delivery_attempts BETWEEN 0 AND 5), return_attempts INT NOT NULL DEFAULT 0 CHECK(return_attempts BETWEEN 0 AND 5),
 created_at TIMESTAMPTZ NOT NULL DEFAULT now(), updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX delivery_jobs_due ON delivery_jobs(pickup_at) WHERE stage IN('awaiting_payment','scheduled','searching');
CREATE TABLE delivery_actions (
 trip_id UUID NOT NULL REFERENCES delivery_jobs(trip_id), request_id UUID NOT NULL, actor_id UUID NOT NULL REFERENCES users(id),
 action TEXT NOT NULL, request_hash BYTEA NOT NULL, revision BIGINT NOT NULL, created_at TIMESTAMPTZ NOT NULL DEFAULT now(), PRIMARY KEY(trip_id,request_id)
);
CREATE TRIGGER delivery_actions_immutable BEFORE UPDATE OR DELETE ON delivery_actions FOR EACH ROW EXECUTE FUNCTION heroes_immutable_record();
CREATE TABLE delivery_uploads (
 id UUID PRIMARY KEY, trip_id UUID NOT NULL REFERENCES delivery_jobs(trip_id), driver_id UUID NOT NULL REFERENCES users(id),
 phase TEXT NOT NULL CHECK(phase IN('pickup','delivery','return')), object_key TEXT NOT NULL UNIQUE,
 content_type TEXT NOT NULL CHECK(content_type IN('image/jpeg','image/png')), size_bytes INT NOT NULL CHECK(size_bytes BETWEEN 1 AND 8388608),
 expires_at TIMESTAMPTZ NOT NULL, consumed_at TIMESTAMPTZ, created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE TABLE delivery_issues (
 id UUID PRIMARY KEY, trip_id UUID NOT NULL REFERENCES delivery_jobs(trip_id), actor_id UUID NOT NULL REFERENCES users(id),
 reason TEXT NOT NULL CHECK(length(trim(reason)) BETWEEN 1 AND 1000), status TEXT NOT NULL DEFAULT 'open' CHECK(status IN('open','resolved')),
 resolution TEXT, resolved_by UUID REFERENCES admin_users(id), created_at TIMESTAMPTZ NOT NULL DEFAULT now(), resolved_at TIMESTAMPTZ
);
CREATE TABLE delivery_code_requests (
 id UUID PRIMARY KEY, trip_id UUID NOT NULL REFERENCES delivery_jobs(trip_id), phone TEXT NOT NULL, phase TEXT NOT NULL,
 created_at TIMESTAMPTZ NOT NULL DEFAULT now(), provider_accepted BOOLEAN NOT NULL DEFAULT false
);
CREATE INDEX delivery_code_budget ON delivery_code_requests(phone,created_at DESC);
CREATE TABLE delivery_payments (
 trip_id UUID PRIMARY KEY REFERENCES delivery_jobs(trip_id), payment_reference TEXT NOT NULL UNIQUE, transaction_reference TEXT UNIQUE,
 amount_kobo BIGINT NOT NULL CHECK(amount_kobo>0), monnify_config_version BIGINT NOT NULL,
 status TEXT NOT NULL DEFAULT 'pending' CHECK(status IN('pending','paid','review','failed')), checkout_url TEXT,
 initialization_token UUID, initialization_lease_until TIMESTAMPTZ, verified_at TIMESTAMPTZ,
 created_at TIMESTAMPTZ NOT NULL DEFAULT now(), updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE TABLE delivery_refunds (
 trip_id UUID PRIMARY KEY REFERENCES delivery_jobs(trip_id), refund_reference TEXT NOT NULL UNIQUE,
 amount_kobo BIGINT NOT NULL CHECK(amount_kobo>0), reason TEXT NOT NULL,
 status TEXT NOT NULL DEFAULT 'pending' CHECK(status IN('pending','processing','completed','review','failed')),
 created_at TIMESTAMPTZ NOT NULL DEFAULT now(), updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
-- Same-direction claims are explicit declarations of an upcoming journey.
CREATE TABLE delivery_driver_routes (
 id UUID PRIMARY KEY, driver_id UUID NOT NULL REFERENCES users(id), market_code TEXT NOT NULL,
 path GEOGRAPHY(LINESTRING,4326) NOT NULL, departure_at TIMESTAMPTZ NOT NULL, arrival_at TIMESTAMPTZ NOT NULL,
 version BIGINT NOT NULL DEFAULT 1, cancelled_at TIMESTAMPTZ, created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
 CHECK(arrival_at>departure_at AND arrival_at<=departure_at+INTERVAL '12 hours')
);
ALTER TABLE delivery_jobs ADD COLUMN claimed_route_id UUID REFERENCES delivery_driver_routes(id);
-- Keep the original capacity gate, then bind a scheduled offer to its claimant.
ALTER FUNCTION logistics_trip_candidate(UUID,UUID) RENAME TO logistics_capacity_candidate;
CREATE FUNCTION logistics_trip_candidate(owner UUID,trip UUID) RETURNS BOOLEAN LANGUAGE SQL STABLE AS $$
 SELECT logistics_capacity_candidate(owner,trip) AND NOT EXISTS(
 SELECT 1 FROM delivery_jobs j JOIN delivery_quotes q ON q.id=j.quote_id JOIN delivery_rate_policies p ON p.version=q.policy_version
 WHERE j.trip_id=trip AND (j.stage NOT IN('searching','scheduled') OR (p.service='scheduled' AND j.claimed_driver_id IS DISTINCT FROM owner)))
$$;
CREATE FUNCTION delivery_metadata(trip UUID) RETURNS JSONB LANGUAGE SQL STABLE AS $$
 SELECT jsonb_build_object('express',p.service='express','size',q.draft->>'size','weightKg',(q.draft->>'weightGrams')::numeric/1000,
 'description',q.draft->>'contents','instructions',q.draft->>'instructions','senderName',q.draft->>'senderName','recipientName',q.draft->>'recipientName',
 'paymentStatus',CASE WHEN j.payment_method='prepaid' THEN CASE WHEN pay.status='paid' THEN 'prepaid' ELSE 'unknown' END ELSE j.payment_method END,
 'collectKobo',CASE WHEN j.payment_method='prepaid' THEN 0 ELSE q.fare_kobo END,'status',j.stage)
 FROM delivery_jobs j JOIN delivery_quotes q ON q.id=j.quote_id JOIN delivery_rate_policies p ON p.version=q.policy_version LEFT JOIN delivery_payments pay ON pay.trip_id=j.trip_id WHERE j.trip_id=trip
$$;
