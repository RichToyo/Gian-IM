SET NAMES utf8mb4;
SET time_zone = '+00:00';

-- Rewrite legacy security_notice message.created event payloads (which emitted
-- flat {"message_id","kind","notice"} instead of the canonical {"message":{...}}
-- MessageCreatedPayload envelope) so desktop and web event sync can commit them.
UPDATE events e
JOIN messages m
  ON m.id = JSON_UNQUOTE(JSON_EXTRACT(e.payload, '$.message_id'))
SET e.payload = JSON_OBJECT(
  'message', JSON_OBJECT(
    'id', m.id,
    'conversation_id', m.conversation_id,
    'sender_member_id', m.sender_member_id,
    'sender_device_id', COALESCE(m.sender_device_id, ''),
    'client_msg_id', m.client_msg_id,
    'root_id', m.root_id,
    'body', m.body,
    'mentions', COALESCE(m.mentions, JSON_ARRAY()),
    'reply_count', m.reply_count,
    'last_reply_at', CASE
      WHEN m.last_reply_at IS NULL THEN NULL
      ELSE CONCAT(DATE_FORMAT(m.last_reply_at, '%Y-%m-%dT%H:%i:%s.'), LPAD(FLOOR(MICROSECOND(m.last_reply_at) / 1000), 3, '0'), 'Z')
    END,
    'created_at', CONCAT(DATE_FORMAT(m.created_at, '%Y-%m-%dT%H:%i:%s.'), LPAD(FLOOR(MICROSECOND(m.created_at) / 1000), 3, '0'), 'Z')
  )
)
WHERE e.type = 'message.created'
  AND JSON_EXTRACT(e.payload, '$.message') IS NULL
  AND JSON_UNQUOTE(JSON_EXTRACT(e.payload, '$.kind')) = 'security_notice';
