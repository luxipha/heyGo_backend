-- Durable notifications are captured in the same transaction as the source event.
-- No historical backfill: only new transitions produce alerts.
ALTER TABLE hero_notifications DROP CONSTRAINT hero_notifications_type_check;
ALTER TABLE hero_notifications ADD CONSTRAINT hero_notifications_type_check CHECK(type IN
 ('goal_reminder','venue_update','driver_approved','driver_first_online','reward_qualified','reward_credited','venue_earning','payout_paid','payout_problem'));
ALTER TABLE hero_notifications ADD COLUMN read_at TIMESTAMPTZ;
CREATE OR REPLACE FUNCTION hero_notification_allowed(hero UUID, kind TEXT) RETURNS BOOLEAN LANGUAGE sql STABLE AS $$
 SELECT EXISTS(SELECT 1 FROM heroes_accounts WHERE id=hero AND active) AND COALESCE((
 SELECT CASE WHEN kind='goal_reminder' THEN COALESCE((reminders->>'streak')::boolean,TRUE)
 WHEN kind='venue_update' THEN COALESCE((reminders->>'venue')::boolean,TRUE)
 WHEN kind IN ('driver_approved','driver_first_online') THEN COALESCE((reminders->>'drivers')::boolean,TRUE)
 WHEN kind IN ('reward_qualified','reward_credited','venue_earning','payout_paid','payout_problem') THEN COALESCE((reminders->>'earnings')::boolean,TRUE)
 ELSE FALSE END FROM hero_game_prefs WHERE hero_id=hero),kind IN ('venue_update','driver_approved','driver_first_online','reward_qualified','reward_credited','venue_earning','payout_paid','payout_problem'))
$$;

-- Preferences control push only; the inbox always retains the event.
CREATE FUNCTION hero_event_note(owner UUID, kind TEXT, key TEXT, heading TEXT, body TEXT, destination TEXT) RETURNS VOID LANGUAGE sql AS $$
 INSERT INTO hero_notifications(hero_id,type,dedupe_key,title,message,link)
 SELECT owner,kind,key,heading,body,destination WHERE owner IS NOT NULL
 ON CONFLICT(dedupe_key) DO NOTHING
$$;
CREATE FUNCTION hero_partner_label(owner UUID, partner UUID) RETURNS TEXT LANGUAGE sql STABLE AS $$
 SELECT COALESCE((SELECT NULLIF(l.name,'') FROM heroes_driver_leads l JOIN users u ON u.phone_e164=l.phone WHERE l.hero_id=owner AND u.id=partner LIMIT 1),
 (SELECT NULLIF(display_name,'') FROM driver_profiles WHERE driver_id=partner),'Your partner')
$$;
CREATE FUNCTION hero_referral_notify() RETURNS TRIGGER LANGUAGE plpgsql AS $$
DECLARE owner UUID; partner UUID;
BEGIN
 IF TG_TABLE_NAME='heroes_referrals' THEN owner:=NEW.hero_id; partner:=NEW.driver_id;
 ELSE IF NEW.inviter_role<>'hero' THEN RETURN NEW; END IF; owner:=NEW.hero_id; partner:=NEW.invitee_id; END IF;
 IF NEW.onboarded_at IS NOT NULL AND (TG_OP='INSERT' OR OLD.onboarded_at IS NULL) THEN
 PERFORM hero_event_note(owner,'driver_approved','approved:'||partner,
 'Your partner is approved',hero_partner_label(owner,partner)||' has completed approval. View their progress.','/?tab=drivers');
 END IF;
 IF TG_TABLE_NAME='referral_attributions' THEN
  IF NEW.qualified_at IS NOT NULL AND NEW.credited_at IS NULL AND (TG_OP='INSERT' OR OLD.qualified_at IS NULL)
   AND NOT EXISTS(SELECT 1 FROM hero_referral_stages WHERE referral_id=NEW.id) THEN
   PERFORM hero_event_note(owner,'reward_qualified','single-qualified:'||NEW.id,'Reward awaiting approval','Your partner reached a reward milestone. The reward is awaiting approval.','/?tab=earnings');
  END IF;
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER hero_referral_notify AFTER INSERT OR UPDATE OF onboarded_at,qualified_at ON referral_attributions FOR EACH ROW EXECUTE FUNCTION hero_referral_notify();
CREATE TRIGGER hero_legacy_referral_notify AFTER INSERT OR UPDATE OF onboarded_at ON heroes_referrals FOR EACH ROW EXECUTE FUNCTION hero_referral_notify();
-- Check the completed transaction, rather than an intermediate review status.
CREATE FUNCTION hero_partner_approval_notify() RETURNS TRIGGER LANGUAGE plpgsql AS $$
DECLARE owner UUID;
BEGIN
 IF COALESCE((SELECT eligible_to_drive FROM driver_eligibility WHERE driver_id=NEW.driver_id),FALSE) OR driver_delivery_approved(NEW.driver_id) THEN
  FOR owner IN SELECT hero_id FROM heroes_all_referrals WHERE driver_id=NEW.driver_id LOOP
   PERFORM hero_event_note(owner,'driver_approved','approved:'||NEW.driver_id,
    'Your partner is approved',hero_partner_label(owner,NEW.driver_id)||' has completed approval. View their progress.','/?tab=drivers');
  END LOOP;
 END IF;
 RETURN NEW;
END $$;
CREATE CONSTRAINT TRIGGER hero_partner_approval_note AFTER INSERT OR UPDATE ON driver_profiles
 DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION hero_partner_approval_notify();
CREATE FUNCTION hero_first_online_notify() RETURNS TRIGGER LANGUAGE plpgsql AS $$
DECLARE owner UUID;
BEGIN
 FOR owner IN SELECT hero_id FROM heroes_all_referrals WHERE driver_id=NEW.driver_id AND claimed_at<=NEW.first_online_at LOOP
 PERFORM hero_event_note(owner,'driver_first_online','first-online:'||NEW.driver_id,
 'Your partner went online',hero_partner_label(owner,NEW.driver_id)||' went online for the first time.','/?tab=drivers');
 END LOOP;
 RETURN NEW;
END $$;
CREATE TRIGGER hero_first_online_notify AFTER INSERT ON driver_first_online FOR EACH ROW EXECUTE FUNCTION hero_first_online_notify();
CREATE FUNCTION hero_money_notify() RETURNS TRIGGER LANGUAGE plpgsql AS $$
DECLARE owner UUID;
BEGIN
 IF TG_TABLE_NAME='hero_referral_stages' THEN
  IF NEW.qualified_at IS NOT NULL AND NEW.credited_at IS NULL AND (TG_OP='INSERT' OR OLD.qualified_at IS NULL) THEN
   SELECT hero_id INTO owner FROM referral_attributions WHERE id=NEW.referral_id;
   PERFORM hero_event_note(owner,'reward_qualified','qualified:'||NEW.id,'Reward awaiting approval','Your partner reached a reward milestone. The reward is awaiting approval.','/?tab=earnings');
  END IF;
 ELSIF TG_TABLE_NAME='heroes_wallet_entries' THEN
  PERFORM hero_event_note(NEW.hero_id,'reward_credited','credit:'||NEW.id,'Earnings added','New earnings have been added to your Heroes wallet. View the amount and details.','/?tab=earnings');
 ELSIF TG_TABLE_NAME='heroes_manual_payments' THEN
  PERFORM hero_event_note(NEW.hero_id,'payout_paid','payment:'||NEW.id,'Payment recorded','A payment to your bank account has been recorded. View the payment details.','/?tab=earnings');
 ELSIF TG_TABLE_NAME='heroes_payment_reversals' THEN
  SELECT hero_id INTO owner FROM heroes_manual_payments WHERE id=NEW.payment_id;
  PERFORM hero_event_note(owner,'payout_problem','reversal:'||NEW.payment_id,'Payment reversed','A payment was reversed. View your earnings for details.','/?tab=earnings');
 ELSIF TG_TABLE_NAME='hero_stage_payouts' THEN
  IF NEW.status IN ('FAILED','EXPIRED','REVERSED','CANCELLED','PENDING_AUTHORIZATION','OTP_EMAIL_DISPATCH_FAILED') AND (TG_OP='INSERT' OR NEW.status IS DISTINCT FROM OLD.status) THEN
   PERFORM hero_event_note(NEW.hero_id,'payout_problem','payout:'||NEW.id||':'||NEW.status,'Payment update','A reward payment needs attention. View its current status in Earnings.','/?tab=earnings');
  END IF;
 ELSIF TG_TABLE_NAME='hero_venue_earnings' THEN
  IF TG_OP='INSERT' OR (NEW.status IS DISTINCT FROM OLD.status AND NEW.status='rejected') THEN
   PERFORM hero_event_note(NEW.hero_id,'venue_earning','venue-earning:'||NEW.id||':'||NEW.status,'Venue earnings update',
    CASE NEW.status WHEN 'pending' THEN 'New venue earnings are awaiting review.' WHEN 'rejected' THEN 'Venue earnings were not approved. View the details.' ELSE 'Venue earnings have been approved.' END,'/?tab=earnings');
  END IF;
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER hero_stage_note AFTER INSERT OR UPDATE OF qualified_at ON hero_referral_stages FOR EACH ROW EXECUTE FUNCTION hero_money_notify();
CREATE TRIGGER hero_wallet_note AFTER INSERT ON heroes_wallet_entries FOR EACH ROW EXECUTE FUNCTION hero_money_notify();
CREATE TRIGGER hero_payment_note AFTER INSERT ON heroes_manual_payments FOR EACH ROW EXECUTE FUNCTION hero_money_notify();
CREATE TRIGGER hero_reversal_note AFTER INSERT ON heroes_payment_reversals FOR EACH ROW EXECUTE FUNCTION hero_money_notify();
CREATE TRIGGER hero_payout_note AFTER INSERT OR UPDATE OF status ON hero_stage_payouts FOR EACH ROW EXECUTE FUNCTION hero_money_notify();
CREATE TRIGGER hero_venue_earning_note AFTER INSERT OR UPDATE OF status ON hero_venue_earnings FOR EACH ROW EXECUTE FUNCTION hero_money_notify();

CREATE TABLE admin_notifications (
 id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
 category TEXT NOT NULL CHECK(category IN ('drivers','support','safety','finance','venues')),
 permission TEXT NOT NULL,
 dedupe_key TEXT NOT NULL UNIQUE,
 title TEXT NOT NULL, message TEXT NOT NULL, link TEXT NOT NULL,
 created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE TABLE admin_notification_reads (
 admin_id UUID NOT NULL REFERENCES admin_users(id) ON DELETE CASCADE,
 notification_id BIGINT NOT NULL REFERENCES admin_notifications(id) ON DELETE CASCADE,
 read_at TIMESTAMPTZ NOT NULL DEFAULT now(), PRIMARY KEY(admin_id,notification_id)
);
CREATE TABLE admin_notification_preferences (
 admin_id UUID PRIMARY KEY REFERENCES admin_users(id) ON DELETE CASCADE,
 categories JSONB NOT NULL DEFAULT '{}'
);
CREATE TABLE admin_devices (
 id UUID PRIMARY KEY, admin_id UUID NOT NULL REFERENCES admin_users(id) ON DELETE CASCADE,
 session_hash TEXT NOT NULL REFERENCES admin_sessions(token_hash) ON DELETE CASCADE,
 push_token TEXT NOT NULL UNIQUE CHECK(length(push_token) BETWEEN 1 AND 4096),
 updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE TABLE admin_notification_push_deliveries (
 id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
 notification_id BIGINT NOT NULL REFERENCES admin_notifications(id) ON DELETE CASCADE,
 device_id UUID NOT NULL REFERENCES admin_devices(id) ON DELETE CASCADE,
 status TEXT NOT NULL DEFAULT 'pending' CHECK(status IN ('pending','processing','sent','dead')),
 attempts INT NOT NULL DEFAULT 0, next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT now(),
 lease_until TIMESTAMPTZ, sent_at TIMESTAMPTZ, last_error TEXT NOT NULL DEFAULT '',
 UNIQUE(notification_id,device_id)
);
CREATE INDEX admin_push_pending ON admin_notification_push_deliveries(next_attempt_at,id) WHERE status IN ('pending','processing');
CREATE FUNCTION admin_event_note(kind TEXT, grant_name TEXT, key TEXT, heading TEXT, body TEXT, destination TEXT) RETURNS VOID LANGUAGE sql AS $$
 INSERT INTO admin_notifications(category,permission,dedupe_key,title,message,link)
 VALUES(kind,grant_name,key,heading,body,destination) ON CONFLICT(dedupe_key) DO NOTHING
$$;
CREATE FUNCTION admin_notification_fanout() RETURNS TRIGGER LANGUAGE plpgsql AS $$ BEGIN
 INSERT INTO admin_notification_push_deliveries(notification_id,device_id)
 SELECT NEW.id,d.id FROM admin_devices d JOIN admin_sessions s ON s.token_hash=d.session_hash
 WHERE s.revoked_at IS NULL AND s.expires_at>now();
 RETURN NEW;
END $$;
CREATE TRIGGER admin_notification_fanout AFTER INSERT ON admin_notifications FOR EACH ROW EXECUTE FUNCTION admin_notification_fanout();

CREATE FUNCTION admin_event_notify() RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
 IF TG_TABLE_NAME='driver_profiles' THEN
  PERFORM admin_event_note('drivers','onboarding.read','signup:'||NEW.driver_id,'New partner signup','A new partner joined. Open their onboarding progress.','/?view=onboarding&driver='||NEW.driver_id);
 ELSIF TG_TABLE_NAME='driver_documents_records' THEN
  IF NEW.status IN ('pending','under_review') AND (TG_OP='INSERT' OR NEW.status IS DISTINCT FROM OLD.status) THEN
   PERFORM admin_event_note('drivers','drivers.read','document:'||NEW.id||':'||NEW.status,'Document ready for review','A partner submitted a document. Open verification to review it.','/?view=verification&id='||NEW.driver_id);
  END IF;
 ELSIF TG_TABLE_NAME='support_cases' THEN
  PERFORM admin_event_note('support','support.read','case:'||NEW.id,'New support case','A new case needs staff attention.','/?view=support&id='||NEW.id);
 ELSIF TG_TABLE_NAME='support_case_messages' THEN
  IF NEW.sender_kind='user' AND EXISTS(SELECT 1 FROM support_case_messages WHERE case_id=NEW.case_id AND id<>NEW.id) THEN
   PERFORM admin_event_note('support','support.read','message:'||NEW.id,'New support reply','A customer replied to a support case.','/?view=support&id='||NEW.case_id);
  END IF;
 ELSIF TG_TABLE_NAME='safety_incidents' THEN
  IF TG_OP='INSERT' OR (NEW.status IS DISTINCT FROM OLD.status AND NEW.status='escalated') OR (NEW.severity IS DISTINCT FROM OLD.severity AND NEW.severity IN ('high','critical')) THEN
   PERFORM admin_event_note('safety','safety.read','incident:'||NEW.id||':'||NEW.status||':'||NEW.severity,'Safety case needs attention','Open Safety to review the incident.','/?view=safety&id='||NEW.id);
  END IF;
 ELSIF TG_TABLE_NAME='sos_intakes' THEN
  PERFORM admin_event_note('safety','safety.read','sos:'||NEW.id,'SOS alert','An emergency request needs immediate attention.','/?view=safety&id='||NEW.incident_id);
 ELSIF TG_TABLE_NAME='referral_admin_notifications' THEN
  PERFORM admin_event_note('finance','finance.read','referral:'||NEW.referral_id,'Referral reward awaiting approval','A referral reward is ready for review.','/?view=finance&filter=referral-rewards');
 ELSIF TG_TABLE_NAME='hero_referral_stages' THEN
  IF NEW.qualified_at IS NOT NULL AND NEW.credited_at IS NULL AND (TG_OP='INSERT' OR OLD.qualified_at IS NULL) THEN
   PERFORM admin_event_note('finance','finance.read','stage:'||NEW.id,'Hero reward awaiting approval','A Hero partner reached a reward milestone.','/?view=finance&filter=referral-rewards');
  END IF;
 ELSIF TG_TABLE_NAME='hero_venue_earnings' THEN
  IF NEW.status='pending' THEN
   PERFORM admin_event_note('finance','finance.read','earning:'||NEW.id,'Venue earnings awaiting review','New venue earnings need review.','/?view=finance&filter=referral-rewards:venues');
  END IF;
 ELSIF TG_TABLE_NAME='hero_stage_payouts' THEN
  IF NEW.status IN ('FAILED','EXPIRED','REVERSED','PENDING_AUTHORIZATION','OTP_EMAIL_DISPATCH_FAILED','uncertain') AND (TG_OP='INSERT' OR NEW.status IS DISTINCT FROM OLD.status) THEN
   PERFORM admin_event_note('finance','finance.read','payout:'||NEW.id||':'||NEW.status,'Hero payout needs attention','Open Finance to review the transfer status.','/?view=finance&filter=heroes-payments');
  END IF;
 ELSIF TG_TABLE_NAME='hero_venue_stage_history' THEN
  IF NEW.to_stage IN ('owner_joined','in_review') THEN
   PERFORM admin_event_note('venues','finance.read','venue:'||NEW.id,'Venue progress update','A Hero venue owner joined or the venue entered review.','/?view=finance&filter=referral-rewards:venues');
  END IF;
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER admin_document_note AFTER INSERT OR UPDATE OF status ON driver_documents_records FOR EACH ROW EXECUTE FUNCTION admin_event_notify();
CREATE TRIGGER admin_case_note AFTER INSERT ON support_cases FOR EACH ROW EXECUTE FUNCTION admin_event_notify();
CREATE TRIGGER admin_message_note AFTER INSERT ON support_case_messages FOR EACH ROW EXECUTE FUNCTION admin_event_notify();
CREATE TRIGGER admin_safety_note AFTER INSERT OR UPDATE OF status,severity ON safety_incidents FOR EACH ROW EXECUTE FUNCTION admin_event_notify();
CREATE TRIGGER admin_sos_note AFTER INSERT ON sos_intakes FOR EACH ROW EXECUTE FUNCTION admin_event_notify();
CREATE TRIGGER admin_referral_note AFTER INSERT ON referral_admin_notifications FOR EACH ROW EXECUTE FUNCTION admin_event_notify();
CREATE TRIGGER admin_stage_note AFTER INSERT OR UPDATE OF qualified_at ON hero_referral_stages FOR EACH ROW EXECUTE FUNCTION admin_event_notify();
CREATE TRIGGER admin_earning_note AFTER INSERT ON hero_venue_earnings FOR EACH ROW EXECUTE FUNCTION admin_event_notify();
CREATE TRIGGER admin_payout_note AFTER INSERT OR UPDATE OF status ON hero_stage_payouts FOR EACH ROW EXECUTE FUNCTION admin_event_notify();
CREATE TRIGGER admin_venue_note AFTER INSERT ON hero_venue_stage_history FOR EACH ROW EXECUTE FUNCTION admin_event_notify();

CREATE TRIGGER admin_signup_note AFTER INSERT ON driver_profiles FOR EACH ROW EXECUTE FUNCTION admin_event_notify();

CREATE INDEX hero_notifications_inbox ON hero_notifications(hero_id,id DESC);
CREATE INDEX admin_notifications_inbox ON admin_notifications(permission,id DESC);

-- Venue progress also remains in the inbox when its push category is disabled.
CREATE OR REPLACE FUNCTION hero_venue_stage_notify() RETURNS TRIGGER LANGUAGE plpgsql AS $$
DECLARE owner UUID; venue TEXT;
BEGIN
 IF NEW.from_stage IS NULL OR NEW.to_stage NOT IN ('owner_joined','live','needs_changes') THEN RETURN NEW; END IF;
 SELECT hero_id,venue_name INTO owner,venue FROM hero_venue_submissions WHERE id=NEW.submission_id;
 PERFORM hero_event_note(owner,'venue_update','venue:'||NEW.id,
  CASE NEW.to_stage WHEN 'owner_joined' THEN venue||': owner joined' WHEN 'live' THEN venue||' is live' ELSE venue||' needs changes' END,
  CASE NEW.to_stage WHEN 'owner_joined' THEN 'The owner claimed '||venue||'. Next, heyGo reviews it.'
   WHEN 'live' THEN venue||' is now taking orders on heyGo.' ELSE 'See what to fix so '||venue||' can go live.' END,'/?tab=venues');
 RETURN NEW;
END $$;

CREATE OR REPLACE FUNCTION hero_notification_fanout() RETURNS TRIGGER LANGUAGE plpgsql AS $$ BEGIN
 IF NOT hero_notification_allowed(NEW.hero_id,NEW.type) THEN RETURN NEW; END IF;
 INSERT INTO hero_notification_push_deliveries(notification_id,device_id)
 SELECT NEW.id,d.id FROM hero_devices d JOIN heroes_sessions s ON s.token_hash=d.session_hash
 WHERE d.hero_id=NEW.hero_id AND s.expires_at>now() ON CONFLICT DO NOTHING;
 RETURN NEW;
END $$;
