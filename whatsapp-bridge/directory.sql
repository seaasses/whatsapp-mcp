CREATE TABLE IF NOT EXISTS contact_names (
 jid TEXT PRIMARY KEY,
 other_jid TEXT NOT NULL DEFAULT '',
 full_name TEXT NOT NULL DEFAULT '',
 profile TEXT NOT NULL DEFAULT '',
 business TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS linked_contact_idx ON contact_names(other_jid);
CREATE TABLE IF NOT EXISTS nicknames(jid TEXT PRIMARY KEY, nickname TEXT NOT NULL);
CREATE VIEW IF NOT EXISTS directory AS
 SELECT c.jid, c.last_message_time,
 coalesce(n.nickname,n2.nickname,nullif(p.full_name,''),nullif(p.business,''),nullif(p.profile,''),nullif(c.name,''),c.jid) AS name,
 coalesce(n.nickname,n2.nickname) AS nickname,
 p.full_name,p.profile,p.business,nullif(p.other_jid,'') AS linked_jid,
 CASE WHEN c.jid LIKE '%@s.whatsapp.net' THEN substr(c.jid,1,instr(c.jid,'@')-1)
 WHEN p.other_jid LIKE '%@s.whatsapp.net' THEN substr(p.other_jid,1,instr(p.other_jid,'@')-1) END AS phone_number
 FROM chats c LEFT JOIN contact_names p ON p.jid=c.jid
 LEFT JOIN nicknames n ON n.jid=c.jid LEFT JOIN nicknames n2 ON n2.jid=p.other_jid;
