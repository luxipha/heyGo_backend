-- Recipient feedback is separate from the sender's trip rating.
CREATE TABLE delivery_recipient_ratings (
 trip_id UUID NOT NULL REFERENCES delivery_jobs(trip_id),
 recipient_id UUID NOT NULL REFERENCES users(id),
 rating INT NOT NULL CHECK(rating BETWEEN 1 AND 5),
 created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
 PRIMARY KEY(trip_id,recipient_id)
);
