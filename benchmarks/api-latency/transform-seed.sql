-- After seed.sql, in a fresh disposable benchmark database.
BEGIN;
INSERT INTO game_account_bindings(server,game_user_id,user_game_account_bindings,verified,suite,mysekai)
SELECT 'cn',i::text,'u'||i,true,'{"allowPublicApi":true}','{"allowPublicApi":true}' FROM generate_series(1,512) i;
INSERT INTO game_account_bindings(server,game_user_id,user_game_account_bindings,verified)
VALUES ('cn','513','u1',true);
INSERT INTO game_suite(user_id,server,upload_time,user_music_results_j)
SELECT uid,5,1700000000,json_build_object('enums','{"difficulty":["easy","hard"]}'::json,
  'musicId',array_agg(n ORDER BY n),'difficulty',array_agg((n+uid)%2 ORDER BY n),
  'score',array_agg(100000+uid+n ORDER BY n))
FROM generate_series(1,512) uid, generate_series(1,2048) n GROUP BY uid;
INSERT INTO game_mysekai(user_id,server,upload_time,r_user_mysekai_harvest_maps_j)
SELECT uid,5,1700000000,json_agg(json_build_array(site,fixtures,drops) ORDER BY site)
FROM (SELECT uid,site,
 json_agg(json_build_array(n,site,n,3,'spawned',null) ORDER BY n) fixtures,
 json_agg(json_build_array('material',uid+n,site,n,1,n,'spawned',2,null) ORDER BY n) drops
 FROM generate_series(1,512) uid, generate_series(1,8) site, generate_series(1,32) n GROUP BY uid,site) maps
GROUP BY uid;
COMMIT;
ANALYZE game_suite;
ANALYZE game_mysekai;
