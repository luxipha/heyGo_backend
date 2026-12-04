-- The legacy policy column belongs to the provider when both snapshots exist.
ALTER TABLE users ADD COLUMN consumer_trust_policy_version TEXT;
-- Only consumer-only legacy policies have unambiguous provenance.
UPDATE users SET consumer_trust_policy_version=trust_score_policy_version
 WHERE consumer_trust_score IS NOT NULL AND provider_trust_score IS NULL;
-- Do not keep presenting a known-ambiguous provider policy as consumer history.
UPDATE consumer_trust_snapshots s SET policy_version=''
 FROM users u WHERE s.user_id=u.id AND u.provider_trust_score IS NOT NULL
 AND u.consumer_trust_score IS NOT NULL AND u.consumer_trust_policy_version IS NULL
 AND s.policy_version=COALESCE(u.trust_score_policy_version,'');
DROP TRIGGER consumer_trust_snapshot_record ON users;
CREATE OR REPLACE FUNCTION record_consumer_trust_snapshot() RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
 IF NEW.consumer_trust_score IS NULL THEN
   DELETE FROM consumer_trust_snapshots WHERE user_id=NEW.id;
   RETURN NEW;
 END IF;
 IF TG_OP='UPDATE' AND ROW(NEW.consumer_trust_score,NEW.consumer_trust_status,NEW.trust_score_updated_at,NEW.consumer_trust_policy_version)
   IS NOT DISTINCT FROM ROW(OLD.consumer_trust_score,OLD.consumer_trust_status,OLD.trust_score_updated_at,OLD.consumer_trust_policy_version) THEN
   RETURN NEW;
 END IF;
 INSERT INTO consumer_trust_snapshots(user_id,score,status,calculated_at,policy_version)
 VALUES(NEW.id,NEW.consumer_trust_score,COALESCE(NEW.consumer_trust_status,''),NEW.trust_score_updated_at,COALESCE(NEW.consumer_trust_policy_version,''));
 RETURN NEW;
END $$;
CREATE TRIGGER consumer_trust_snapshot_record AFTER INSERT OR UPDATE OF consumer_trust_score,consumer_trust_status,trust_score_updated_at,consumer_trust_policy_version ON users
 FOR EACH ROW EXECUTE FUNCTION record_consumer_trust_snapshot();
