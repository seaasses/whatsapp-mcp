CREATE TABLE IF NOT EXISTS changes(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, kind TEXT NOT NULL, chat_jid TEXT NOT NULL, message_id TEXT NOT NULL,
 actor TEXT NOT NULL, source TEXT NOT NULL, occurred_ms INTEGER NOT NULL, observed_ms INTEGER NOT NULL,
 detail TEXT NOT NULL, UNIQUE(kind,chat_jid,message_id,actor,occurred_ms,detail)
);
CREATE INDEX IF NOT EXISTS change_chat ON changes(chat_jid,seq);
CREATE INDEX IF NOT EXISTS change_message ON changes(chat_jid,message_id,kind);
CREATE TABLE IF NOT EXISTS revisions(
 chat_jid TEXT NOT NULL, id TEXT NOT NULL, changed_ms INTEGER NOT NULL,
 removed INTEGER NOT NULL, body TEXT, PRIMARY KEY(chat_jid,id)
);
CREATE TABLE IF NOT EXISTS lifetime(
 chat_jid TEXT NOT NULL, id TEXT NOT NULL, expires INTEGER NOT NULL, PRIMARY KEY(chat_jid,id)
);
CREATE TABLE IF NOT EXISTS chat_flags(
 chat_jid TEXT PRIMARY KEY, archived INTEGER, pinned INTEGER, muted_until INTEGER,
 unread_base INTEGER, marked_unread INTEGER, read_seq INTEGER DEFAULT 0, cleared_before INTEGER
);
CREATE TABLE IF NOT EXISTS attributes(
 chat_jid TEXT NOT NULL,id TEXT NOT NULL,name TEXT NOT NULL,value TEXT NOT NULL,changed_ms INTEGER NOT NULL,
 PRIMARY KEY(chat_jid,id,name)
);
CREATE TABLE IF NOT EXISTS agent_actions(
 request_key TEXT PRIMARY KEY, fingerprint BLOB NOT NULL,operation TEXT NOT NULL,chat_jid TEXT NOT NULL,
 state TEXT NOT NULL, result_id TEXT, updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE IF NOT EXISTS stream_identity(token TEXT PRIMARY KEY);
INSERT INTO stream_identity SELECT lower(hex(randomblob(12))) WHERE NOT EXISTS(SELECT 1 FROM stream_identity);
CREATE VIEW IF NOT EXISTS visible_messages AS
 SELECT m.rowid AS source_rowid,m.id,m.chat_jid,m.sender,coalesce(r.body,m.content) AS content,m.timestamp,
 m.is_from_me,m.media_type,m.filename,m.file_sha256,m.file_length,
 r.changed_ms AS edited_ms, l.expires AS expires_at
 FROM messages m
 LEFT JOIN revisions r ON r.chat_jid=m.chat_jid AND r.id=m.id
 LEFT JOIN lifetime l ON l.chat_jid=m.chat_jid AND l.id=m.id
 LEFT JOIN chat_flags f ON f.chat_jid=m.chat_jid
 WHERE coalesce(r.removed,0)=0 AND (l.expires IS NULL OR l.expires>unixepoch())
 AND (f.cleared_before IS NULL OR unixepoch(m.timestamp)>f.cleared_before)
 AND (m.chat_jid!='status@broadcast' OR unixepoch(m.timestamp)>unixepoch()-86400);
CREATE VIEW IF NOT EXISTS inbox AS
 SELECT d.*,f.archived,f.pinned,f.muted_until,
 CASE WHEN f.muted_until IS NOT NULL THEN (f.muted_until=-1 OR f.muted_until>unixepoch()) END AS muted,
 f.marked_unread, f.unread_base,
 (SELECT count(*) FROM changes c JOIN visible_messages v ON v.chat_jid=c.chat_jid AND v.id=c.message_id
 WHERE c.chat_jid=d.jid AND c.seq>coalesce(f.read_seq,0) AND c.kind='message' AND c.source='live'
 AND v.is_from_me=0 AND NOT EXISTS(SELECT 1 FROM attributes a WHERE a.chat_jid=c.chat_jid AND a.id=c.message_id AND a.name='read' AND a.value='true')) AS observed_unread
 FROM directory d LEFT JOIN chat_flags f ON f.chat_jid=d.jid;
CREATE TABLE IF NOT EXISTS order_references(
 chat_jid TEXT NOT NULL,id TEXT NOT NULL,order_id TEXT NOT NULL,token TEXT NOT NULL,
 PRIMARY KEY(chat_jid,id)
);
