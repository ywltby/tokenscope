PRAGMA user_version=6;
INSERT INTO history_meta(key,value) VALUES
('generation','1'),('parser_revision','3'),('identity_revision','1'),
('created_utc','2026-05-12T04:00:00Z'),('max_event_id','0');
INSERT INTO import_runs(id,logical_source,source_path,source_schema,started_utc,committed_utc,status,
  rollups_snapshotted,import_revision)
VALUES(1,'synthetic-ccs','fixture','daily','2026-05-12T04:00:00Z','2026-05-12T04:00:00Z','committed',2,3);
INSERT INTO ccs_daily_usage(id,logical_source,day,source_tz,app,provider_id,model,request_count,
  input_tokens,output_tokens,cache_write_tokens,cache_read_tokens,input_semantics,import_run_id,revision)
VALUES
(1,'synthetic-ccs','2026-05-11','UTC','claude-code','a','zone-test-model',1,'30','0','0','0',0,1,1),
(2,'synthetic-ccs','2026-05-11','Asia/Shanghai','claude-code','b','zone-test-model',1,'0','40','0','0',0,1,1);
