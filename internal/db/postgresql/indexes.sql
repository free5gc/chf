CREATE INDEX IF NOT EXISTS chf_ue_rating_exact ON policy_ues_charging_data ((doc->>'ueId'), (doc->'ratingGroup'));
