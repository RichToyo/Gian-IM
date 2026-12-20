SET NAMES utf8mb4;
SET time_zone = '+00:00';

-- Admin Console v1 schema additions: APNs push configuration, delivery telemetry,
-- and conversation admin metadata flags (shared across V1 and V2 conversations).

CREATE TABLE IF NOT EXISTS admin_apns_config (
  company_id  VARCHAR(64) NOT NULL,
  team_id     VARCHAR(32) NOT NULL,
  key_id      VARCHAR(32) NOT NULL,
  topic       VARCHAR(255) NOT NULL,
  environment ENUM('sandbox', 'production') NOT NULL DEFAULT 'sandbox',
  p8_key_enc  VARBINARY(8192) NULL,
  updated_at  DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (company_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

CREATE TABLE IF NOT EXISTS admin_apns_deliveries (
  id         VARCHAR(64) NOT NULL,
  company_id VARCHAR(64) NOT NULL,
  device_id  VARCHAR(64) NULL,
  status     ENUM('sent', 'failed') NOT NULL,
  detail     VARCHAR(512) NULL,
  created_at DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  KEY idx_admin_apns_deliveries_company_created (company_id, created_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

CREATE TABLE IF NOT EXISTS admin_conversation_flags (
  company_id      VARCHAR(64) NOT NULL,
  conversation_id VARCHAR(255) NOT NULL,
  is_test         BOOLEAN NOT NULL DEFAULT FALSE,
  updated_at      DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (company_id, conversation_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;
