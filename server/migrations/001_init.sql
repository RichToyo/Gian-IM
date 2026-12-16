-- Gian-IM v0.1 Production Schema (MySQL 8.0+)
-- Engine: InnoDB | Charset: utf8mb4 | Collation: utf8mb4_0900_ai_ci
-- Architecture: Single-company deployment ("One IM Server = One Company").
--               Zero tenant_id / org_id columns anywhere.
--               Unified employees table (`members`) for both humans and bots.

SET NAMES utf8mb4;
SET time_zone = '+00:00';

-- ---------------------------------------------------------------------------
-- 1. members (Unified employee directory: humans + bots)
-- ---------------------------------------------------------------------------
CREATE TABLE members (
  id              VARCHAR(64)  NOT NULL,
  kind            ENUM('human', 'bot') NOT NULL,
  handle          VARCHAR(64)  NOT NULL,
  display_name    VARCHAR(128) NOT NULL,
  avatar_url      VARCHAR(512) NULL,
  status          ENUM('active', 'offboarded') NOT NULL DEFAULT 'active',
  owner_member_id VARCHAR(64)  NULL COMMENT 'Required when kind=bot; NULL when kind=human',
  host_device_id  VARCHAR(64)  NULL COMMENT 'Required when kind=bot; NULL when kind=human',
  host_label      VARCHAR(128) NULL COMMENT 'Human-readable host badge for bots (e.g. Mac mini)',
  metadata        JSON         NULL COMMENT 'Optional structured profile metadata',
  created_at      DATETIME(3)  NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at      DATETIME(3)  NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  offboarded_at   DATETIME(3)  NULL,

  PRIMARY KEY (id),
  UNIQUE KEY uq_members_handle (handle),
  KEY idx_members_kind_status (kind, status),
  KEY idx_members_owner (owner_member_id),
  KEY idx_members_host_device (host_device_id, status),

  CONSTRAINT fk_members_owner
    FOREIGN KEY (owner_member_id) REFERENCES members (id)
    ON DELETE RESTRICT,

  CONSTRAINT chk_members_kind_ownership CHECK (
    (kind = 'human' AND owner_member_id IS NULL AND host_device_id IS NULL)
    OR
    (kind = 'bot' AND owner_member_id IS NOT NULL AND host_device_id IS NOT NULL)
  ),
  CONSTRAINT chk_members_status_offboarded_at CHECK (
    (status = 'active' AND offboarded_at IS NULL)
    OR
    (status = 'offboarded' AND offboarded_at IS NOT NULL)
  )
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

-- ---------------------------------------------------------------------------
-- 2. enrollment_codes (Server-admin issued one-time device enrollment codes)
-- ---------------------------------------------------------------------------
CREATE TABLE enrollment_codes (
  id                    VARCHAR(64)  NOT NULL,
  code_hash             CHAR(64)     NOT NULL COMMENT 'Lowercase SHA-256 hex of normalized code; plaintext is never persisted',
  mode                  ENUM('new_human', 'existing_human') NOT NULL,
  target_member_id      VARCHAR(64)  NULL COMMENT 'Required when mode=existing_human',
  new_handle            VARCHAR(64)  NULL COMMENT 'Required when mode=new_human',
  new_display_name      VARCHAR(128) NULL COMMENT 'Required when mode=new_human',
  issued_by             VARCHAR(128) NOT NULL COMMENT 'Server admin entry point audit label (cli or web-admin)',
  expires_at            DATETIME(3)  NOT NULL,
  consumed_at           DATETIME(3)  NULL,
  consumed_by_device_id VARCHAR(64)  NULL,
  revoked_at            DATETIME(3)  NULL,
  created_at            DATETIME(3)  NOT NULL DEFAULT CURRENT_TIMESTAMP(3),

  PRIMARY KEY (id),
  UNIQUE KEY uq_enrollment_codes_hash (code_hash),
  KEY idx_enrollment_codes_target (target_member_id),
  KEY idx_enrollment_codes_active (expires_at, consumed_at, revoked_at),

  CONSTRAINT fk_enrollment_codes_target_member
    FOREIGN KEY (target_member_id) REFERENCES members (id)
    ON DELETE RESTRICT,

  CONSTRAINT chk_enrollment_codes_mode CHECK (
    (mode = 'new_human' AND target_member_id IS NULL AND new_handle IS NOT NULL AND new_display_name IS NOT NULL)
    OR
    (mode = 'existing_human' AND target_member_id IS NOT NULL AND new_handle IS NULL AND new_display_name IS NULL)
  )
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

-- ---------------------------------------------------------------------------
-- 3. trusted_devices (Ed25519-authenticated client devices bound to a human)
-- ---------------------------------------------------------------------------
CREATE TABLE trusted_devices (
  id                   VARCHAR(64)  NOT NULL,
  member_id            VARCHAR(64)  NOT NULL COMMENT 'Bound human member ID',
  device_label         VARCHAR(128) NOT NULL,
  platform             ENUM('macos', 'linux', 'windows', 'ios', 'unknown') NOT NULL DEFAULT 'unknown',
  public_key           VARCHAR(64)  NOT NULL COMMENT '43-char unpadded base64url raw 32-byte Ed25519 public key',
  status               ENUM('active', 'revoked') NOT NULL DEFAULT 'active',
  enrolled_via_code_id VARCHAR(64)  NULL,
  last_seen_at         DATETIME(3)  NULL,
  created_at           DATETIME(3)  NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  revoked_at           DATETIME(3)  NULL,

  PRIMARY KEY (id),
  UNIQUE KEY uq_trusted_devices_public_key (public_key),
  KEY idx_trusted_devices_member_status (member_id, status),
  KEY idx_trusted_devices_code (enrolled_via_code_id),

  CONSTRAINT fk_trusted_devices_member
    FOREIGN KEY (member_id) REFERENCES members (id)
    ON DELETE RESTRICT,
  CONSTRAINT fk_trusted_devices_code
    FOREIGN KEY (enrolled_via_code_id) REFERENCES enrollment_codes (id)
    ON DELETE SET NULL,

  CONSTRAINT chk_trusted_devices_status_revoked_at CHECK (
    (status = 'active' AND revoked_at IS NULL)
    OR
    (status = 'revoked' AND revoked_at IS NOT NULL)
  )
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

-- Complete the mutual foreign-key references after trusted_devices exists.
ALTER TABLE members
  ADD CONSTRAINT fk_members_host_device
    FOREIGN KEY (host_device_id) REFERENCES trusted_devices (id)
    ON DELETE RESTRICT;

ALTER TABLE enrollment_codes
  ADD CONSTRAINT fk_enrollment_codes_consumed_device
    FOREIGN KEY (consumed_by_device_id) REFERENCES trusted_devices (id)
    ON DELETE SET NULL;

-- ---------------------------------------------------------------------------
-- 4. conversations (Channels and 1:1 DMs)
-- ---------------------------------------------------------------------------
CREATE TABLE conversations (
  id                   VARCHAR(64)  NOT NULL,
  kind                 ENUM('channel', 'dm') NOT NULL,
  name                 VARCHAR(128) NULL COMMENT 'Required for channel; NULL for dm',
  topic                VARCHAR(512) NULL,
  dm_key               VARCHAR(130) NULL COMMENT 'Canonical pair LEAST(a,b):GREATEST(a,b) for dm; NULL for channel',
  discoverable         BOOLEAN      NOT NULL DEFAULT FALSE,
  created_by_member_id VARCHAR(64)  NOT NULL,
  last_message_id      VARCHAR(64)  NULL,
  last_message_at      DATETIME(3)  NULL,
  created_at           DATETIME(3)  NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at           DATETIME(3)  NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  archived_at          DATETIME(3)  NULL,

  PRIMARY KEY (id),
  UNIQUE KEY uq_conversations_dm_key (dm_key),
  KEY idx_conversations_kind_activity (kind, last_message_at, id),
  KEY idx_conversations_discoverable (discoverable, kind, name),
  KEY idx_conversations_created_by (created_by_member_id),

  CONSTRAINT fk_conversations_created_by
    FOREIGN KEY (created_by_member_id) REFERENCES members (id)
    ON DELETE RESTRICT,

  CONSTRAINT chk_conversations_kind_fields CHECK (
    (kind = 'channel' AND name IS NOT NULL AND dm_key IS NULL)
    OR
    (kind = 'dm' AND name IS NULL AND dm_key IS NOT NULL)
  )
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

-- ---------------------------------------------------------------------------
-- 5. conversation_members (Unified member_id membership for channels & DMs)
-- ---------------------------------------------------------------------------
CREATE TABLE conversation_members (
  conversation_id    VARCHAR(64) NOT NULL,
  member_id          VARCHAR(64) NOT NULL,
  joined_at          DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  added_by_member_id VARCHAR(64) NOT NULL,

  PRIMARY KEY (conversation_id, member_id),
  KEY idx_conversation_members_member (member_id, conversation_id),

  CONSTRAINT fk_conversation_members_conversation
    FOREIGN KEY (conversation_id) REFERENCES conversations (id)
    ON DELETE CASCADE,
  CONSTRAINT fk_conversation_members_member
    FOREIGN KEY (member_id) REFERENCES members (id)
    ON DELETE RESTRICT,
  CONSTRAINT fk_conversation_members_added_by
    FOREIGN KEY (added_by_member_id) REFERENCES members (id)
    ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

-- ---------------------------------------------------------------------------
-- 6. messages (Top-level messages and 1-level thread replies via root_id)
-- ---------------------------------------------------------------------------
CREATE TABLE messages (
  id               VARCHAR(64)  NOT NULL,
  conversation_id  VARCHAR(64)  NOT NULL,
  sender_member_id VARCHAR(64)  NOT NULL COMMENT 'Human member or hosted bot (via as_bot_id)',
  sender_device_id VARCHAR(64)  NOT NULL COMMENT 'Authenticated trusted device that signed the request',
  client_msg_id    VARCHAR(64)  NOT NULL COMMENT 'Client-generated UUID/ULID for send idempotency',
  root_id          VARCHAR(64)  NULL COMMENT 'NULL for top-level messages; top-level parent message ID for thread replies',
  body             TEXT         NOT NULL,
  mentions         JSON         NOT NULL COMMENT 'JSON array of distinct mentioned member_id strings',
  reply_count      INT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Denormalized thread reply count on root messages',
  last_reply_at    DATETIME(3)  NULL COMMENT 'Timestamp of most recent thread reply on root messages',
  created_at       DATETIME(3)  NOT NULL DEFAULT CURRENT_TIMESTAMP(3),

  PRIMARY KEY (id),
  UNIQUE KEY uq_messages_idempotency (conversation_id, sender_member_id, client_msg_id),
  KEY idx_messages_conv_created (conversation_id, created_at, id),
  KEY idx_messages_thread (conversation_id, root_id, created_at, id),
  KEY idx_messages_sender (sender_member_id, created_at),

  CONSTRAINT fk_messages_conversation
    FOREIGN KEY (conversation_id) REFERENCES conversations (id)
    ON DELETE CASCADE,
  CONSTRAINT fk_messages_sender_member
    FOREIGN KEY (sender_member_id) REFERENCES members (id)
    ON DELETE RESTRICT,
  CONSTRAINT fk_messages_sender_device
    FOREIGN KEY (sender_device_id) REFERENCES trusted_devices (id)
    ON DELETE RESTRICT,
  CONSTRAINT fk_messages_root
    FOREIGN KEY (root_id) REFERENCES messages (id)
    ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

-- ---------------------------------------------------------------------------
-- 7. read_cursors (Per-member monotonic read watermarks)
-- ---------------------------------------------------------------------------
CREATE TABLE read_cursors (
  conversation_id      VARCHAR(64) NOT NULL,
  member_id            VARCHAR(64) NOT NULL,
  last_read_message_id VARCHAR(64) NULL,
  last_read_at         DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at           DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),

  PRIMARY KEY (conversation_id, member_id),
  KEY idx_read_cursors_member (member_id, updated_at),

  CONSTRAINT fk_read_cursors_conversation
    FOREIGN KEY (conversation_id) REFERENCES conversations (id)
    ON DELETE CASCADE,
  CONSTRAINT fk_read_cursors_member
    FOREIGN KEY (member_id) REFERENCES members (id)
    ON DELETE RESTRICT,
  CONSTRAINT fk_read_cursors_message
    FOREIGN KEY (last_read_message_id) REFERENCES messages (id)
    ON DELETE SET NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

-- ---------------------------------------------------------------------------
-- 8. events (Monotonic global seq event log for WebSocket & HTTP catch-up)
-- ---------------------------------------------------------------------------
CREATE TABLE events (
  seq                BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  event_id           VARCHAR(64)     NOT NULL,
  type               ENUM(
                       'message.created',
                       'conversation.created',
                       'conversation.updated',
                       'member.updated',
                       'read.updated'
                     ) NOT NULL,
  conversation_id    VARCHAR(64)     NULL COMMENT 'Populated for conversation-scoped events; NULL for member.updated',
  actor_member_id    VARCHAR(64)     NULL COMMENT 'Triggering member; NULL for server-admin initiated events',
  affected_member_id VARCHAR(64)     NULL COMMENT 'Populated on member_removed so the removed member still receives the event',
  payload            JSON            NOT NULL,
  occurred_at        DATETIME(3)     NOT NULL DEFAULT CURRENT_TIMESTAMP(3),

  PRIMARY KEY (seq),
  UNIQUE KEY uq_events_event_id (event_id),
  KEY idx_events_conv_seq (conversation_id, seq),
  KEY idx_events_affected_seq (affected_member_id, seq),
  KEY idx_events_type_seq (type, seq),
  KEY idx_events_occurred (occurred_at),

  CONSTRAINT fk_events_conversation
    FOREIGN KEY (conversation_id) REFERENCES conversations (id)
    ON DELETE CASCADE,
  CONSTRAINT fk_events_actor_member
    FOREIGN KEY (actor_member_id) REFERENCES members (id)
    ON DELETE RESTRICT,
  CONSTRAINT fk_events_affected_member
    FOREIGN KEY (affected_member_id) REFERENCES members (id)
    ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;
