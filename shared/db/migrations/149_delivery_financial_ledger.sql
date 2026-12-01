ALTER TABLE driver_operating_entries DROP CONSTRAINT driver_operating_entries_kind_check;
ALTER TABLE driver_operating_entries DROP CONSTRAINT driver_operating_entries_check;
ALTER TABLE driver_operating_entries ADD CHECK(kind IN('topup','statutory_charge','reversal','no_show_transfer','rider_credit_payment','referral_reward','trip_collection','delivery_collection','delivery_commission'));
ALTER TABLE driver_operating_entries ADD CHECK((kind IN('topup','referral_reward','rider_credit_payment','trip_collection','delivery_collection') AND delta_kobo>0) OR (kind IN('statutory_charge','delivery_commission') AND delta_kobo<0) OR kind IN('reversal','no_show_transfer'));
ALTER TABLE delivery_payments ADD CONSTRAINT delivery_payment_configuration FOREIGN KEY(monnify_config_version) REFERENCES admin_monnify_settings(version);
