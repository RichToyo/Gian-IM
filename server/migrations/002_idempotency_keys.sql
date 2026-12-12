-- Gian-IM v0.1 Additive Server Migration: Persistent Idempotency Keys
-- Supports local-first outbox flush & safe retry on mutating POST endpoints
-- (e.g. POST /v1/bots, POST /v1/conversations, POST /v1/conversations/:id/members)
-- without altering any canonical PROTOCOL.md v0.1 domain tables.

CREATE TABLE idempotency_keys (
  device_id       VARCHAR(64)       NOT NULL,
  method          VARCHAR(16)       NOT NULL,
  path            VARCHAR(255)      NOT NULL,
  idempotency_key VARCHAR(128)      NOT NULL,
  request_hash    CHAR(64)          NOT NULL,
  status_code     SMALLINT UNSIGNED NOT NULL,
  response_body   MEDIUMTEXT        NOT NULL,
  created_at      DATETIME(3)       NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  expires_at      DATETIME(3)       NOT NULL,

  PRIMARY KEY (device_id, method, path, idempotency_key),
  KEY idx_idempotency_keys_expires (expires_at),

  CONSTRAINT fk_idempotency_keys_device
    FOREIGN KEY (device_id) REFERENCES trusted_devices (id)
    ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;
