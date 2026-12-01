-- Package-only declarations also restrict future passenger reservations.
ALTER FUNCTION scheduled_offer_eligible(UUID,UUID) RENAME TO scheduled_passenger_category_eligible;
CREATE FUNCTION scheduled_offer_eligible(owner UUID,booking UUID) RETURNS BOOLEAN LANGUAGE SQL STABLE AS $$
 SELECT driver_passenger_eligible(owner) AND scheduled_passenger_category_eligible(owner,booking)
$$;
