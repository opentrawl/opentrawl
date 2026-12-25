package archive

const schema = `
create table if not exists people (
  id text primary key,
  name text not null,
  sort_name text not null default '',
  aka_json text not null default '[]',
  tags_json text not null default '[]',
  accounts_json text not null default '{}',
  sources_json text not null default '{}',
  body text not null default '',
  person_relationship_or_context_description text not null default '',
  person_relationship_or_context_description_stated_date text not null default '',
  created_at text not null,
  updated_at text not null
);

create table if not exists contact_values (
  person_id text not null references people(id) on delete cascade,
  kind text not null check(kind in ('email', 'phone', 'address')),
  position integer not null,
  value text not null default '',
  label text not null default '',
  source text not null default '',
  primary_value integer not null default 0,
  primary key(person_id, kind, position)
);

create table if not exists source_contacts (
  source text not null,
  source_id text not null,
  person_id text not null references people(id) on delete cascade,
  contact_json text not null,
  updated_at text not null,
  primary key(source, source_id)
);

create table if not exists source_contact_group_overrides (
  source text not null,
  source_id text not null,
  person_id text not null references people(id) on delete cascade,
  primary key(source, source_id)
);

create table if not exists notes (
  id text primary key,
  person_id text not null references people(id) on delete cascade,
  occurred_at text not null,
  captured_at text not null,
  kind text not null default '',
  source text not null default '',
  account text not null default '',
  external_id text not null default '',
  direction text not null default '',
  confidence text not null default '',
  topics_json text not null default '[]',
  follow_up_at text not null default '',
  privacy text not null default '',
  body text not null default ''
);

create index if not exists idx_contact_values_person on contact_values(person_id, kind, position);
create index if not exists idx_source_contacts_person on source_contacts(person_id);
create index if not exists idx_notes_person on notes(person_id, occurred_at);

`
