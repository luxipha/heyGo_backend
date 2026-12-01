-- Partner declarations are deliberately separate from passenger eligibility and
-- from staff-reviewed delivery approval. No existing driver is auto-enrolled.
CREATE TABLE logistics_partner_profiles (
 driver_id UUID PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
 wheel_type TEXT NOT NULL CHECK(wheel_type IN('car','motorcycle','bicycle')),
 purpose TEXT NOT NULL CHECK(purpose IN('rides','packages','rides_and_packages')),
 carrier TEXT NOT NULL,
 max_weight_grams INTEGER NOT NULL,
 package_slots INTEGER NOT NULL,
 sizes TEXT[] NOT NULL,
 with_passengers BOOLEAN NOT NULL DEFAULT FALSE,
 version BIGINT NOT NULL DEFAULT 1 CHECK(version>0),
 updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
 CHECK(wheel_type='car' OR purpose='packages'),
 CHECK(NOT with_passengers OR (wheel_type='car' AND purpose='rides_and_packages')),
 CHECK(sizes <@ ARRAY['envelope','small','medium','large']::TEXT[]),
 CHECK(wheel_type='car' OR NOT 'large'=ANY(sizes)),
 CHECK(purpose='rides' OR (wheel_type='car' AND carrier='boot') OR (wheel_type<>'car' AND carrier IN('backpack','box','big_box'))),
 CHECK(wheel_type='car' OR carrier<>'backpack' OR NOT 'medium'=ANY(sizes)),
 CHECK((purpose='rides' AND carrier='' AND max_weight_grams=0 AND package_slots=0 AND cardinality(sizes)=0 AND NOT with_passengers)
 OR (purpose<>'rides' AND max_weight_grams BETWEEN 1 AND 100000 AND package_slots BETWEEN 1 AND 20 AND cardinality(sizes) BETWEEN 1 AND 4))
);
