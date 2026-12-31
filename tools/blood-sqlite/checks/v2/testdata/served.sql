SELECT r.request_key, r.recommendation_id, json_extract(r.response_json, '$.recommendation_id'),
       (SELECT count(*) FROM suggestions s WHERE s.user_id = r.user_id AND s.character_id = r.character_id AND s.recommendation_id = r.recommendation_id)
FROM recommendations r ORDER BY r.recommendation_id
