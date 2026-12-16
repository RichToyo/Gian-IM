SET @add_discoverable = IF(
  NOT EXISTS (SELECT 1 FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = 'conversations' AND column_name = 'discoverable'),
  'ALTER TABLE conversations ADD COLUMN discoverable BOOLEAN NOT NULL DEFAULT FALSE AFTER dm_key',
  'SELECT 1'
);
PREPARE add_discoverable_stmt FROM @add_discoverable;
EXECUTE add_discoverable_stmt;
DEALLOCATE PREPARE add_discoverable_stmt;

SET @add_discoverable_index = IF(
  NOT EXISTS (SELECT 1 FROM information_schema.statistics WHERE table_schema = DATABASE() AND table_name = 'conversations' AND index_name = 'idx_conversations_discoverable'),
  'CREATE INDEX idx_conversations_discoverable ON conversations (discoverable, kind, name)',
  'SELECT 1'
);
PREPARE add_discoverable_index_stmt FROM @add_discoverable_index;
EXECUTE add_discoverable_index_stmt;
DEALLOCATE PREPARE add_discoverable_index_stmt;
