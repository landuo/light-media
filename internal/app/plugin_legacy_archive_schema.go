package app

const subscriptionWordsSchema = `CREATE TABLE IF NOT EXISTS subscription_words(subscription_id TEXT PRIMARY KEY,sealed BLOB NOT NULL,updated_at TEXT NOT NULL);`

// Core plugin tables and the schema version marker. Historical tables with no
// remaining reader are not created any more; existing physical tables and rows
// stay untouched by a read-only schema open.
const pluginStoreCoreSchema = `CREATE TABLE IF NOT EXISTS recognition_words(id TEXT PRIMARY KEY CHECK(id='CustomIdentifiers'),revision INTEGER NOT NULL CHECK(revision>0),sealed BLOB NOT NULL,updated_at TEXT NOT NULL); CREATE TABLE IF NOT EXISTS plugin_storage_schema(version INTEGER PRIMARY KEY CHECK(version>0));
CREATE TABLE IF NOT EXISTS resource_metadata_settings(id TEXT PRIMARY KEY,revision INTEGER NOT NULL,sealed BLOB NOT NULL,updated_at TEXT NOT NULL);
` + subscriptionWordsSchema + `
CREATE TABLE IF NOT EXISTS plugin_installations(
 instance_id TEXT PRIMARY KEY,plugin_id TEXT NOT NULL,version TEXT NOT NULL,manifest_schema INTEGER NOT NULL,
 manifest BLOB NOT NULL,desired_enabled INTEGER NOT NULL DEFAULT 0,installed INTEGER NOT NULL DEFAULT 1,generation INTEGER NOT NULL DEFAULT 1,
 created_at TEXT NOT NULL,updated_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS plugin_values(
 instance_id TEXT NOT NULL,kind TEXT NOT NULL CHECK(kind IN ('config','data')),item_key TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK(revision>0),sealed BLOB NOT NULL,updated_at TEXT NOT NULL,
 PRIMARY KEY(instance_id,kind,item_key),FOREIGN KEY(instance_id) REFERENCES plugin_installations(instance_id));
CREATE TABLE IF NOT EXISTS plugin_migration_runs(
 id TEXT PRIMARY KEY,source_fingerprint TEXT NOT NULL,source_plugin_id TEXT NOT NULL,instance_id TEXT NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('planned','running','imported','failed')),error_code TEXT NOT NULL DEFAULT '',
 details BLOB NOT NULL,created_at TEXT NOT NULL,updated_at TEXT NOT NULL,
 UNIQUE(source_fingerprint,source_plugin_id,instance_id));
CREATE TABLE IF NOT EXISTS plugin_migration_receipts(
 source_fingerprint TEXT NOT NULL,source_plugin_id TEXT NOT NULL,instance_id TEXT NOT NULL,
 run_id TEXT NOT NULL UNIQUE,digest TEXT NOT NULL,imported_at TEXT NOT NULL,
 PRIMARY KEY(source_fingerprint,source_plugin_id,instance_id),
 FOREIGN KEY(run_id) REFERENCES plugin_migration_runs(id));
CREATE TABLE IF NOT EXISTS plugin_runs(
 id TEXT PRIMARY KEY,instance_id TEXT NOT NULL,version TEXT NOT NULL,generation INTEGER NOT NULL,
 config_revision INTEGER NOT NULL,action TEXT NOT NULL,state TEXT NOT NULL,
 input BLOB NOT NULL,result BLOB,error_code TEXT NOT NULL DEFAULT '',created_at TEXT NOT NULL,updated_at TEXT NOT NULL,
 FOREIGN KEY(instance_id) REFERENCES plugin_installations(instance_id));
CREATE INDEX IF NOT EXISTS plugin_runs_pending ON plugin_runs(state,created_at,id);
CREATE TABLE IF NOT EXISTS plugin_download_file_events(
 file_event_id TEXT PRIMARY KEY,instance_id TEXT NOT NULL,generation INTEGER NOT NULL,sealed BLOB NOT NULL);
INSERT OR IGNORE INTO plugin_storage_schema VALUES(1);`
