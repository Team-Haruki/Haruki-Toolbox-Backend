BEGIN;
UPDATE game_account_bindings SET suite='{"allowPublicApi":true}', mysekai='{"allowPublicApi":true}';
-- Bound but private, a separate authorization control outside the timed IDs.
INSERT INTO game_account_bindings(server,game_user_id,user_game_account_bindings,verified)
VALUES ('jp','513','u1',true);

INSERT INTO game_suite(user_id,server,upload_time,user_cards_j)
SELECT uid,1,1700000000,('['||string_agg(format('{"cardId":%s,"level":%s,"masterRank":%s}',n,(uid+n)%61,(uid*n)%6),',' ORDER BY n)||']')::json
FROM generate_series(1,512) uid, generate_series(1,2048) n GROUP BY uid;

INSERT INTO game_mysekai(user_id,server,upload_time,r_user_mysekai_music_records_j)
SELECT uid,1,1700000000,('['||string_agg(format('{"musicId":%s,"userId":%s,"playCount":%s}',n,uid,(uid+n)%100),',' ORDER BY n)||']')::json
FROM generate_series(1,512) uid, generate_series(1,1024) n GROUP BY uid;
COMMIT;
ANALYZE game_suite;
ANALYZE game_mysekai;
