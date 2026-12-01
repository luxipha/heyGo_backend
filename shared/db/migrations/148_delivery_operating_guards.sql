ALTER TABLE delivery_refunds ADD COLUMN bank_account_ciphertext BYTEA;
ALTER TABLE delivery_refunds ADD COLUMN bank_code TEXT;
ALTER TABLE delivery_refunds ADD COLUMN bank_name TEXT;
ALTER TABLE delivery_refunds ADD COLUMN destination_verified_at TIMESTAMPTZ;
ALTER TABLE delivery_refunds ADD COLUMN execution_token UUID;
ALTER TABLE delivery_refunds ADD COLUMN execution_lease_until TIMESTAMPTZ;
ALTER TABLE delivery_refunds ADD COLUMN submitted_at TIMESTAMPTZ;
CREATE TABLE delivery_collections (
 trip_id UUID PRIMARY KEY REFERENCES delivery_jobs(trip_id), driver_id UUID NOT NULL REFERENCES users(id),
 method TEXT NOT NULL CHECK(method IN('prepaid','cash_on_delivery','transfer_on_delivery')),
 amount_kobo BIGINT NOT NULL CHECK(amount_kobo>=0), provider_verified BOOLEAN NOT NULL,
 recorded_at TIMESTAMPTZ NOT NULL DEFAULT now(), CHECK((method='prepaid')=provider_verified)
);
CREATE TRIGGER delivery_collections_immutable BEFORE UPDATE OR DELETE ON delivery_collections FOR EACH ROW EXECUTE FUNCTION heroes_immutable_record();
-- A distinct provider-approved delivery template avoids labelling a handover
-- code as a sign-in code. It is deliberately not copied from auth settings.
CREATE TABLE delivery_sms_settings (
 id INTEGER PRIMARY KEY CHECK(id=1), template_code TEXT NOT NULL CHECK(length(trim(template_code)) BETWEEN 1 AND 100),
 updated_by UUID NOT NULL REFERENCES admin_users(id), updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
ALTER FUNCTION driver_schedule_allows(UUID,UUID) RENAME TO driver_passenger_schedule_allows;
CREATE FUNCTION driver_schedule_allows(owner UUID,active_trip UUID) RETURNS BOOLEAN LANGUAGE SQL STABLE AS $$
 SELECT driver_passenger_schedule_allows(owner,active_trip) AND NOT EXISTS(
 SELECT 1 FROM delivery_jobs j WHERE j.claimed_driver_id=owner AND j.stage IN('scheduled','searching','collected','returning')
 AND (active_trip IS NULL OR j.trip_id<>active_trip)
 AND j.pickup_at-INTERVAL '15 minutes'<=now()+CASE WHEN active_trip IS NULL THEN INTERVAL '0 seconds' ELSE
 make_interval(secs=>COALESCE((SELECT GREATEST(0,LEAST(86400,(f.route->'routes'->0->>'duration')::float8))+900 FROM trips t JOIN ride_fares f ON f.id=t.ride_fare_id WHERE t.id=active_trip),86400)) END)
$$;
