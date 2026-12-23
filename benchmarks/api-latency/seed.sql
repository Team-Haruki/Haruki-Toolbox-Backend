-- Run once in the disposable languagebench database after Ent creates its schema.
BEGIN;
INSERT INTO users(id,name,email,kratos_identity_id,sponsor_access_override)
SELECT 'u'||i,'Fixture '||i,'u'||i||'@example.invalid','identity-'||i,'granted'
FROM generate_series(1,512) i;
INSERT INTO game_account_bindings(server,game_user_id,user_game_account_bindings,verified,sponsor_frame_id)
SELECT 'jp',i::text,'u'||i,true,'rgb_coiled_dragon' FROM generate_series(1,512) i;
INSERT INTO tickets(ticket_id,creator_user_id,subject,created_at,updated_at)
SELECT 'TK-'||i||'-'||j,'u'||i,'工单 '||j,
       timestamptz '2026-01-01 UTC'+j*interval '1 minute',
       timestamptz '2026-01-01 UTC'+j*interval '1 minute'
FROM generate_series(1,512) i,generate_series(1,25) j;
COMMIT;
ANALYZE;
