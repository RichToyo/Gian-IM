SET NAMES utf8mb4;
SET time_zone = '+00:00';

-- iOS APNs device push token registration for Gian iOS client.

CREATE TABLE IF NOT EXISTS device_push_tokens (
  device_id   VARCHAR(64)  NOT NULL,
  environment ENUM('sandbox', 'production') NOT NULL DEFAULT 'production',
  member_id   VARCHAR(64)  NOT NULL,
  platform    VARCHAR(32)  NOT NULL DEFAULT 'ios',
  token       VARCHAR(256) NOT NULL,
  bundle_id   VARCHAR(255) NOT NULL DEFAULT '',
  updated_at  DATETIME(3)  NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),

  PRIMARY KEY (device_id, environment),
  KEY idx_device_push_tokens_member (member_id, updated_at),
  KEY idx_device_push_tokens_token (token),

  CONSTRAINT fk_device_push_tokens_device
    FOREIGN KEY (device_id) REFERENCES trusted_devices (id)
    ON DELETE CASCADE,
  CONSTRAINT fk_device_push_tokens_member
    FOREIGN KEY (member_id) REFERENCES members (id)
    ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;
