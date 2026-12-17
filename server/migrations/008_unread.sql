-- Independent thread watermarks; conversation watermarks remain in read_cursors.
CREATE TABLE thread_read_cursors (
  conversation_id      VARCHAR(64) NOT NULL,
  root_id              VARCHAR(64) NOT NULL,
  member_id            VARCHAR(64) NOT NULL,
  last_read_message_id VARCHAR(64) NOT NULL,
  last_read_at         DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at           DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (conversation_id, root_id, member_id),
  KEY idx_thread_read_cursors_member (member_id, updated_at),
  CONSTRAINT fk_thread_read_cursors_conversation FOREIGN KEY (conversation_id) REFERENCES conversations (id) ON DELETE CASCADE,
  CONSTRAINT fk_thread_read_cursors_root FOREIGN KEY (root_id) REFERENCES messages (id) ON DELETE CASCADE,
  CONSTRAINT fk_thread_read_cursors_member FOREIGN KEY (member_id) REFERENCES members (id) ON DELETE CASCADE,
  CONSTRAINT fk_thread_read_cursors_message FOREIGN KEY (last_read_message_id) REFERENCES messages (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

CREATE INDEX idx_messages_unread ON messages (conversation_id, sender_member_id, created_at, id);
