package app

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
	_ "modernc.org/sqlite"
)

// supportedSchemaVersion is the newest on-disk schema this binary can open.
const supportedSchemaVersion = 3

type Store struct {
	backgroundWG             sync.WaitGroup
	backgroundCancel         context.CancelFunc
	catalogPageCache         catalogPageCache
	subscriptionDisplayCache atomic.Pointer[subscriptionDisplay]
	fileReferencesCache      atomic.Pointer[fileReferenceSnapshot]
	transferSearchReady      atomic.Bool
	pluginInstallationEpoch  atomic.Uint64
	RecoveredJobs            int64
	DB                       *sql.DB
	readDB                   *sql.DB
	bootstrapDB              *sql.DB
	key                      []byte
	lock                     *os.File
}

func OpenStore(dir string) (*Store, error) {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || dir == "/" {
		return nil, errors.New("use a specific absolute data directory")
	}
	if st, err := os.Lstat(dir); err == nil && st.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("data directory cannot be a symlink")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0700); err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(filepath.Join(dir, "instance.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		lock.Close()
		return nil, errors.New("data directory already used by another process")
	}
	fail := func(e error) (*Store, error) { lock.Close(); return nil, e }
	keyPath := filepath.Join(dir, "secret.key")
	if st, e := os.Lstat(keyPath); e == nil && !st.Mode().IsRegular() {
		return fail(errors.New("invalid application encryption key file"))
	}
	key, err := os.ReadFile(keyPath)
	if os.IsNotExist(err) {
		key = make([]byte, 32)
		if _, err = rand.Read(key); err != nil {
			return fail(err)
		}
		f, e := os.OpenFile(keyPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if e != nil {
			return fail(e)
		}
		_, err = f.Write(key)
		if err == nil {
			err = f.Sync()
		}
		f.Close()
		if err != nil {
			return fail(err)
		}
	} else if err != nil {
		return fail(err)
	}
	if len(key) != 32 {
		return fail(errors.New("invalid application encryption key"))
	}
	if err = os.Chmod(keyPath, 0600); err != nil {
		return fail(err)
	}
	dbPath := filepath.Join(dir, "light-media.db")
	if st, e := os.Lstat(dbPath); e == nil && !st.Mode().IsRegular() {
		return fail(errors.New("database must be a regular file"))
	}
	// mmap_size(0) keeps the 600 MB database file off the process address space.
	// A mapped file counts toward RSS as its pages are touched, which made a
	// long-running process look far heavier than its live heap (heap_alloc stayed
	// near 20 MB while RSS climbed past 180 MB). Python's sqlite3 — what MoviePilot
	// uses — does not map by default either.
	db, err := sql.Open("sqlite", dbPath+"?_pragma=mmap_size(0)&_pragma=busy_timeout(5000)&_pragma=cache_size(-1024)")
	if err != nil {
		return fail(err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	var versionTable int
	if err = db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='migrations'`).Scan(&versionTable); err != nil {
		db.Close()
		return fail(err)
	}
	if versionTable != 0 {
		var version int
		if err = db.QueryRow(`SELECT MAX(version) FROM migrations`).Scan(&version); err != nil || version < 1 || version > supportedSchemaVersion {
			db.Close()
			return fail(errors.New("database schema is not supported by this application version"))
		}
	}
	schema := `PRAGMA journal_mode=WAL; PRAGMA foreign_keys=ON; PRAGMA busy_timeout=5000; PRAGMA synchronous=FULL;
 CREATE TABLE IF NOT EXISTS migrations(version INTEGER PRIMARY KEY,applied_at TEXT NOT NULL);
 CREATE TABLE IF NOT EXISTS runtime_maintenance(key TEXT PRIMARY KEY,applied_at TEXT NOT NULL);
 CREATE TABLE IF NOT EXISTS priority_rule_revisions(section TEXT PRIMARY KEY,revision INTEGER NOT NULL);
 CREATE TABLE IF NOT EXISTS admin(id INTEGER PRIMARY KEY CHECK(id=1),username TEXT NOT NULL,password_hash BLOB NOT NULL);
 CREATE TABLE IF NOT EXISTS sessions(token_hash TEXT PRIMARY KEY,expires_at INTEGER NOT NULL);
 CREATE TABLE IF NOT EXISTS jobs(id TEXT PRIMARY KEY,workflow_id TEXT NOT NULL,kind TEXT NOT NULL,state TEXT NOT NULL,payload BLOB NOT NULL,attempt INTEGER NOT NULL DEFAULT 0,generation INTEGER NOT NULL DEFAULT 0,run_at INTEGER NOT NULL,lease_until INTEGER NOT NULL DEFAULT 0,error_code TEXT NOT NULL DEFAULT '',error_message TEXT NOT NULL DEFAULT '',created_at TEXT NOT NULL,updated_at TEXT NOT NULL);
 -- The former expression also ranked retry_wait and waiting_paused. SQLite
 -- keeps that obsolete expression when an index name is reused with IF NOT EXISTS.
 CREATE INDEX IF NOT EXISTS jobs_display_priority_v2 ON jobs((` + jobDisplayPriority + `),created_at DESC,id);
 DROP INDEX IF EXISTS jobs_display_priority;
 CREATE INDEX IF NOT EXISTS jobs_due ON jobs(state,run_at);
 CREATE INDEX IF NOT EXISTS jobs_retention ON jobs(state,updated_at) WHERE state IN ('succeeded','cancelled');
 CREATE INDEX IF NOT EXISTS jobs_subject ON jobs(kind,json_extract(payload,'$.id'),created_at);
 CREATE INDEX IF NOT EXISTS jobs_kind_created ON jobs(kind,created_at DESC);
 CREATE INDEX IF NOT EXISTS jobs_organize_parent ON jobs(json_extract(payload,'$._parent_job_id'),state) WHERE kind IN ('organize_file','import');
 CREATE INDEX IF NOT EXISTS jobs_pending_scrape_batch ON jobs(json_extract(payload,'$.original_scrape_batch')) WHERE ` + pendingScrapeJobs + `;
 -- Queue-lane partial indexes keep idle workers from scanning the historical
 -- import/subscription rows on every wakeup or SQL fallback attempt.
 CREATE INDEX IF NOT EXISTS jobs_local_queued ON jobs(run_at,created_at) WHERE state='queued' AND kind NOT IN ('subscription','import','lark_download','subscription_download','site_refresh','site_cookiecloud_sync');
 CREATE INDEX IF NOT EXISTS jobs_subscription_queued ON jobs(run_at,created_at) WHERE state='queued' AND kind='subscription';
 CREATE INDEX IF NOT EXISTS jobs_external_queued ON jobs(run_at,created_at) WHERE state='queued' AND kind IN ('site_refresh','site_cookiecloud_sync');
 CREATE INDEX IF NOT EXISTS jobs_import_queued ON jobs(created_at,id) WHERE state='queued' AND kind='import';
 CREATE INDEX IF NOT EXISTS jobs_import_queued_due ON jobs(run_at) WHERE state='queued' AND kind='import';
 CREATE TABLE IF NOT EXISTS events(seq INTEGER PRIMARY KEY AUTOINCREMENT,time TEXT NOT NULL,workflow_id TEXT NOT NULL,job_id TEXT NOT NULL,level TEXT NOT NULL,module TEXT NOT NULL,event TEXT NOT NULL,message TEXT NOT NULL);
 CREATE INDEX IF NOT EXISTS events_job ON events(job_id,seq);
 CREATE TABLE IF NOT EXISTS reservations(media_key TEXT NOT NULL,season INTEGER NOT NULL,episode INTEGER NOT NULL,intent_id TEXT NOT NULL,PRIMARY KEY(media_key,season,episode));
 CREATE INDEX IF NOT EXISTS reservations_intent ON reservations(intent_id);
 CREATE TABLE IF NOT EXISTS asset_slots(media_key TEXT NOT NULL,season INTEGER NOT NULL,episode INTEGER NOT NULL,asset_id TEXT NOT NULL,PRIMARY KEY(media_key,season,episode,asset_id));
 CREATE INDEX IF NOT EXISTS asset_slots_owner ON asset_slots(asset_id);
 CREATE TABLE IF NOT EXISTS site_usage(site_id TEXT NOT NULL,ts INTEGER NOT NULL);
 CREATE INDEX IF NOT EXISTS site_usage_window ON site_usage(site_id,ts);
 CREATE INDEX IF NOT EXISTS site_usage_expiry ON site_usage(ts);
 CREATE TABLE IF NOT EXISTS quota(site_id TEXT NOT NULL,day TEXT NOT NULL,used INTEGER NOT NULL,PRIMARY KEY(site_id,day));
 CREATE TABLE IF NOT EXISTS subscription_pack_misses(subscription_id TEXT NOT NULL,scope TEXT NOT NULL,site_id TEXT NOT NULL,resource_id TEXT NOT NULL,checked_at TEXT NOT NULL,PRIMARY KEY(subscription_id,scope,site_id,resource_id));
 CREATE INDEX IF NOT EXISTS subscription_pack_misses_checked ON subscription_pack_misses(checked_at);
 CREATE TABLE IF NOT EXISTS notification_read_state(id INTEGER PRIMARY KEY CHECK(id=1),read_through INTEGER NOT NULL DEFAULT 0);
 INSERT OR IGNORE INTO notification_read_state(id,read_through) VALUES(1,0);
 INSERT OR IGNORE INTO migrations VALUES(1,strftime('%Y-%m-%dT%H:%M:%fZ','now'));
 `
	// One-time index builds and migrations sort large tables. Use a larger
	// temporary cache only while opening; the steady-state writer stays at the
	// small memory budget configured above.
	if _, err = db.Exec(`PRAGMA temp_store=MEMORY; PRAGMA cache_size(-8192)`); err != nil {
		db.Close()
		return fail(fmt.Errorf("migration pragmas: %w", err))
	}
	if _, err = db.Exec(schema + recordDDL() + nativeSiteIdentitySchema + sourceAccountSchema + originalSubscriptionAliasSchema + originalTransferAliasSchema + transferHistoryMPSchema() + `DROP INDEX IF EXISTS library_asset_path; DROP INDEX IF EXISTS ix_message_read; DROP INDEX IF EXISTS notification_unread; DROP INDEX IF EXISTS library_asset_media; DROP INDEX IF EXISTS ix_subscribe_state; DROP INDEX IF EXISTS ix_subscribe_media_source; DROP INDEX IF EXISTS ix_downloadhistory_media_source; DROP INDEX IF EXISTS cache_entry_namespace;`); err != nil {
		db.Close()
		return fail(fmt.Errorf("schema: %w", err))
	}
	if err = migrateRecordsV2(context.Background(), db); err != nil {
		db.Close()
		return fail(fmt.Errorf("records migration: %w", err))
	}
	if err = migrateRecordsV3(context.Background(), db); err != nil {
		db.Close()
		return fail(fmt.Errorf("download receipt migration: %w", err))
	}
	// Decision details are not a MoviePilot table; they were an early local
	// addition. Drop the legacy table once so its multi-hundred-MB payload does
	// not remain as dead storage. The file still needs an offline VACUUM to
	// return freed pages to the filesystem.
	if _, err = runMaintenanceOnce(context.Background(), db, "drop_decision_log_v1", func() error {
		_, dropErr := db.Exec(`DROP TABLE IF EXISTS decision_log`)
		return dropErr
	}); err != nil {
		fmt.Fprintf(os.Stderr, "{\"level\":\"WARN\",\"event\":\"decision_log_drop_failed\",\"reason\":%q}\n", err.Error())
	}
	if _, err = runMaintenanceOnce(context.Background(), db, "deleted_directory_sources_v1", func() error {
		return migrateDeletedDirectorySources(context.Background(), db)
	}); err != nil {
		db.Close()
		return fail(fmt.Errorf("deleted directory source migration: %w", err))
	}
	// Subscribe aliases are allocated by a trigger on subscribe; re-run the
	// idempotent backfill so rows migrated from records also get their stable
	// numeric ID before any plugin call can observe them.
	if _, err = db.Exec(originalSubscriptionAliasSchema); err != nil {
		db.Close()
		return fail(fmt.Errorf("subscription alias backfill: %w", err))
	}
	// Best effort: a slot backfill must never keep the service from starting.
	// Both cleanups are one-time data migrations; keep them out of every later
	// startup because they scan the full asset and directory-file tables.
	if _, err = runMaintenanceOnce(context.Background(), db, "asset_slots_backfill_v1", func() error {
		return backfillAssetSlots(context.Background(), db)
	}); err != nil {
		fmt.Fprintf(os.Stderr, "{\"level\":\"WARN\",\"event\":\"asset_slot_backfill_failed\",\"reason\":%q}\n", err.Error())
	}
	var blurayDropped int
	if _, err = runMaintenanceOnce(context.Background(), db, "bluray_stream_observations_v1", func() error {
		var dropErr error
		blurayDropped, dropErr = dropBlurayStreamObservations(context.Background(), db)
		return dropErr
	}); err != nil {
		fmt.Fprintf(os.Stderr, "{\"level\":\"WARN\",\"event\":\"bluray_observation_drop_failed\",\"reason\":%q}\n", err.Error())
	} else if blurayDropped > 0 {
		fmt.Fprintf(os.Stderr, "{\"level\":\"INFO\",\"event\":\"bluray_observations_dropped\",\"count\":%d}\n", blurayDropped)
	}
	if _, err = runMaintenanceOnce(context.Background(), db, "failed_subscription_notifications_v2", func() error {
		return cleanupFailedSubscriptionNotifications(context.Background(), db)
	}); err != nil {
		fmt.Fprintf(os.Stderr, "{\"level\":\"WARN\",\"event\":\"failed_subscription_notification_cleanup_failed\",\"reason\":%q}\n", err.Error())
	}
	if dropped, dropErr := dropDeadReservations(context.Background(), db); dropErr != nil {
		fmt.Fprintf(os.Stderr, "{\"level\":\"WARN\",\"event\":\"dead_reservation_drop_failed\",\"reason\":%q}\n", dropErr.Error())
	} else if dropped > 0 {
		fmt.Fprintf(os.Stderr, "{\"level\":\"INFO\",\"event\":\"dead_reservations_dropped\",\"count\":%d}\n", dropped)
	}
	if err = migrateTransferHistoryMP(context.Background(), db); err != nil {
		db.Close()
		return fail(err)
	}
	if _, err = db.Exec(`PRAGMA temp_store=FILE; PRAGMA cache_size(-1024)`); err != nil {
		db.Close()
		return fail(fmt.Errorf("restore sqlite pragmas: %w", err))
	}
	searchReady := transferHistorySearchPrepared(db)
	if _, err = db.Exec(fileReferenceVersionSchema() + subscriptionWordsSchema + subscriptionDisplayVersionSchema() + navigationListVersionSchema()); err != nil {
		db.Close()
		return fail(err)
	}
	recovery, err := db.Exec(`UPDATE jobs SET state='queued',run_at=unixepoch(),generation=generation+1 WHERE state='running'`)
	if err != nil {
		db.Close()
		return fail(err)
	}
	recovered, _ := recovery.RowsAffected()
	_ = os.Chmod(filepath.Join(dir, "light-media.db"), 0600)
	// WAL readers do not wait for the organizer's single writer connection.
	// Keep writes serialized; configure every reader connection through its DSN.
	// modernc's page cache uses memory outside the Go heap. Bound it per
	// connection so concurrent history queries cannot multiply the old 2 MiB
	// budget; keep the same read concurrency for the UI and background tasks.
	readURL := url.URL{Scheme: "file", Path: dbPath}
	openReaders := func(count int, cache string) (*sql.DB, error) {
		params := url.Values{"mode": {"ro"}, "_pragma": {"busy_timeout(5000)", "query_only(ON)", "foreign_keys(ON)", "cache_size(" + cache + ")"}}
		readURL.RawQuery = params.Encode()
		pool, err := sql.Open("sqlite", readURL.String())
		if err != nil {
			return nil, err
		}
		pool.SetMaxOpenConns(count)
		pool.SetMaxIdleConns(count)
		pool.SetConnMaxIdleTime(2 * time.Minute)
		if err := pool.Ping(); err != nil {
			pool.Close()
			return nil, err
		}
		return pool, nil
	}
	readDB, err := openReaders(4, "-1024")
	if err != nil {
		db.Close()
		return fail(err)
	}
	// Session validation and initial settings must still be able to read while
	// long-running page requests and background jobs hold all ordinary readers.
	bootstrapDB, err := openReaders(1, "-256")
	if err != nil {
		readDB.Close()
		db.Close()
		return fail(err)
	}
	s := &Store{DB: db, readDB: readDB, bootstrapDB: bootstrapDB, key: key, lock: lock, RecoveredJobs: recovered}
	s.transferSearchReady.Store(searchReady)
	if !searchReady {
		var hasHistory int
		_ = db.QueryRow(`SELECT EXISTS(SELECT 1 FROM transferhistory)`).Scan(&hasHistory)
		if hasHistory == 0 {
			// Empty history is quick; populate the marker before returning so
			// fresh installs and tests start with the index ready.
			s.transferSearchReady.Store(prepareTransferHistorySearch(context.Background(), db))
		} else {
			// Existing history can be large. Serve requests through the LIKE
			// fallback while the trigram index is built in the background.
			ctx, cancel := context.WithCancel(context.Background())
			s.backgroundCancel = cancel
			s.backgroundWG.Add(1)
			go func() {
				defer s.backgroundWG.Done()
				s.transferSearchReady.Store(prepareTransferHistorySearch(ctx, db))
			}()
		}
	}
	return s, nil
}
func (s *Store) invalidatePluginInstallations() { s.pluginInstallationEpoch.Add(1) }

func (s *Store) bootstrapReader() *sql.DB {
	if s.bootstrapDB != nil {
		return s.bootstrapDB
	}
	return s.reader()
}
func (s *Store) reader() *sql.DB {
	if s.readDB != nil {
		return s.readDB
	}
	return s.DB
}
func (s *Store) Close() error {
	if s.backgroundCancel != nil {
		s.backgroundCancel()
		s.backgroundWG.Wait()
	}
	var readErr, bootstrapErr error
	if s.bootstrapDB != nil {
		bootstrapErr = s.bootstrapDB.Close()
	}
	if s.readDB != nil {
		readErr = s.readDB.Close()
	}
	err := s.DB.Close()
	if s.lock != nil {
		s.lock.Close()
	}
	return errors.Join(bootstrapErr, readErr, err)
}
func (s *Store) Seal(value any) ([]byte, error) {
	b, e := json.Marshal(value)
	if e != nil {
		return nil, e
	}
	block, e := aes.NewCipher(s.key)
	if e != nil {
		return nil, e
	}
	g, e := cipher.NewGCM(block)
	if e != nil {
		return nil, e
	}
	nonce := make([]byte, g.NonceSize())
	if _, e = rand.Read(nonce); e != nil {
		return nil, e
	}
	return g.Seal(nonce, nonce, b, []byte("light-media-config-v1")), nil
}
func (s *Store) Unseal(b []byte, dst any) error {
	block, e := aes.NewCipher(s.key)
	if e != nil {
		return e
	}
	g, e := cipher.NewGCM(block)
	if e != nil {
		return e
	}
	if len(b) < g.NonceSize() {
		return errors.New("configuration cannot be decrypted")
	}
	v, e := g.Open(nil, b[:g.NonceSize()], b[g.NonceSize():], []byte("light-media-config-v1"))
	if e != nil {
		return errors.New("configuration cannot be decrypted")
	}
	return json.Unmarshal(v, dst)
}
func id(prefix string) string {
	b := make([]byte, 18)
	if _, e := rand.Read(b); e != nil {
		panic(e)
	}
	return prefix + base64.RawURLEncoding.EncodeToString(b)
}
func now() string { return time.Now().UTC().Format(time.RFC3339Nano) }
func (s *Store) Put(ctx context.Context, kind, key string, value any) error {
	b, e := json.Marshal(value)
	if e != nil {
		return e
	}
	if kind == "import_meta" {
		// Once a completed plan is compacted there is no import_meta row. Keep
		// later history/retry adjustments in the same compressed history proof
		// instead of recreating a second long-lived metadata row.
		var exists int
		if qerr := s.reader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM import_meta WHERE id=?)`, key).Scan(&exists); qerr == nil && exists == 0 {
			if archived, aerr := archivedImportMetaRaw(ctx, s.reader(), key); aerr == nil && len(archived) >= 0 {
				if encoded, encErr := encodeImportMetaArchive(b); encErr == nil {
					if _, updateErr := s.DB.ExecContext(ctx, `UPDATE transferhistory
						SET src_fileitem=json_set(src_fileitem,'$.`+importMetaArchiveKey+`',?)
						WHERE json_extract(src_fileitem,'$.plan_id')=?`, encoded, key); updateErr == nil {
						return nil
					}
				}
			}
		}
	}
	if siteAccountSnapshotKind(kind) {
		b, e = s.sealSiteAccountSnapshot(kind, key, b)
		if e != nil {
			return e
		}
	}
	at := now()
	t, ok := recordTableFor(kind)
	if !ok {
		_, e = s.DB.ExecContext(ctx, `INSERT INTO plugin_record(kind,id,payload,updated_at) VALUES(?,?,?,?) ON CONFLICT(kind,id) DO UPDATE SET payload=excluded.payload,updated_at=excluded.updated_at`, kind, key, b, at)
		return e
	}
	return s.writeRecord(ctx, kind, func(q execer) error {
		if _, err := q.ExecContext(ctx, recordInsertSQL(kind, t), key, b, at); err != nil {
			return err
		}
		return recordChildren(ctx, q, kind, key, b, at)
	})
}

// Plans and publication receipts have indexed child rows. Publish both views
// together, including when a directory contains many members.
func (s *Store) writeRecord(ctx context.Context, kind string, write func(execer) error) error {
	if kind != "import_plan" && kind != "import_receipt" {
		return write(s.DB)
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := write(tx); err != nil {
		return err
	}
	return tx.Commit()
}
func (s *Store) Get(ctx context.Context, kind, key string, dst any) error {
	if kind == "cache" && len(key) <= 512 {
		return s.readCatalogCache(ctx, key, dst)
	}
	if kind == "import_meta" {
		var b []byte
		e := s.reader().QueryRowContext(ctx, `SELECT payload FROM import_meta WHERE id=?`, key).Scan(&b)
		if e == nil {
			return decodeImportMetaJSON(b, dst)
		}
		if !errors.Is(e, sql.ErrNoRows) {
			return fmt.Errorf("record %s/%s: %w", kind, key, e)
		}
		return s.getArchivedImportMeta(ctx, key, dst)
	}
	var b []byte
	t, ok := recordTableFor(kind)
	if !ok {
		e := s.reader().QueryRowContext(ctx, `SELECT payload FROM plugin_record WHERE kind=? AND id=?`, kind, key).Scan(&b)
		if e != nil {
			return e
		}
		return json.Unmarshal(b, dst)
	}
	e := s.reader().QueryRowContext(ctx, `SELECT payload FROM `+t.name+` WHERE `+recordKeyColumn(t)+`=?`, key).Scan(&b)
	if e != nil {
		return fmt.Errorf("record %s/%s: %w", kind, key, e)
	}
	if siteAccountSnapshotKind(kind) {
		return s.openSiteAccountSnapshot(kind, key, b, dst)
	}
	return json.Unmarshal(b, dst)
}
func (s *Store) Delete(ctx context.Context, kind, key string) error {
	t, ok := recordTableFor(kind)
	if !ok {
		_, e := s.DB.ExecContext(ctx, `DELETE FROM plugin_record WHERE kind=? AND id=?`, kind, key)
		return e
	}
	return s.writeRecord(ctx, kind, func(q execer) error {
		if _, err := q.ExecContext(ctx, `DELETE FROM `+t.name+` WHERE `+recordKeyColumn(t)+`=?`, key); err != nil {
			return err
		}
		return recordChildrenDelete(ctx, q, kind, key)
	})
}
func (s *Store) listRecordPayloads(ctx context.Context, query string, args ...any) ([]json.RawMessage, error) {
	rows, e := s.reader().QueryContext(ctx, query, args...)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []json.RawMessage{}
	for rows.Next() {
		var b []byte
		if e = rows.Scan(&b); e != nil {
			return nil, e
		}
		out = append(out, json.RawMessage(b))
	}
	return out, rows.Err()
}
func txPut(ctx context.Context, tx *sql.Tx, kind, key string, value any) error {
	b, e := json.Marshal(value)
	if e != nil {
		return e
	}
	at := now()
	t, ok := recordTableFor(kind)
	if !ok {
		_, e = tx.ExecContext(ctx, `INSERT INTO plugin_record(kind,id,payload,updated_at) VALUES(?,?,?,?) ON CONFLICT(kind,id) DO UPDATE SET payload=excluded.payload,updated_at=excluded.updated_at`, kind, key, b, at)
		return e
	}
	if _, e = tx.ExecContext(ctx, recordInsertSQL(kind, t), key, b, at); e != nil {
		return e
	}
	return recordChildren(ctx, tx, kind, key, b, at)
}
func (s *Store) Backup(ctx context.Context, dir string) (string, error) {
	if e := os.MkdirAll(dir, 0700); e != nil {
		return "", e
	}
	name := filepath.Join(dir, "light-media-"+time.Now().UTC().Format("20060102T150405")+"-"+id("")+".db")
	if strings.Contains(name, "'") {
		return "", errors.New("invalid backup directory")
	}
	if _, e := s.DB.ExecContext(ctx, `VACUUM INTO '`+strings.ReplaceAll(name, "'", "''")+`'`); e != nil {
		return "", e
	}
	_ = os.Chmod(name, 0600)
	return filepath.Base(name), nil
}
func (s *Store) Reserve(ctx context.Context, tx *sql.Tx, key string, season int, episodes []int, intent string) error {
	if len(episodes) == 0 {
		episodes = []int{0}
	}
	for _, ep := range episodes {
		var n int
		if e := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM asset_slots WHERE media_key=? AND season=? AND episode=?`, key, season, ep).Scan(&n); e != nil {
			return e
		}
		if n > 0 {
			return errors.New("target already exists in library")
		}
		if _, e := tx.ExecContext(ctx, `INSERT INTO reservations VALUES(?,?,?,?)`, key, season, ep, intent); e != nil {
			return fmt.Errorf("target already reserved by another download")
		}
	}
	return nil
}
