CREATE TABLE web_sessions (
  id                  VARCHAR(64) NOT NULL,
  identity_id         VARCHAR(64) NOT NULL,
  token_hash          CHAR(64) NOT NULL,
  csrf_hash           CHAR(64) NOT NULL,
  restricted          BOOLEAN NOT NULL DEFAULT FALSE,
  created_at          DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  last_active_at      DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  expires_at          DATETIME(3) NOT NULL,
  absolute_expires_at DATETIME(3) NOT NULL,
  revoked_at          DATETIME(3) NULL,
  ip                  VARCHAR(64) NULL,
  user_agent          VARCHAR(512) NULL,
  PRIMARY KEY (id),
  UNIQUE KEY uq_web_sessions_token (token_hash),
  KEY idx_web_sessions_identity (identity_id, revoked_at, expires_at),
  CONSTRAINT fk_web_sessions_identity FOREIGN KEY (identity_id) REFERENCES web_identities(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

CREATE TABLE web_login_failures (
  identity_id VARCHAR(64) NOT NULL,
  failures    INT UNSIGNED NOT NULL DEFAULT 0,
  noticed_at  DATETIME(3) NULL,
  updated_at  DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (identity_id),
  CONSTRAINT fk_web_failures_identity FOREIGN KEY (identity_id) REFERENCES web_identities(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

CREATE TABLE web_clients (
  session_id  VARCHAR(64) NOT NULL,
  member_id   VARCHAR(64) NOT NULL,
  connected_at DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  PRIMARY KEY (session_id),
  KEY idx_web_clients_member (member_id),
  CONSTRAINT fk_web_clients_session FOREIGN KEY (session_id) REFERENCES web_sessions(id) ON DELETE CASCADE,
  CONSTRAINT fk_web_clients_member FOREIGN KEY (member_id) REFERENCES members(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;
