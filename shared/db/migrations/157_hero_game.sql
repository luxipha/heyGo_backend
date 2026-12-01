-- Heroes Game layer, slice 1: XP ledger, venue stage history, daily goal and days won.
-- XP is never money and never promotes a rank (decided 1 Dec 2026). Points per event
-- are Admin settings and start at 0, so nothing is invented before Admin sets them.

-- Every venue stage change, kept permanently (source for go-live and, later, approval rate).
CREATE TABLE hero_venue_stage_history (
 id BIGSERIAL PRIMARY KEY,
 submission_id UUID NOT NULL REFERENCES hero_venue_submissions(id),
 from_stage TEXT,
 to_stage TEXT NOT NULL,
 changed_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX hero_venue_stage_history_submission ON hero_venue_stage_history(submission_id,changed_at);
CREATE TRIGGER hero_venue_stage_history_immutable BEFORE UPDATE OR DELETE ON hero_venue_stage_history
 FOR EACH ROW EXECUTE FUNCTION heroes_immutable_record();
CREATE FUNCTION hero_venue_stage_record() RETURNS TRIGGER LANGUAGE plpgsql AS $$ BEGIN
 IF TG_OP='INSERT' OR NEW.stage IS DISTINCT FROM OLD.stage THEN
  INSERT INTO hero_venue_stage_history(submission_id,from_stage,to_stage)
  VALUES(NEW.id,CASE WHEN TG_OP='UPDATE' THEN OLD.stage END,NEW.stage);
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER hero_venue_stage_record AFTER INSERT OR UPDATE OF stage ON hero_venue_submissions
 FOR EACH ROW EXECUTE FUNCTION hero_venue_stage_record();
-- Existing venues: one starting row with their current stage.
INSERT INTO hero_venue_stage_history(submission_id,from_stage,to_stage,changed_at)
 SELECT id,NULL,stage,updated_at FROM hero_venue_submissions;

-- Points per event (Admin setting). Missing keys mean 0. Ships with starting values
-- (heroes/doc/xp-mechanics.md) so the Game works before Admin tunes them.
ALTER TABLE heroes_settings ADD COLUMN xp_values JSONB NOT NULL
 DEFAULT '{"venue_listed":10,"owner_claimed":20,"venue_live":100,"venue_orders":150,"driver_signed_up":20,"driver_first_online":50}'
 CHECK(jsonb_typeof(xp_values)='object');
-- Daily goals from the design (Easy, Steady, Hustle).
ALTER TABLE heroes_settings ADD COLUMN goal_xp JSONB NOT NULL DEFAULT '{"Easy":20,"Steady":50,"Hustle":100}'
 CHECK(jsonb_typeof(goal_xp)='object');

-- Append-only XP ledger. One row per (event, source) so retries never double-count.
-- Points are captured at award time; a 0-point row records that the event happened
-- before Admin set a value, so later setting changes never back-pay old events.
CREATE TABLE hero_xp_ledger (
 id BIGSERIAL PRIMARY KEY,
 hero_id UUID NOT NULL REFERENCES heroes_accounts(id),
 event TEXT NOT NULL CHECK(event IN ('venue_listed','owner_claimed','venue_live','venue_orders','driver_signed_up','driver_first_online')),
 source_id TEXT NOT NULL,
 label TEXT NOT NULL DEFAULT '',
 points INT NOT NULL CHECK(points BETWEEN -10000 AND 10000),
 occurred_at TIMESTAMPTZ NOT NULL,
 created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
 UNIQUE(event,source_id)
);
CREATE INDEX hero_xp_ledger_hero ON hero_xp_ledger(hero_id,occurred_at DESC);
CREATE TRIGGER hero_xp_ledger_immutable BEFORE UPDATE OR DELETE ON hero_xp_ledger
 FOR EACH ROW EXECUTE FUNCTION heroes_immutable_record();

-- Game preferences, previously kept on the device only.
CREATE TABLE hero_game_prefs (
 hero_id UUID PRIMARY KEY REFERENCES heroes_accounts(id),
 onboarded BOOLEAN NOT NULL DEFAULT FALSE,
 area TEXT NOT NULL DEFAULT '' CHECK(length(area)<=60),
 goal TEXT NOT NULL DEFAULT 'Steady' CHECK(goal IN ('Easy','Steady','Hustle')),
 -- A goal change starts the next Lagos day, so today's win is judged on the goal the day began with.
 previous_goal TEXT CHECK(previous_goal IN ('Easy','Steady','Hustle')),
 goal_from DATE,
 reminders JSONB NOT NULL DEFAULT '{"streak":true,"venue":true,"league":true,"tips":false}' CHECK(jsonb_typeof(reminders)='object'),
 reminder_time TEXT NOT NULL DEFAULT '6 pm' CHECK(reminder_time IN ('12 pm','4 pm','6 pm')),
 show_on_league BOOLEAN NOT NULL DEFAULT TRUE,
 updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- A day (Africa/Lagos) on which the Hero reached their goal. Recorded once, never undone.
CREATE TABLE hero_days_won (
 hero_id UUID NOT NULL REFERENCES heroes_accounts(id),
 day DATE NOT NULL,
 goal TEXT NOT NULL,
 goal_xp INT NOT NULL,
 xp INT NOT NULL,
 won_at TIMESTAMPTZ NOT NULL DEFAULT now(),
 PRIMARY KEY(hero_id,day)
);
CREATE TRIGGER hero_days_won_immutable BEFORE UPDATE OR DELETE ON hero_days_won
 FOR EACH ROW EXECUTE FUNCTION heroes_immutable_record();

-- Record new XP events for one Hero from verified sources, then mark today won if the
-- goal is met. Idempotent: safe to call on every read and from maintenance.
CREATE FUNCTION sync_hero_xp(hero UUID) RETURNS VOID LANGUAGE plpgsql AS $$
DECLARE v JSONB; g JSONB; goal_name TEXT; today DATE := (now() AT TIME ZONE 'Africa/Lagos')::date; total INT;
BEGIN
 SELECT xp_values,goal_xp INTO v,g FROM heroes_settings WHERE id=1;
 v := COALESCE(v,'{}'); g := COALESCE(g,'{}');
 INSERT INTO hero_xp_ledger(hero_id,event,source_id,label,points,occurred_at)
  SELECT hero,'venue_listed',s.id::text,'Listed · '||s.venue_name,COALESCE((v->>'venue_listed')::int,0),s.created_at
  FROM hero_venue_submissions s WHERE s.hero_id=hero
  UNION ALL
  SELECT hero,'owner_claimed',s.id::text,'Owner claimed · '||s.venue_name,COALESCE((v->>'owner_claimed')::int,0),s.claimed_at
  FROM hero_venue_submissions s WHERE s.hero_id=hero AND s.claimed_at IS NOT NULL
  UNION ALL
  SELECT hero,'venue_live',s.id::text,'Went live · '||s.venue_name,COALESCE((v->>'venue_live')::int,0),s.live_at
  FROM hero_venue_submissions s WHERE s.hero_id=hero AND s.live_at IS NOT NULL
  UNION ALL
  -- A venue's 10th delivered order (the decided point at which a venue counts).
  SELECT hero,'venue_orders',s.id::text,'10 orders · '||s.venue_name,COALESCE((v->>'venue_orders')::int,0),o.at
  FROM hero_venue_submissions s CROSS JOIN LATERAL (
   SELECT COALESCE(e.delivered_at,e.created_at) AS at FROM hero_venue_earnings e
   WHERE e.venue_ref=s.partner_submission_id AND e.kind='order_share' AND e.status<>'rejected'
   ORDER BY COALESCE(e.delivered_at,e.created_at),e.id OFFSET 9 LIMIT 1) o
  WHERE s.hero_id=hero
  UNION ALL
  SELECT hero,'driver_signed_up',r.id::text,'Driver signed up',COALESCE((v->>'driver_signed_up')::int,0),r.onboarded_at
  FROM heroes_all_referrals r WHERE r.hero_id=hero AND r.onboarded_at IS NOT NULL
  UNION ALL
  SELECT hero,'driver_first_online',r.id::text,'Driver went online',COALESCE((v->>'driver_first_online')::int,0),o.first_online_at
  FROM heroes_all_referrals r JOIN driver_first_online o ON o.driver_id=r.driver_id
  WHERE r.hero_id=hero AND o.first_online_at>=r.claimed_at
 ON CONFLICT(event,source_id) DO NOTHING;

 SELECT CASE WHEN p.goal_from>today AND p.previous_goal IS NOT NULL THEN p.previous_goal ELSE p.goal END
  INTO goal_name FROM hero_game_prefs p WHERE p.hero_id=hero;
 goal_name := COALESCE(goal_name,'Steady');
 SELECT COALESCE(sum(points),0) INTO total FROM hero_xp_ledger
  WHERE hero_id=hero AND (occurred_at AT TIME ZONE 'Africa/Lagos')::date=today;
 IF COALESCE((g->>goal_name)::int,0)>0 AND total>=(g->>goal_name)::int THEN
  INSERT INTO hero_days_won(hero_id,day,goal,goal_xp,xp) VALUES(hero,today,goal_name,(g->>goal_name)::int,total)
  ON CONFLICT DO NOTHING;
 END IF;
END $$;
