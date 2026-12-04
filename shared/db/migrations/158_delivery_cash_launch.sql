-- New delivery quotes use cash-only policies. Preserve historical versions so
-- existing prepaid jobs can still reconcile and refund against their contract.
INSERT INTO delivery_rate_policies(
 market_code,service,size,enabled,base_kobo,per_km_kobo,max_weight_grams,
 max_distance_meters,minimum_advance_hours,commission_bps,return_earning_bps,
 payment_methods,created_by,reason)
SELECT market_code,service,size,enabled,base_kobo,per_km_kobo,max_weight_grams,
 max_distance_meters,minimum_advance_hours,commission_bps,return_earning_bps,
 ARRAY['cash_on_delivery']::text[],created_by,'Cash-only logistics launch; customer pays rider directly'
FROM (
 SELECT DISTINCT ON(market_code,service,size) * FROM delivery_rate_policies
 ORDER BY market_code,service,size,version DESC
) current_policy
WHERE payment_methods<>ARRAY['cash_on_delivery']::text[];
