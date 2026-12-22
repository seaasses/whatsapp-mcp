"""Run against a temporary database and the actual Go MCP HTTP handler."""
import json
import os
import sqlite3
import subprocess
import tempfile
import unittest
from pathlib import Path
from urllib.request import Request, urlopen


def call(url, tool, **args):
    data = dict(jsonrpc="2.0", id=1, method="tools/call", params=dict(name=tool, arguments=args))
    req = Request(url, json.dumps(data).encode(), {"Content-Type": "application/json",
                  "Accept": "application/json, text/event-stream"})
    with urlopen(req, timeout=15) as res:
        body = json.load(res)
    if "error" in body:
        raise ValueError(body["error"]["message"])
    result = body["result"]
    text = result["content"][0]["text"]
    if result.get("isError"):
        raise ValueError(text)
    return json.loads(text)


class MessageReaderTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        tmp = tempfile.TemporaryDirectory()
        cls.addClassCleanup(tmp.cleanup)
        cls.binary = str(Path(tmp.name) / 'fixture')
        subprocess.run(['go', 'test', '-c', '-o', cls.binary], check=True, cwd=Path(__file__).parent)

    def call(self, tool, **args):
        return call(self.url, tool, **args)

    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.path = str(Path(self.temp.name) / 'messages.db')
        self.conn = sqlite3.connect(self.path)
        proc = subprocess.Popen([self.binary, '-test.run=^TestMCPFixture$'],
            env=dict(os.environ, WA_TEST_DB=self.path), stdin=subprocess.PIPE,
            stdout=subprocess.PIPE, text=True)
        self.addCleanup(proc.communicate, timeout=5)
        self.url = proc.stdout.readline().strip()
        self.addCleanup(self.conn.close)
        self.conn.executescript('''
            CREATE TABLE chats (jid TEXT PRIMARY KEY, name TEXT, last_message_time TEXT);
            CREATE TABLE messages (id TEXT, chat_jid TEXT, sender TEXT, content TEXT, timestamp TEXT,
              is_from_me BOOLEAN, media_type TEXT, filename TEXT, file_length INTEGER, file_sha256 BLOB, PRIMARY KEY(id,chat_jid));
            CREATE TABLE message_metadata (id TEXT, chat_jid TEXT, metadata_json TEXT, reply_to_id TEXT, reply_to_chat_jid TEXT);
            CREATE TABLE message_reactions (chat_jid TEXT, message_id TEXT, sender TEXT, is_from_me BOOLEAN, emoji TEXT, timestamp_ms INTEGER);
            INSERT INTO chats VALUES ('a@lid','Alice',NULL),('b@lid','Bob',NULL);
        ''')
        self.conn.executescript(Path(__file__).with_name("directory.sql").read_text())
        self.conn.executescript(Path(__file__).with_name("agent.sql").read_text())
        self.conn.execute("CREATE TABLE audio_transcripts(id TEXT,sha256 TEXT,language TEXT,model_selection TEXT,version INTEGER,transcription TEXT,model TEXT,backend TEXT,device TEXT)")
        self.conn.execute("INSERT INTO contact_names(jid,other_jid) VALUES('a@lid','551100001111@s.whatsapp.net')")
        self.add('parent', text='original')
        self.add('reply', text='yes', stamp='2026-11-18 10:00:00-03:00', meta={
            'reply_to': {'id': 'parent', 'chat_jid': 'a@lid', 'sender': 'a@lid',
                         'quoted': {'content': 'original snapshot', 'message_type': 'text'}},
            'mentions': ['b@lid'], 'is_forwarded': True})

    def add(self, id, chat='a@lid', text='hello', stamp='2026-11-18 09:00:00-03:00', meta=None):
        self.conn.execute('INSERT INTO messages VALUES (?,?,?,?,?,0,NULL,NULL,NULL,NULL)', (id, chat, chat, text, stamp))
        if meta is not None:
            meta = {'message_type': 'text', 'mentions': [], 'is_forwarded': False, **meta}
            reply = meta.get('reply_to', {})
            self.conn.execute('INSERT INTO message_metadata VALUES (?,?,?,?,?)',
                              (id, chat, json.dumps(meta), reply.get('id'), reply.get('chat_jid')))
        self.conn.commit()

    def test_parent_outside_page_and_original_quote_are_preserved(self):
        result = self.call('list_messages', limit=1, include_context=False)
        msg = result['messages'][0]
        self.assertEqual(msg['id'], 'reply')
        self.assertEqual(msg['reply_to']['message']['content'], 'original')
        self.assertEqual(msg['reply_to']['quoted']['content'], 'original snapshot')
        self.assertEqual(msg['reply_to']['resolution'], 'stored')
        self.assertTrue(result['has_more'])
        self.assertEqual(result['next_page'], 1)
        self.assertEqual(msg['sender_name'], 'Alice')
        self.assertIn('-03:00', msg['timestamp'])

    def test_missing_and_quoted_only_are_explicit(self):
        for id, quote in [('missing', None), ('snapshot', {'content': 'gone', 'message_type': 'text'})]:
            ref = {'id': 'not-stored', 'chat_jid': 'b@lid'}
            if quote: ref['quoted'] = quote
            self.add(id, text=id, meta={'reply_to': ref})
            result = self.call('list_messages', query=id, include_context=False)
            self.assertEqual(result['messages'][0]['reply_to']['resolution'], 'quoted_only' if quote else 'missing')

    def test_context_deduplicates_and_keeps_same_second_neighbors(self):
        self.add('z', stamp='2026-11-18 10:00:00-03:00')
        result = self.call('list_messages', limit=2)
        ids = [m['id'] for m in result['messages']]
        self.assertEqual(ids, ['parent', 'reply', 'z'])
        self.assertFalse(result['messages'][0]['is_match'])
        self.assertEqual(result['matched_count'], 2)
        context = self.call('get_message_context', message_id='reply', before=1, after=1, chat_jid='a@lid')
        self.assertEqual(context['after'][0]['id'], 'z')

    def test_direct_replies_outside_neighbor_window_and_ambiguity(self):
        self.add('parent', chat='b@lid', text='different chat')
        with self.assertRaisesRegex(ValueError, 'ambiguous'):
            self.call('get_message_context', message_id='parent')
        context = self.call('get_message_context', message_id='parent', before=0, after=0, chat_jid='a@lid')
        self.assertEqual(context['replies'][0]['id'], 'reply')
        self.assertEqual(context['message']['content'], 'original')
        self.assertEqual(context['message']['metadata_status'], 'not_captured')
        self.assertIsNone(context['message']['is_forwarded'])

    def test_timezone_filter_and_pagination(self):
        result = self.call('list_messages', after='2026-11-18T12:30:00Z', include_context=False)
        self.assertEqual([m['id'] for m in result['messages']], ['reply'])
        result = self.call('list_messages', page=1, limit=1, include_context=False)
        self.assertEqual(result['messages'][0]['id'], 'parent')
        self.assertFalse(result['has_more'])
        for kwargs in [{'after': '2026-11-18'}, {'limit': 0}, {'page': -1}, {'context_after': 21}]:
            with self.assertRaises(ValueError): self.call('list_messages', **kwargs)

    def test_optional_media_and_direction_filters_apply_before_pagination(self):
        self.conn.executemany(
            """INSERT INTO messages (id,chat_jid,sender,content,timestamp,is_from_me,media_type)
               VALUES (?, 'a@lid', 'sender', '', ?, ?, ?)""",
            [('sent1', '2026-11-18 11:00:00-03:00', True, 'audio'),
             ('received', '2026-11-18 12:00:00-03:00', False, 'audio'),
             ('sent2', '2026-11-18 13:00:00-03:00', True, 'audio'),
             ('photo', '2026-11-18 14:00:00-03:00', True, 'image')])
        self.conn.commit()

        def read(**kwargs):
            return self.call('list_messages', chat_jid='a@lid', include_context=False, **kwargs)

        def ids(**kwargs):
            return [m['id'] for m in read(**kwargs)['messages']]

        self.assertEqual(ids(), ['parent', 'reply', 'sent1', 'received', 'sent2', 'photo'])
        self.assertEqual(ids(media_type=None, is_from_me=None), ids())
        self.assertEqual(ids(media_type='audio'), ['sent1', 'received', 'sent2'])
        self.assertEqual(ids(is_from_me=False), ['parent', 'reply', 'received'])
        self.assertEqual(ids(media_type='audio', is_from_me=False), ['received'])
        filters = dict(media_type='audio', is_from_me=True, limit=1)
        latest = read(**filters)
        self.assertTrue(latest['has_more'])
        self.assertEqual(latest['messages'][0]['id'], 'sent2')
        self.assertEqual(ids(page=latest['next_page'], **filters), ['sent1'])
        context = self.call('list_messages', chat_jid='a@lid', **filters)
        self.assertEqual([(m['id'], m['is_match']) for m in context['messages']],
                         [('received', False), ('sent2', True), ('photo', False)])
        for invalid in [{'media_type': 'message'}, {'media_type': 'text'}, {'is_from_me': 'false'}]:
            with self.assertRaisesRegex(ValueError, 'Invalid arguments'):
                read(**invalid)

    def test_empty_filtered_page_reports_connection_and_chat_coverage(self):
        self.add('newer', chat='b@lid', stamp='2026-11-19 10:00:00-03:00')
        result = self.call('list_messages', chat_jid='a@lid', query='absent', page=1)
        self.assertEqual(result['messages'], [])
        status = result['sync_status']
        self.assertEqual(status['connection'], 'disconnected')
        self.assertEqual(status['offline_sync'], 'unknown')
        self.assertEqual(status['local_history_scope'], 'chat')
        self.assertEqual(status['latest_local_message_at'], '2026-11-18T13:00:00.000Z')
        action = status['next_action']
        self.assertEqual(action['type'], 'ask_to_reconnect')
        self.assertTrue(action['requires_user_confirmation'])
        self.assertEqual(action['tool'], 'reconnect_account')
        self.assertEqual(action['arguments'], {'account': 'default', 'action': 'start'})
        self.assertEqual(self.call('reconnect_account', action='status')['status'], 'idle')
        status = self.call('list_messages', query='absent')['sync_status']
        self.assertEqual(status['latest_local_message_at'], '2026-11-19T13:00:00.000Z')

    def test_saved_session_recovers_on_read_without_asking(self):
        proc = subprocess.Popen([self.binary, '-test.run=^TestMCPFixture$'],
            env=dict(os.environ, WA_TEST_DB=self.path, WA_TEST_SAVED_SESSION='1'),
            stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
        self.addCleanup(proc.communicate, timeout=5)
        url = proc.stdout.readline().strip()
        result = call(url, 'list_messages', chat_jid='a@lid')
        self.assertEqual(result['messages'][-1]['id'], 'reply')
        status = result['sync_status']
        self.assertFalse(status['needs_pairing'])
        self.assertNotIn('next_action', status)
        self.assertEqual(status['recovery'], 'backoff')
        self.assertIn('retry_at', status)
        self.assertTrue(call(url, 'reconnect_account', action='status')['automatic'])
        self.assertEqual(call(url, 'list_accounts')['accounts'][0]['sync_status']['retry_at'],
                         status['retry_at'])

    def test_first_account_requires_a_chosen_alias(self):
        proc = subprocess.Popen([self.binary, '-test.run=^TestMCPFixture$'],
            env=dict(os.environ, WA_TEST_DB=self.path, WA_TEST_EMPTY_REGISTRY='1'),
            stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
        self.addCleanup(proc.communicate, timeout=5)
        url = proc.stdout.readline().strip()
        self.assertEqual(call(url, 'list_accounts')['accounts'], [])
        with self.assertRaisesRegex(ValueError, 'no WhatsApp account'):
            call(url, 'list_messages')
        for invalid in ({}, {'alias': ''}, {'alias': '../pessoal'}):
            with self.assertRaisesRegex(ValueError, 'Invalid arguments'):
                call(url, 'add_account', **invalid)
        self.assertEqual(call(url, 'list_accounts')['accounts'], [])

        added = call(url, 'add_account', alias='pessoal')
        self.assertTrue(added['needs_pairing'])
        self.assertEqual(added['pair_command'], './whatsapp-bridge-bin --pair --account pessoal')
        status = call(url, 'list_accounts')
        self.assertEqual(status['implicit_account'], 'pessoal')
        self.assertEqual(status['accounts'][0]['id'], added['id'])
        self.assertEqual(status['accounts'][0]['sync_status']['connection'], 'not_loaded')
        with self.assertRaisesRegex(ValueError, 'already in use'):
            call(url, 'add_account', alias='pessoal')

    def test_multiple_accounts_require_alias_and_separate_same_chat(self):
        second_path = str(Path(self.temp.name) / 'work.db')
        with sqlite3.connect(second_path) as second:
            self.conn.backup(second)
            second.execute("UPDATE messages SET content = 'work only' WHERE id = 'reply'")
        proc = subprocess.Popen([self.binary, '-test.run=^TestMCPFixture$'],
            env=dict(os.environ, WA_TEST_DB=self.path, WA_TEST_DB_SECOND=second_path),
            stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
        self.addCleanup(proc.communicate, timeout=5)
        url = proc.stdout.readline().strip()

        single = self.call('list_accounts')
        self.assertFalse(single['account_required'])
        self.assertEqual(single['implicit_account'], 'default')
        multiple = call(url, 'list_accounts')
        self.assertTrue(multiple['account_required'])
        self.assertEqual([a['alias'] for a in multiple['accounts']], ['default', 'work'])
        with self.assertRaisesRegex(ValueError, 'specify account'):
            call(url, 'list_messages', chat_jid='a@lid')
        with self.assertRaisesRegex(ValueError, 'specify account'):
            call(url, 'send_message', recipient='not-used', message='not sent')
        with self.assertRaisesRegex(ValueError, 'unknown account'):
            call(url, 'list_messages', account='typo')
        for alias, content in [('work', 'work only'), ('default', 'yes')]:
            result = call(url, 'get_message_context', message_id='reply', chat_jid='a@lid', account=alias)
            self.assertEqual(result['account'], alias)
            self.assertEqual(result['message']['content'], content)

        work_id = next(a['id'] for a in multiple['accounts'] if a['alias'] == 'work')
        with self.assertRaisesRegex(ValueError, 'already in use'):
            call(url, 'rename_account', account='work', new_alias='default')
        self.assertEqual(call(url, 'rename_account', account='work', new_alias='company'),
                         {'id': work_id, 'old_alias': 'work', 'alias': 'company'})
        with self.assertRaisesRegex(ValueError, 'unknown account'):
            call(url, 'get_message_context', message_id='reply', chat_jid='a@lid', account='work')
        renamed = call(url, 'get_message_context', message_id='reply', chat_jid='a@lid', account='company')
        self.assertEqual(renamed['message']['content'], 'work only')

    def test_literal_search(self):
        self.add('literal', text='100% done')
        result = self.call('list_messages', query='%', include_context=False)
        self.assertEqual(len(result['messages']), 1)
        self.assertEqual(result['messages'][0]['metadata_status'], 'not_captured')

    def test_reactions_are_attached_to_target_not_confused_with_text(self):
        self.conn.executemany('INSERT INTO message_reactions VALUES (?,?,?,?,?,?)', [
            ('a@lid', 'reply', 'b@lid', 0, '👍', 1000), ('a@lid', 'reply', 'c@lid', 0, '', 2000)])
        self.conn.commit()
        result = self.call('list_messages', limit=1, include_context=False)
        self.assertEqual(len(result['messages'][0]['reactions']), 1)
        self.assertEqual(result['messages'][0]['reactions'][0]['sender_name'], 'Bob')

    def test_merged_chat_search_and_cursor(self):
        phone = "551100001111@s.whatsapp.net"
        self.conn.execute("INSERT INTO chats VALUES (?, 'Alice',NULL)", (phone,))
        self.conn.execute("UPDATE contact_names SET full_name='Alícia' WHERE jid='a@lid'")
        self.add("mobile", chat=phone, stamp="2026-11-19 10:00:00-03:00", text="Orçamento")
        self.assertEqual(self.call("search_contacts",query="ALICIA")[0]["name"],"Alícia")
        self.assertIsNone(self.call("get_direct_chat_by_contact",sender_phone_number="1111"))
        self.assertEqual(self.call("list_messages",chat_jid="a@lid",query="orcamento")["matched_count"],1)
        self.assertEqual(self.call("list_messages",chat_jid="a@lid",exact_chat=True)["matched_count"],2)
        first = self.call("list_messages",chat_jid="a@lid",limit=1,include_context=False)
        self.assertEqual(first["messages"][0]["id"], "mobile")
        self.add("late",stamp="2026-11-20 10:00:00-03:00")
        second = self.call("list_messages",chat_jid="a@lid",cursor=first["next_cursor"],include_context=False)
        self.assertEqual([m["id"] for m in second["messages"]],["parent","reply"])
        result = self.call("search_contacts",query="unmatched",with_status=True)
        self.assertEqual(result["result"],[])
        self.assertIn("sync_status",result)

    def test_linked_copies_are_collapsed_before_paging(self):
        phone = "551100001111@s.whatsapp.net"
        self.conn.execute("INSERT INTO chats VALUES (?, 'Alice',NULL)", (phone,))
        self.conn.execute("INSERT INTO contact_names(jid,other_jid) VALUES(?,'a@lid')", (phone,))
        self.add("parent", chat=phone, stamp="2026-11-18 09:00:01-03:00", text="original")
        self.add("older", chat=phone, stamp="2026-11-17 10:00:00-03:00")
        page = self.call("list_messages",chat_jid=phone,limit=2,include_context=False)
        self.assertEqual([m["id"] for m in page["messages"]],["parent","reply"])
        more = self.call("list_messages",chat_jid=phone,cursor=page["next_cursor"],include_context=False)
        self.assertEqual([m["id"] for m in more["messages"]],["older"])
        ctx = self.call("get_message_context",message_id="parent",before=1)
        self.assertEqual(ctx["before"][0]["id"],"older")
        self.assertEqual(ctx["message"]["chat_jid"],"a@lid")
        self.assertEqual(self.call("list_messages",chat_jid=phone,exact_chat=True)["matched_count"],2)

    def test_cached_transcript_and_preview(self):
        self.add("voice")
        self.conn.execute("UPDATE messages SET media_type='audio',file_sha256=zeroblob(32) WHERE id='voice'")
        self.conn.execute("INSERT INTO audio_transcripts VALUES ('t',?,'pt','auto',1,'Preço do café','tiny','cpu','cpu')", ("00"*32,))
        self.conn.commit()
        found=self.call("list_messages",query="preco do cafe",include_context=False)
        self.assertEqual(found["messages"][0]["media"]["transcription"],"Preço do café")
        preview=self.call("send_message",recipient="a@lid",message="ok",reply_to_message_id="voice",preview=True)
        self.assertEqual(preview["state"],"preview")
        self.assertEqual(preview["reply_to"]["message_type"],"audio")

    def test_agent_read_actions_and_batch_previews(self):
        capabilities = self.call("get_capabilities")
        self.assertIn("write", capabilities["scopes"])
        journal = self.call("list_events", cursor="latest")
        self.assertEqual(journal["events"], [])
        info = self.call("get_message_info", chat_jid="a@lid", message_id="reply")
        self.assertEqual(info["receipts"], [])
        inbox = self.call("list_chats", filter="direct", with_status=True)
        self.assertEqual(inbox["sync_status"]["event_cursor"], journal["next_cursor"])
        self.assertIsNone(inbox["result"][0]["unread_count"])
        self.assertEqual(self.call("list_messages", filter="media")["messages"], [])
        self.assertEqual(self.call("list_messages", mention="b@lid", include_context=False)["matched_count"], 1)
        self.assertEqual(self.call("list_messages", reply_to_id="parent", include_context=False)["matched_count"], 1)
        args = dict(action="react", chat_jid="a@lid", message_id="reply", text="👍", idempotency_key="first")
        self.assertEqual(self.call("message_action",preview=True,**args)["target"]["content"],"yes")
        items = [dict(tool="message_action", arguments=args),dict(tool="send_message",arguments=dict(message="test",recipient="a@lid",idempotency_key="second")),dict(tool="send_message",arguments={})]
        result=self.call("batch_actions",preview=True,items=items)["items"]
        self.assertEqual([item["result"]["state"] for item in result[:2]],["preview","preview"])
        self.assertIn("error",result[2])
        with self.assertRaises(ValueError):
            self.call("list_events",cursor="another:0")

    def test_structured_and_admin_previews(self):
        self.assertEqual(self.call("send_structured",kind="poll",name="Day?",choices=["Mon","Tue"],recipient="a@lid",preview=True)["state"],"preview")
        self.assertEqual(self.call("forward_message",source_chat_jid="a@lid",source_message_id="reply",recipient="b@lid",preview=True)["content"],"yes")
        for op,action,args in [
            ("group_action","create",dict(name="New",participants=["a@lid"])),
            ("account_action","about",dict(text="hello")),
            ("channel_action","create",dict(name="Channel")),
            ("chat_action","mute",dict(chat_jid="a@lid",enabled=True)),
        ]:
            self.assertEqual(self.call(op,action=action,preview=True,**args)["state"],"preview")
        with self.assertRaises(ValueError):
            self.call("send_message",recipient="a@lid",message="hey",preview=True,if_unchanged_since="wrong:1")

    def test_disconnect_unpaired_is_idempotent(self):
        before = self.call("list_messages")
        preview = self.call("disconnect_account", preview=True)
        self.assertEqual(preview["status"], "preview")
        for _ in range(2):
            result = self.call("disconnect_account", account="default")
            self.assertEqual(result["status"], "not_paired")
        self.assertEqual(self.call("list_messages")["messages"], before["messages"])

    def test_chats(self):
        self.assertEqual(len(self.call('list_chats', include_last_message=False)), 2)
        self.assertEqual(self.call('get_chat', chat_jid='a@lid')['name'], 'Alice')
        self.assertEqual(self.call('get_direct_chat_by_contact', sender_phone_number='551100001111')['name'], 'Alice')
        self.assertEqual(len(self.call('get_contact_chats', jid='a@lid')), 1)
        self.assertEqual(self.call('search_contacts', query='ali')[0]['phone_number'], '551100001111')
        self.assertEqual(self.call('get_last_interaction', jid='a@lid')['id'], 'reply')
        self.assertEqual(self.call('list_messages', query='absent')['messages'], [])


if __name__ == '__main__':
    unittest.main()
