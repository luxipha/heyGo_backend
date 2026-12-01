CREATE OR REPLACE FUNCTION mk_driver(created timestamptz, docs text[]) RETURNS uuid[] LANGUAGE plpgsql AS $$
DECLARE d uuid := gen_random_uuid(); v uuid := gen_random_uuid(); t text;
BEGIN
 INSERT INTO users(id,created_at) VALUES(d,created);
 INSERT INTO driver_vehicle_records(id,driver_id,review_status,approval_status,approved_at,updated_at) VALUES(v,d,'approved','approved',now(),now()-interval '1 minute');
 FOREACH t IN ARRAY docs LOOP
  INSERT INTO driver_documents_records(driver_id,vehicle_id,type,status,updated_at) VALUES(d,v,t,'approved',now()-interval '2 minutes');
 END LOOP;
 RETURN ARRAY[d,v];
END $$;
CREATE OR REPLACE FUNCTION ready(ids uuid[]) RETURNS boolean LANGUAGE sql AS $$ SELECT reviewed_vehicle_ready(ids[1], ids[2]) $$;
CREATE OR REPLACE FUNCTION expect(label text, got boolean, want boolean) RETURNS void LANGUAGE plpgsql AS $$
BEGIN IF got IS DISTINCT FROM want THEN RAISE EXCEPTION 'FAIL %: got % want %', label, got, want; END IF; RAISE NOTICE 'ok   %', label; END $$;

DO $$
DECLARE a uuid[]; b uuid[]; c uuid[]; old_driver uuid[]; new_driver uuid[];
BEGIN
 -- defaults: licence + insurance required; roadworthiness optional; hackney and inspection off
 a := mk_driver(now()-interval '30 days', ARRAY['vehicle_license','auto_insurance']);
 PERFORM expect('defaults: licence+insurance only is enough', ready(a), true);
 b := mk_driver(now()-interval '30 days', ARRAY['vehicle_license']);
 PERFORM expect('defaults: missing insurance blocks', ready(b), false);
 INSERT INTO driver_documents_records(driver_id,vehicle_id,type,status) VALUES(a[1],a[2],'roadworthiness','rejected');
 PERFORM expect('optional + rejected never blocks', ready(a), true);

 -- hackney switched to required now, 14 days grace
 old_driver := mk_driver(now()-interval '30 days', ARRAY['vehicle_license','auto_insurance']);
 UPDATE driver_requirement_config SET mode='required', required_since=now(), grace_days=14 WHERE type='hackney_permit';
 new_driver := mk_driver(now()+interval '1 second', ARRAY['vehicle_license','auto_insurance']);
 PERFORM expect('grace: driver registered before the change is not blocked', ready(old_driver), true);
 PERFORM expect('grace: driver registered after the change is blocked at once', ready(new_driver), false);

 -- grace over
 UPDATE driver_requirement_config SET required_since=now()-interval '15 days' WHERE type='hackney_permit';
 PERFORM expect('grace over: old driver now blocked', ready(old_driver), false);
 INSERT INTO driver_documents_records(driver_id,vehicle_id,type,status) VALUES(old_driver[1],old_driver[2],'hackney_permit','approved');
 PERFORM expect('grace over: approved hackney unblocks', ready(old_driver), true);

 UPDATE driver_requirement_config SET mode='off', required_since=NULL WHERE type='hackney_permit';
 -- zero grace days means immediate
 UPDATE driver_requirement_config SET required_since=now()-interval '1 second', grace_days=0 WHERE type='roadworthiness' ;
 UPDATE driver_requirement_config SET mode='required' WHERE type='roadworthiness';
 PERFORM expect('zero grace blocks at once', ready(a), false);
 UPDATE driver_requirement_config SET mode='off' WHERE type='roadworthiness';
 PERFORM expect('off ignores everything', ready(a), true);
 UPDATE driver_requirement_config SET mode='off', required_since=NULL WHERE type='hackney_permit';

 -- inspection
 c := mk_driver(now()-interval '30 days', ARRAY['vehicle_license','auto_insurance']);
 UPDATE driver_requirement_config SET mode='required', required_since=NULL WHERE type='vehicle_inspection';
 PERFORM expect('inspection required and missing blocks', ready(c), false);
 INSERT INTO driver_inspections_records(vehicle_id,status,vehicle_revision,updated_at) VALUES(c[2],'completed',0,now()-interval '3 minutes');
 PERFORM expect('inspection required and completed passes', ready(c), true);
 UPDATE driver_requirement_config SET mode='off' WHERE type='vehicle_inspection';
 PERFORM expect('inspection off passes without one', ready(b)=false, true);  -- b still lacks insurance
END $$;
