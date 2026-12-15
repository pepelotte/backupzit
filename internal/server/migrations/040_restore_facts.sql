-- Facts an agent reports about its machine (model, firmware, network; JSON,
-- for management tools), and the layout of an image restore that writes the
-- partitions in another order or size than the backup.
ALTER TABLE agents ADD COLUMN facts JSONB;
ALTER TABLE runs ADD COLUMN image_layout JSONB;
