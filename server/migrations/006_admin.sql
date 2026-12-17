SET NAMES utf8mb4;
SET time_zone = '+00:00';

CREATE TABLE company_member_roles (
  company_id VARCHAR(64) NOT NULL,
  member_id  VARCHAR(64) NOT NULL,
  role       ENUM('Owner', 'Member') NOT NULL DEFAULT 'Member',
  created_at DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (company_id, member_id),
  KEY idx_company_member_roles_owner (company_id, role, member_id),
  CONSTRAINT fk_company_member_roles_member FOREIGN KEY (member_id) REFERENCES members (id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

CREATE TABLE admin_invites (
  id               VARCHAR(64) NOT NULL,
  company_id       VARCHAR(64) NOT NULL,
  purpose          ENUM('web_register', 'desktop_enroll') NOT NULL,
  code_hash        CHAR(64) NOT NULL,
  code_suffix      CHAR(4) NOT NULL,
  target_name      VARCHAR(128) NULL,
  target_handle    VARCHAR(64) NULL,
  target_member_id VARCHAR(64) NULL,
  issued_by        VARCHAR(64) NOT NULL,
  max_uses         INT UNSIGNED NOT NULL DEFAULT 1,
  use_count        INT UNSIGNED NOT NULL DEFAULT 0,
  expires_at       DATETIME(3) NOT NULL,
  revoked_at       DATETIME(3) NULL,
  created_at       DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uq_admin_invites_hash (code_hash),
  KEY idx_admin_invites_company_created (company_id, created_at, id),
  KEY idx_admin_invites_consume (company_id, code_hash, purpose, expires_at),
  CONSTRAINT fk_admin_invites_issuer FOREIGN KEY (issued_by) REFERENCES members (id) ON DELETE RESTRICT,
  CONSTRAINT fk_admin_invites_target FOREIGN KEY (target_member_id) REFERENCES members (id) ON DELETE RESTRICT,
  CONSTRAINT chk_admin_invites_uses CHECK (max_uses >= 1 AND use_count <= max_uses)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

CREATE TABLE admin_channel_companies (
  company_id      VARCHAR(64) NOT NULL,
  conversation_id VARCHAR(64) NOT NULL,
  deleted_at      DATETIME(3) NULL,
  PRIMARY KEY (company_id, conversation_id),
  UNIQUE KEY uq_admin_channel_company (conversation_id),
  CONSTRAINT fk_admin_channel_conversation FOREIGN KEY (conversation_id) REFERENCES conversations (id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

CREATE TABLE admin_bot_external_channels (
  company_id   VARCHAR(64) NOT NULL,
  bot_id       VARCHAR(64) NOT NULL,
  allowed      BOOLEAN NOT NULL DEFAULT FALSE,
  pending      BOOLEAN NOT NULL DEFAULT TRUE,
  requested_by VARCHAR(64) NOT NULL,
  updated_at   DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (company_id, bot_id),
  KEY idx_admin_bot_external_pending (company_id, pending, bot_id),
  CONSTRAINT fk_admin_bot_external_bot FOREIGN KEY (bot_id) REFERENCES members (id) ON DELETE RESTRICT,
  CONSTRAINT fk_admin_bot_external_actor FOREIGN KEY (requested_by) REFERENCES members (id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

CREATE TABLE company_admin_settings (
  company_id           VARCHAR(64) NOT NULL,
  name                 VARCHAR(64) NOT NULL,
  logo_url             VARCHAR(512) NULL,
  allow_registration   BOOLEAN NOT NULL DEFAULT TRUE,
  allow_new_devices    BOOLEAN NOT NULL DEFAULT TRUE,
  max_attachment_bytes BIGINT UNSIGNED NOT NULL DEFAULT 26214400,
  updated_at           DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (company_id),
  CONSTRAINT chk_company_admin_attachment_limit CHECK (max_attachment_bytes BETWEEN 1 AND 104857600)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

CREATE TABLE audit_logs (
  id          VARCHAR(64) NOT NULL,
  company_id  VARCHAR(64) NOT NULL,
  actor_id    VARCHAR(64) NULL,
  action      VARCHAR(128) NOT NULL,
  target_type VARCHAR(64) NULL,
  target_id   VARCHAR(64) NULL,
  result      ENUM('success', 'failure') NOT NULL,
  ip          VARCHAR(64) NULL,
  user_agent  VARCHAR(512) NULL,
  changes     JSON NOT NULL,
  created_at  DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  KEY idx_audit_company_created (company_id, created_at, id),
  KEY idx_audit_company_action_result (company_id, action, result, created_at),
  KEY idx_audit_company_actor (company_id, actor_id, created_at),
  CONSTRAINT fk_audit_actor FOREIGN KEY (actor_id) REFERENCES members (id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

CREATE TRIGGER audit_logs_no_update BEFORE UPDATE ON audit_logs
FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'audit_logs are append-only';

CREATE TRIGGER audit_logs_no_delete BEFORE DELETE ON audit_logs
FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'audit_logs are append-only';
