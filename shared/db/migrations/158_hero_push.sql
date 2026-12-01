-- Heroes push notifications on the shared FCM worker (same queue design as drivers and riders).
-- The Heroes PWA registers a web push token per signed-in session; signing out removes it.

CREATE TABLE hero_devices (
 id UUID PRIMARY KEY,
 hero_id UUID NOT NULL REFERENCES heroes_accounts(id) ON DELETE CASCADE,
 -- The session that registered the token. Logout deletes the session and with it the device.
 session_hash TEXT NOT NULL REFERENCES heroes_sessions(token_hash) ON DELETE CASCADE,
 platform TEXT NOT NULL DEFAULT 'web' CHECK(platform='web'),
 push_token TEXT NOT NULL UNIQUE CHECK(length(push_token) BETWEEN 1 AND 4096),
 created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
 updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX hero_devices_owner ON hero_devices(hero_id);

CREATE TABLE hero_notifications (
 id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
 hero_id UUID NOT NULL REFERENCES heroes_accounts(id) ON DELETE CASCADE,
 type TEXT NOT NULL CHECK(type IN ('goal_reminder','venue_update')),
 -- One notification per real event (a venue stage change, a day's reminder).
 dedupe_key TEXT NOT NULL UNIQUE,
 title TEXT NOT NULL,
 message TEXT NOT NULL,
 link TEXT NOT NULL DEFAULT '/',
 created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX hero_notifications_owner ON hero_notifications(hero_id,created_at DESC);

CREATE TABLE hero_notification_push_deliveries (
 id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
 notification_id BIGINT NOT NULL REFERENCES hero_notifications(id) ON DELETE CASCADE,
 device_id UUID NOT NULL REFERENCES hero_devices(id) ON DELETE CASCADE,
 status TEXT NOT NULL DEFAULT 'pending' CHECK(status IN ('pending','processing','sent','dead')),
 attempts INTEGER NOT NULL DEFAULT 0,
 next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT now(),
 lease_until TIMESTAMPTZ,
 sent_at TIMESTAMPTZ,
 last_error TEXT NOT NULL DEFAULT '',
 created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
 UNIQUE(notification_id,device_id)
);
CREATE INDEX hero_notification_push_pending_idx ON hero_notification_push_deliveries(next_attempt_at,id)
 WHERE status IN ('pending','processing');

-- The Hero's reminder settings (Settings > Reminders). Both default on, matching the app.
CREATE FUNCTION hero_notification_allowed(hero UUID, kind TEXT) RETURNS BOOLEAN LANGUAGE sql STABLE AS $$
 SELECT EXISTS(SELECT 1 FROM heroes_accounts WHERE id=hero AND active) AND COALESCE((
  SELECT CASE kind WHEN 'goal_reminder' THEN COALESCE((reminders->>'streak')::boolean,TRUE)
                   WHEN 'venue_update' THEN COALESCE((reminders->>'venue')::boolean,TRUE) ELSE FALSE END
  FROM hero_game_prefs WHERE hero_id=hero), kind='venue_update')
$$;

-- Queue a push to each of the Hero's signed-in devices.
CREATE FUNCTION hero_notification_fanout() RETURNS TRIGGER LANGUAGE plpgsql AS $$ BEGIN
 INSERT INTO hero_notification_push_deliveries(notification_id,device_id)
  SELECT NEW.id,d.id FROM hero_devices d JOIN heroes_sessions s ON s.token_hash=d.session_hash
  WHERE d.hero_id=NEW.hero_id AND s.expires_at>now()
 ON CONFLICT DO NOTHING;
 RETURN NEW;
END $$;
CREATE TRIGGER hero_notification_fanout AFTER INSERT ON hero_notifications
 FOR EACH ROW EXECUTE FUNCTION hero_notification_fanout();

-- Venue updates: the owner claimed it, it went live, or review needs changes.
CREATE FUNCTION hero_venue_stage_notify() RETURNS TRIGGER LANGUAGE plpgsql AS $$
DECLARE hero UUID; venue TEXT;
BEGIN
 IF NEW.from_stage IS NULL OR NEW.to_stage NOT IN ('owner_joined','live','needs_changes') THEN RETURN NEW; END IF;
 SELECT hero_id,venue_name INTO hero,venue FROM hero_venue_submissions WHERE id=NEW.submission_id;
 IF hero IS NULL OR NOT hero_notification_allowed(hero,'venue_update') THEN RETURN NEW; END IF;
 INSERT INTO hero_notifications(hero_id,type,dedupe_key,title,message,link)
 VALUES(hero,'venue_update','venue:'||NEW.id,
  CASE NEW.to_stage WHEN 'owner_joined' THEN venue||': owner joined' WHEN 'live' THEN venue||' is live'
   ELSE venue||' needs changes' END,
  CASE NEW.to_stage WHEN 'owner_joined' THEN 'The owner claimed '||venue||'. Next, heyGo reviews it.'
   WHEN 'live' THEN venue||' is now taking orders on heyGo.'
   ELSE 'See what to fix so '||venue||' can go live.' END,
  '/?tab=venues')
 ON CONFLICT(dedupe_key) DO NOTHING;
 RETURN NEW;
END $$;
CREATE TRIGGER hero_venue_stage_notify AFTER INSERT ON hero_venue_stage_history
 FOR EACH ROW EXECUTE FUNCTION hero_venue_stage_notify();
