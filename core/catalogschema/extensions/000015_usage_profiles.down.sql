DROP TRIGGER usage_profile_clear;
DROP TRIGGER usage_profile_retry;
DROP TRIGGER usage_profile_remove;
DROP TRIGGER usage_profile_add;
DROP TRIGGER usage_profile_subtract;
DROP TABLE turn_usage_profiles;
DROP TABLE turn_usage_profile_buckets;
ALTER TABLE turn_usage DROP COLUMN profile_name;
