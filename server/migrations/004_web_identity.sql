-- Remote Web identity: multiple named companies on one server.
CREATE TABLE web_companies (
  id                  VARCHAR(64) NOT NULL,
  name                VARCHAR(128) NOT NULL,
  normalized_name     VARCHAR(128) NOT NULL,
  logo_url            VARCHAR(512) NULL,
  allow_registration  BOOLEAN NOT NULL DEFAULT TRUE,
  created_at          DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at          DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uq_web_companies_name (normalized_name)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

CREATE TABLE web_identities (
  id                  VARCHAR(64) NOT NULL,
  company_id          VARCHAR(64) NOT NULL,
  member_id           VARCHAR(64) NULL,
  role                ENUM('owner','member') NOT NULL,
  identifier          VARCHAR(320) NULL,
  normalized_identifier VARCHAR(320) NULL,
  email               VARCHAR(320) NULL,
  display_name        VARCHAR(128) NOT NULL,
  handle              VARCHAR(64) NOT NULL,
  password_hash       VARCHAR(255) NOT NULL,
  totp_secret         VARCHAR(64) NULL,
  totp_pending_secret VARCHAR(64) NULL,
  totp_last_step      BIGINT NULL,
  must_rebind_totp    BOOLEAN NOT NULL DEFAULT FALSE,
  created_at          DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at          DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uq_web_identity_member (member_id),
  UNIQUE KEY uq_web_identity_identifier (company_id, normalized_identifier),
  KEY idx_web_identities_company_role (company_id, role),
  CONSTRAINT fk_web_identity_company FOREIGN KEY (company_id) REFERENCES web_companies(id) ON DELETE CASCADE,
  CONSTRAINT fk_web_identity_member FOREIGN KEY (member_id) REFERENCES members(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

CREATE TABLE web_bootstrap_tokens (
  id          VARCHAR(64) NOT NULL,
  token_hash  CHAR(64) NOT NULL,
  expires_at  DATETIME(3) NOT NULL,
  consumed_at DATETIME(3) NULL,
  created_at  DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uq_web_bootstrap_hash (token_hash),
  KEY idx_web_bootstrap_expiry (expires_at, consumed_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

CREATE TABLE web_invites (
  id           VARCHAR(64) NOT NULL,
  company_id   VARCHAR(64) NOT NULL,
  code_hash    CHAR(64) NOT NULL,
  code_suffix  VARCHAR(8) NOT NULL,
  purpose      ENUM('web_registration') NOT NULL DEFAULT 'web_registration',
  issued_by    VARCHAR(64) NOT NULL,
  target_name  VARCHAR(128) NULL,
  target_handle VARCHAR(64) NULL,
  target_member_id VARCHAR(64) NULL,
  expires_at   DATETIME(3) NOT NULL,
  consumed_at  DATETIME(3) NULL,
  revoked_at   DATETIME(3) NULL,
  created_at   DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uq_web_invite_hash (code_hash),
  KEY idx_web_invites_company (company_id, expires_at, consumed_at, revoked_at),
  CONSTRAINT fk_web_invite_company FOREIGN KEY (company_id) REFERENCES web_companies(id) ON DELETE CASCADE,
  CONSTRAINT fk_web_invite_issuer FOREIGN KEY (issued_by) REFERENCES web_identities(id) ON DELETE RESTRICT,
  CONSTRAINT fk_web_invite_target FOREIGN KEY (target_member_id) REFERENCES members(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

CREATE TABLE web_setups (
  id           VARCHAR(64) NOT NULL,
  kind         ENUM('bootstrap','registration') NOT NULL,
  company_id   VARCHAR(64) NULL,
  invite_id    VARCHAR(64) NULL,
  identity_id  VARCHAR(64) NULL,
  secret       VARCHAR(64) NULL,
  payload      JSON NULL,
  expires_at   DATETIME(3) NOT NULL,
  completed_at DATETIME(3) NULL,
  created_at   DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  KEY idx_web_setups_expiry (expires_at, completed_at),
  CONSTRAINT fk_web_setup_company FOREIGN KEY (company_id) REFERENCES web_companies(id) ON DELETE CASCADE,
  CONSTRAINT fk_web_setup_invite FOREIGN KEY (invite_id) REFERENCES web_invites(id) ON DELETE CASCADE,
  CONSTRAINT fk_web_setup_identity FOREIGN KEY (identity_id) REFERENCES web_identities(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

CREATE TABLE web_recovery_codes (
  identity_id VARCHAR(64) NOT NULL,
  code_hash   CHAR(64) NOT NULL,
  consumed_at DATETIME(3) NULL,
  created_at  DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  PRIMARY KEY (identity_id, code_hash),
  KEY idx_web_recovery_active (identity_id, consumed_at),
  CONSTRAINT fk_web_recovery_identity FOREIGN KEY (identity_id) REFERENCES web_identities(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

-- Server-authored security notices use the normal message stream, never client input.
ALTER TABLE messages DROP FOREIGN KEY fk_messages_sender_device;
ALTER TABLE messages MODIFY sender_device_id VARCHAR(64) NULL;
ALTER TABLE messages
  ADD COLUMN kind VARCHAR(32) NOT NULL DEFAULT 'text' AFTER client_msg_id,
  ADD COLUMN data JSON NULL AFTER body,
  ADD CONSTRAINT fk_messages_sender_device_web FOREIGN KEY (sender_device_id) REFERENCES trusted_devices(id) ON DELETE RESTRICT;
