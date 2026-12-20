CREATE TABLE session(id TEXT PRIMARY KEY, directory TEXT, time_created INTEGER);
CREATE TABLE message(id TEXT PRIMARY KEY,session_id TEXT,agent_id TEXT,time_created INTEGER,data TEXT);
CREATE TABLE part(id TEXT PRIMARY KEY,session_id TEXT,message_id TEXT,data TEXT);
CREATE TABLE external_import(source TEXT,session_id TEXT,message_ids TEXT);
CREATE TABLE actor_registry(session_id TEXT,actor_id TEXT,parent_actor_id TEXT,time_created INTEGER);
INSERT INTO session VALUES ('s','C:/work',1000);
INSERT INTO message VALUES
('u','s','main',1001,'{"role":"user","model":{"modelID":"not-used"}}'),
('a','s','main',1002,'{"role":"assistant","parentID":"u","modelID":"mimo-v2.6-pro","finish":"tool-calls","path":{"cwd":"C:/work/src"},"tokens":{"input":10,"output":20,"reasoning":3,"cache":{"read":40,"write":5},"total":78}}'),
('b','s','worker',1003,'{"role":"assistant","modelID":"unknown","path":{"cwd":"D:/tools"},"tokens":{"input":1,"output":2,"reasoning":0,"cache":{"read":0,"write":0}}}'),
('c','s','main',1004,'{"role":"assistant","error":{},"tokens":{"input":0,"output":0,"reasoning":0,"cache":{"read":0,"write":0}}}'),
('d','s','main',1005,'{"role":"assistant","path":{"cwd":"C:/work/lib"},"tokens":{"input":1,"output":2,"reasoning":0,"cache":{"read":0,"write":0}}}'),
('x','s','main',1006,'{"role":"assistant","modelID":"external","tokens":{"input":99,"output":1,"reasoning":0,"cache":{"read":0,"write":0}}}');
INSERT INTO external_import VALUES('codex','s','["x"]');
INSERT INTO part VALUES
('p1','s','a','{"type":"step-finish","tokens":{"input":10,"output":20,"reasoning":3,"cache":{"read":40,"write":5},"total":78}}'),
('p2','s','a','{"type":"text","text":"synthetic"}');
