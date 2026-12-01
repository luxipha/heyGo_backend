-- Minimal stand-in for the tables the eligibility function reads.
CREATE TABLE users(id uuid PRIMARY KEY DEFAULT gen_random_uuid(), created_at timestamptz NOT NULL DEFAULT now(), active boolean NOT NULL DEFAULT true, roles text[] NOT NULL DEFAULT ARRAY['driver']);
CREATE TABLE driver_vehicle_records(id uuid PRIMARY KEY DEFAULT gen_random_uuid(), driver_id uuid, review_status text, approval_status text, approved_at timestamptz, updated_at timestamptz DEFAULT now(), inspection_revision bigint DEFAULT 0);
CREATE TABLE driver_documents_records(id uuid PRIMARY KEY DEFAULT gen_random_uuid(), driver_id uuid, vehicle_id uuid, type text, status text, expires_at timestamptz, updated_at timestamptz DEFAULT now(), submitted_at timestamptz DEFAULT now());
CREATE TABLE driver_inspections_records(id uuid PRIMARY KEY DEFAULT gen_random_uuid(), vehicle_id uuid, status text, vehicle_revision bigint, updated_at timestamptz DEFAULT now(), created_at timestamptz DEFAULT now());
