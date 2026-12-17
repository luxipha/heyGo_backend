-- Suspension is independent of application approval and survives profile edits.
ALTER TABLE driver_profiles ADD COLUMN suspended BOOLEAN NOT NULL DEFAULT FALSE,
 ADD COLUMN suspension_reason TEXT NOT NULL DEFAULT '',
 ADD COLUMN suspension_revision BIGINT NOT NULL DEFAULT 0,
 ADD COLUMN suspension_updated_at TIMESTAMPTZ;
CREATE OR REPLACE FUNCTION driver_partner_approved(owner UUID) RETURNS BOOLEAN LANGUAGE SQL STABLE AS $$
 SELECT COALESCE((SELECT u.active AND NOT p.suspended AND (u.phone_verified_at IS NOT NULL AND COALESCE(u.phone_e164,'')<>'') AND p.manual_verification_status='approved' AND p.admin_status='approved' AND p.admin_reviewed_at>=p.updated_at AND reviewed_vehicle_ready(u.id,selected_driver_vehicle(u.id))
  AND (driver_vehicle_kind(u.id)='bicycle' OR COALESCE((SELECT d.status='approved' AND (d.expires_at IS NULL OR d.expires_at>NOW()) AND p.admin_reviewed_at>=d.updated_at FROM driver_documents_records d WHERE d.driver_id=u.id AND d.type='driver_license' AND d.vehicle_id IS NULL ORDER BY d.submitted_at DESC,d.id DESC LIMIT 1),FALSE))
  FROM users u JOIN driver_profiles p ON p.driver_id=u.id WHERE u.id=owner),FALSE)
$$;

-- eligible_to_drive keeps its meaning everywhere it is read (passenger
-- matching, driver-to-driver referral rewards, Hero onboarding): an approved
-- car. Motorbikes and bicycles never become passenger drivers; their approval
-- is reached through driver_delivery_approved below. Cars are unchanged.
CREATE OR REPLACE VIEW driver_eligibility AS SELECT u.id AS driver_id,u.active AND NOT p.suspended AND (u.phone_verified_at IS NOT NULL AND COALESCE(u.phone_e164,'')<>'') AND p.manual_verification_status='approved' AND p.admin_status='approved' AND p.admin_reviewed_at>=p.updated_at AND reviewed_vehicle_ready(u.id,selected_driver_vehicle(u.id)) AND COALESCE((SELECT d.status='approved' AND (d.expires_at IS NULL OR d.expires_at>NOW()) AND p.admin_reviewed_at>=d.updated_at FROM driver_documents_records d WHERE d.driver_id=u.id AND d.type='driver_license' AND d.vehicle_id IS NULL ORDER BY d.submitted_at DESC,d.id DESC LIMIT 1),FALSE) AND driver_vehicle_kind(u.id)='car' AS eligible_to_drive FROM users u JOIN driver_profiles p ON p.driver_id=u.id;

-- Lock the account on creation/acceptance of work, covering older API clients
-- and dispatch transactions that selected a candidate just before suspension.
CREATE FUNCTION reject_suspended_partner_work() RETURNS TRIGGER LANGUAGE plpgsql AS $$
DECLARE owner UUID; blocked BOOLEAN;
BEGIN
 IF TG_TABLE_NAME='driver_assignments' THEN
  IF NEW.status NOT IN ('offered','accepted') OR (TG_OP='UPDATE' AND NEW.status IS NOT DISTINCT FROM OLD.status AND NEW.driver_id IS NOT DISTINCT FROM OLD.driver_id) THEN RETURN NEW; END IF;
  owner:=NEW.driver_id;
 ELSIF TG_TABLE_NAME='scheduled_rides' THEN
  IF NEW.driver_id IS NULL OR (TG_OP='UPDATE' AND NEW.driver_id IS NOT DISTINCT FROM OLD.driver_id) THEN RETURN NEW; END IF;
  owner:=NEW.driver_id;
 ELSE
  IF NEW.claimed_driver_id IS NULL OR (TG_OP='UPDATE' AND NEW.claimed_driver_id IS NOT DISTINCT FROM OLD.claimed_driver_id) THEN RETURN NEW; END IF;
  owner:=NEW.claimed_driver_id;
 END IF;
 SELECT suspended INTO blocked FROM driver_profiles WHERE driver_id=owner FOR UPDATE;
 IF blocked THEN RAISE EXCEPTION 'Partner is suspended' USING ERRCODE='23514'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER suspension_assignment_guard BEFORE INSERT OR UPDATE ON driver_assignments FOR EACH ROW EXECUTE FUNCTION reject_suspended_partner_work();
CREATE TRIGGER suspension_schedule_guard BEFORE INSERT OR UPDATE ON scheduled_rides FOR EACH ROW EXECUTE FUNCTION reject_suspended_partner_work();
CREATE TRIGGER suspension_delivery_guard BEFORE INSERT OR UPDATE ON delivery_jobs FOR EACH ROW EXECUTE FUNCTION reject_suspended_partner_work();
