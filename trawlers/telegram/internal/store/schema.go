package store

const schemaSQL = `
create table if not exists chats (
	id integer primary key,
	account_scoped_conversation_identifier_for_conversation_across_telegram_migrations text not null,
	kind text not null,
	name text,
	username text,
	last_message_at integer,
	unread_count integer not null default 0
);

create table if not exists contacts (
	jid text primary key,
	peer_type text,
	phone text,
	full_name text,
	first_name text,
	last_name text,
	username text
);

create table if not exists group_participants (
	group_jid text not null,
	user_jid text not null,
	contact_name text,
	first_name text,
	primary key (group_jid, user_jid)
);

create table if not exists messages (
	rowid integer primary key autoincrement,
	source_pk integer not null unique,
	chat_jid text not null,
	chat_name text,
	msg_id text not null,
	sender_jid text,
	sender_name text,
	ts integer not null,
	from_me integer not null,
	text text,
	message_type text,
	media_type text,
	media_title text,
	media_path text,
	media_size integer,
	metadata_type text,
	metadata_title text,
	metadata_url text,
	metadata_json text,
	topic_id text,
	reply_to_msg_id text,
	reply_to_chat_jid text,
	thread_id text,
	edit_ts integer,
	forward_json text,
	reactions_json text,
	views integer not null default 0,
	forwards integer not null default 0,
	replies_count integer not null default 0,
	pinned integer not null default 0
);

create table if not exists last_successfully_completed_archive_update (
	last_successfully_completed_archive_update_id integer primary key check (last_successfully_completed_archive_update_id = 1),
	archive_message_count integer not null,
	archive_conversation_count integer not null,
	archive_folder_count integer not null,
	archive_source_path text not null,
	successfully_completed_at_unix_milliseconds integer not null
);
`

const indexSQL = `
create index if not exists idx_messages_chat_ts on messages(chat_jid, ts);
create index if not exists idx_messages_chat_msg on messages(chat_jid, msg_id);
create index if not exists idx_messages_ts on messages(ts);
create index if not exists idx_messages_sender on messages(sender_jid);

create virtual table if not exists messages_fts using fts5(text, chat, sender, media);
`
