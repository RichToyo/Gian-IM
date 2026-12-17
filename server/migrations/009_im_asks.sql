CREATE TABLE im_asks (
  id                VARCHAR(64)  NOT NULL,
  company_id        VARCHAR(64)  NOT NULL,
  conversation_id   VARCHAR(64)  NOT NULL,
  message_id        VARCHAR(64)  NOT NULL,
  bot_member_id     VARCHAR(64)  NOT NULL,
  host_device_id    VARCHAR(64)  NOT NULL,
  target_member_id  VARCHAR(64)  NOT NULL,
  question          TEXT         NOT NULL,
  description       TEXT         NULL,
  options_json      JSON         NOT NULL,
  allow_text        BOOLEAN      NOT NULL DEFAULT FALSE,
  required_text     BOOLEAN      NOT NULL DEFAULT FALSE,
  status            ENUM('pending', 'awaiting_device', 'answered', 'expired', 'cancelled') NOT NULL DEFAULT 'pending',
  answer_id         VARCHAR(128) NULL,
  answer_option     VARCHAR(128) NULL,
  answer_text       TEXT         NULL,
  answered_by       VARCHAR(64)  NULL,
  answered_at       DATETIME(3)  NULL,
  expires_at        DATETIME(3)  NOT NULL,
  created_at        DATETIME(3)  NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at        DATETIME(3)  NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  acked_at          DATETIME(3)  NULL,
  source_host_label VARCHAR(128) NULL,

  PRIMARY KEY (company_id, id),
  UNIQUE KEY uq_im_asks_message (message_id),
  KEY idx_im_asks_pending (company_id, host_device_id, status, created_at),
  KEY idx_im_asks_target (company_id, target_member_id, status, expires_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

ALTER TABLE messages
  ADD COLUMN kind VARCHAR(32) NOT NULL DEFAULT 'text' AFTER sender_device_id;

ALTER TABLE events
  MODIFY COLUMN type ENUM(
    'message.created',
    'conversation.created',
    'conversation.updated',
    'member.updated',
    'read.updated',
    'ask.updated',
    'ask.answered',
    'ask.acked',
    'ask.expired',
    'ask.cancelled'
  ) NOT NULL;
