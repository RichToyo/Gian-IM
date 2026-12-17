SET NAMES utf8mb4;
SET time_zone = '+00:00';

-- Align admin_invites.purpose ENUM with the canonical Remote Web contract value
-- ('desktop_enrollment') without modifying already-applied 006_admin.sql.
ALTER TABLE admin_invites
  MODIFY COLUMN purpose ENUM('web_register', 'desktop_enroll', 'desktop_enrollment') NOT NULL;

UPDATE admin_invites
  SET purpose = 'desktop_enrollment'
  WHERE purpose = 'desktop_enroll';

ALTER TABLE admin_invites
  MODIFY COLUMN purpose ENUM('web_register', 'desktop_enrollment') NOT NULL;
