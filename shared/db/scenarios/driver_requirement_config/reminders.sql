
CREATE OR REPLACE FUNCTION pick() RETURNS text LANGUAGE sql AS $q$
 SELECT string_agg(x.id||'/'||x.type||'/'||x.stage, ',') FROM (
SELECT u.id::TEXT, c.type, c.required_since, c.required_since + make_interval(days => c.grace_days) AS deadline, s.stage
FROM driver_requirement_config c
JOIN users u ON u.created_at < c.required_since AND u.active AND u.roles @> ARRAY['driver']
CROSS JOIN LATERAL (SELECT CASE
  WHEN NOW() >= c.required_since + make_interval(days => c.grace_days) - INTERVAL '1 day' THEN '1_day'
  WHEN NOW() >= c.required_since + make_interval(days => c.grace_days) - INTERVAL '7 days' THEN '7_days'
  ELSE 'announce' END AS stage) s
WHERE c.mode='required' AND c.required_since IS NOT NULL
  AND NOW() < c.required_since + make_interval(days => c.grace_days)
  AND NOT CASE WHEN c.type='vehicle_inspection'
    THEN EXISTS(SELECT 1 FROM driver_inspections_records i JOIN driver_vehicle_records v ON v.id=i.vehicle_id WHERE v.driver_id=u.id AND i.status='completed')
    ELSE COALESCE((SELECT d.status='approved' AND (d.expires_at IS NULL OR d.expires_at>NOW()) FROM driver_documents_records d WHERE d.driver_id=u.id AND d.type=c.type ORDER BY d.submitted_at DESC,d.id DESC LIMIT 1),FALSE) END
  AND NOT EXISTS(SELECT 1 FROM driver_requirement_reminders r WHERE r.driver_id=u.id AND r.type=c.type AND r.required_since=c.required_since AND r.stage=s.stage)
ORDER BY c.required_since,u.id LIMIT 1) AS x(id,type,since,deadline,stage)
$q$;
DO $$
DECLARE oldd uuid[]; newd uuid[]; got text; oldid text;
BEGIN
 TRUNCATE users CASCADE; DELETE FROM driver_requirement_config; INSERT INTO driver_requirement_config(type,mode) VALUES ('hackney_permit','off'),('vehicle_license','required');
 oldd := mk_driver(now()-interval '60 days', ARRAY['vehicle_license']);
 oldid := oldd[1]::text;
 UPDATE driver_requirement_config SET mode='required', required_since=now()-interval '1 hour', grace_days=14 WHERE type='hackney_permit';
 newd := mk_driver(now()+interval '1 second', ARRAY['vehicle_license']);
 got := pick(); IF got <> oldid||'/hackney_permit/announce' THEN RAISE EXCEPTION 'announce: %', got; END IF; RAISE NOTICE 'ok   announce goes to the existing driver only';
 INSERT INTO driver_requirement_reminders(driver_id,type,required_since,stage) SELECT oldd[1],'hackney_permit',required_since,'announce' FROM driver_requirement_config WHERE type='hackney_permit';
 got := pick(); IF got IS NOT NULL THEN RAISE EXCEPTION 'repeat: %', got; END IF; RAISE NOTICE 'ok   no repeat of the same stage';
 UPDATE driver_requirement_config SET required_since=now()-interval '8 days' WHERE type='hackney_permit';
 INSERT INTO driver_requirement_reminders(driver_id,type,required_since,stage) SELECT oldd[1],'hackney_permit',required_since,'announce' FROM driver_requirement_config WHERE type='hackney_permit';
 got := pick(); IF got <> oldid||'/hackney_permit/7_days' THEN RAISE EXCEPTION '7 days: %', got; END IF; RAISE NOTICE 'ok   7 days before the deadline';
 UPDATE driver_requirement_config SET required_since=now()-interval '13 days 12 hours' WHERE type='hackney_permit';
 got := pick(); IF got <> oldid||'/hackney_permit/1_day' THEN RAISE EXCEPTION '1 day: %', got; END IF; RAISE NOTICE 'ok   1 day before the deadline';
 UPDATE driver_requirement_config SET required_since=now()-interval '15 days' WHERE type='hackney_permit';
 got := pick(); IF got IS NOT NULL THEN RAISE EXCEPTION 'after grace: %', got; END IF; RAISE NOTICE 'ok   silent once the grace window is over';
 UPDATE driver_requirement_config SET required_since=now()-interval '1 hour' WHERE type='hackney_permit';
 INSERT INTO driver_documents_records(driver_id,vehicle_id,type,status) VALUES(oldd[1],oldd[2],'hackney_permit','approved');
 DELETE FROM driver_requirement_reminders;
 got := pick(); IF got IS NOT NULL THEN RAISE EXCEPTION 'has it: %', got; END IF; RAISE NOTICE 'ok   silent for a driver who already has it approved';
 UPDATE driver_requirement_config SET mode='optional' WHERE type='hackney_permit';
 DELETE FROM driver_documents_records WHERE type='hackney_permit';
 got := pick(); IF got IS NOT NULL THEN RAISE EXCEPTION 'optional: %', got; END IF; RAISE NOTICE 'ok   silent when no longer required';
END $$;
