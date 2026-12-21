ALTER TABLE driver_devices ADD COLUMN IF NOT EXISTS notification_channel_id TEXT NOT NULL DEFAULT 'heygo_driver_alerts_v1';
ALTER TABLE driver_devices ADD CONSTRAINT driver_devices_notification_channel_check
CHECK (notification_channel_id IN ('heygo_driver_alerts_v1','heygo_driver_vibrate_v1','heygo_driver_silent_v1'));
