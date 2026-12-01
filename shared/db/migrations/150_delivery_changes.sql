CREATE TABLE delivery_changes (
 trip_id UUID NOT NULL REFERENCES delivery_jobs(trip_id),request_id UUID NOT NULL,actor_id UUID NOT NULL REFERENCES users(id),
 before_draft JSONB NOT NULL,after_draft JSONB NOT NULL,created_at TIMESTAMPTZ NOT NULL DEFAULT now(),PRIMARY KEY(trip_id,request_id)
);
CREATE TRIGGER delivery_changes_immutable BEFORE UPDATE OR DELETE ON delivery_changes FOR EACH ROW EXECUTE FUNCTION heroes_immutable_record();
CREATE TABLE delivery_offer_notifications (
 trip_id UUID NOT NULL REFERENCES delivery_jobs(trip_id),route_id UUID NOT NULL REFERENCES delivery_driver_routes(id),
 created_at TIMESTAMPTZ NOT NULL DEFAULT now(),PRIMARY KEY(trip_id,route_id)
);
