// Package memory implements Jarvis's dedicated local SQLite memory store at
// .local/memory/jarvis-memory.sqlite. It is strictly separate from DevCouncil's
// .devcouncil/state.sqlite and stores only redacted UI hierarchies, selector
// reliability telemetry, run summaries, and control quirks.
package memory

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

const (
	// SchemaVersion is the current SQLite schema migration version.
	SchemaVersion = 2

	// DefaultDBRelPath is the relative path under the Jarvis product root.
	DefaultDBRelPath = ".local/memory/jarvis-memory.sqlite"

	// DefaultBusyTimeoutMS bounds SQLite lock waits under concurrent CLI calls.
	DefaultBusyTimeoutMS = 5000

	// DefaultMaxPages caps the SQLite file size (32768 * 4 KiB = 128 MiB).
	DefaultMaxPages = 32768

	// DefaultMaxRuns retains a bounded number of historical run rows while
	// supporting well beyond the 512-run in-memory App.runs cap.
	DefaultMaxRuns = 5000

	// DefaultMaxNodesPerApp caps stored structural UI node rows per application.
	DefaultMaxNodesPerApp = 20000

	// DefaultMaxQuirksPerApp caps stored quirk rows per application.
	DefaultMaxQuirksPerApp = 1000

	// DefaultQuirkTTL is the default decay horizon for auto-recorded quirks.
	DefaultQuirkTTL = 30 * 24 * time.Hour

	// maxQueryRows bounds any one list a caller can ask for.
	maxQueryRows = 500

	// timeLayout has a fixed width, so stored times compare as text.
	timeLayout = "2006-01-02T15:04:05.000000000Z07:00"

	// maxWriteFieldBytes bounds any single text column to reject accidental blobs.
	maxWriteFieldBytes = 8192
)

var (
	// ErrScreenshotRejected is returned when a write contains raw screenshot data.
	ErrScreenshotRejected = errors.New("memory store rejects raw screenshot payloads")
	// ErrSecretRejected is returned when a write contains a watched secret string.
	ErrSecretRejected = errors.New("memory store rejects watched secret values")
)

// WriteGuard validates text fields before any SQLite insert. Callers pass
// watched secret strings (sensitive inputs, credentials) so that even if a
// caller forgets to redact a field, the store refuses the write.
type WriteGuard struct {
	Watched []string
	Check   func(field, value string) error
}

// ValidateText rejects raw screenshot payloads or any watched secret substring.
func (g WriteGuard) ValidateText(field, value string) error {
	if value == "" {
		return nil
	}
	if len(value) > maxWriteFieldBytes {
		return fmt.Errorf("%w: field %s exceeds %d bytes", ErrScreenshotRejected, field, maxWriteFieldBytes)
	}
	lower := strings.ToLower(value)
	if strings.Contains(lower, "data:image/") ||
		strings.Contains(value, "iVBORw0KGgo") ||
		strings.Contains(value, "/9j/4AAQSkZJRg") ||
		strings.Contains(value, "\x89PNG\r\n\x1a\n") {
		return fmt.Errorf("%w: field %s contains image payload", ErrScreenshotRejected, field)
	}
	for _, w := range g.Watched {
		if w != "" && strings.Contains(value, w) {
			return fmt.Errorf("%w: field %s matched watched secret", ErrSecretRejected, field)
		}
	}
	if g.Check != nil {
		if err := g.Check(field, value); err != nil {
			return err
		}
	}
	return nil
}

// Store owns the SQLite connection for Jarvis's local memory database.
type Store struct {
	path string
	db   *sql.DB
	mu   sync.Mutex
}

// DBPath returns the canonical SQLite path under root.
func DBPath(root string) string {
	return filepath.Join(root, ".local", "memory", "jarvis-memory.sqlite")
}

// Open initializes (or opens) Jarvis's SQLite memory store under root.
func Open(root string) (*Store, error) {
	if strings.TrimSpace(root) == "" {
		return nil, errors.New("memory store root is required")
	}
	return OpenPath(DBPath(root))
}

// OpenPath opens a SQLite memory store at an explicit path, enabling WAL mode,
// busy timeouts, foreign keys, bounded page count, and schema migrations.
func OpenPath(path string) (*Store, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("memory store path is required")
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(absPath), 0700); err != nil {
		return nil, fmt.Errorf("create memory directory: %w", err)
	}
	if err := os.Chmod(filepath.Dir(absPath), 0700); err != nil {
		return nil, fmt.Errorf("restrict memory directory: %w", err)
	}
	// Create the file owner-only before SQLite does: it would use the umask, and
	// the WAL and shared-memory files copy the database file's mode.
	f, err := os.OpenFile(absPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, fmt.Errorf("create memory database: %w", err)
	}
	if err = errors.Join(f.Chmod(0600), f.Close()); err != nil {
		return nil, fmt.Errorf("restrict memory database: %w", err)
	}
	dsn := sqliteDSN(absPath)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open memory sqlite: %w", err)
	}
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(2)
	db.SetConnMaxLifetime(0)

	s := &Store{path: absPath, db: db}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.init(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func sqliteDSN(absPath string) string {
	path := sqliteURIPath(absPath)
	u := url.URL{Scheme: "file", Path: path, OmitHost: !strings.HasPrefix(path, "/")}
	q := url.Values{}
	q.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", DefaultBusyTimeoutMS))
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "synchronous(NORMAL)")
	q.Add("_pragma", "foreign_keys(ON)")
	q.Add("_pragma", "temp_store(MEMORY)")
	// Per connection, so the pool cannot hold one without the size cap. Purged
	// rows are overwritten instead of left in free pages.
	q.Add("_pragma", fmt.Sprintf("max_page_count(%d)", DefaultMaxPages))
	q.Add("_pragma", "secure_delete(ON)")
	// A deferred transaction that reads before it writes fails at once when
	// another process is writing; an immediate one waits for busy_timeout.
	q.Add("_txlock", "immediate")
	u.RawQuery = q.Encode()
	return u.String()
}

// sqliteURIPath spells an absolute path for a SQLite "file:" URI. The part after
// "file://" up to the next slash is a server name to SQLite, so a drive path
// needs a slash in front of it: file:///C:/x. url.URL escapes the characters
// that would end the path (?, #) or start an escape (%).
func sqliteURIPath(abs string) string {
	if strings.HasPrefix(abs, `\\?\`) {
		return abs // Windows reads this form only with its backslashes
	}
	path := filepath.ToSlash(abs)
	if len(path) >= 2 && path[1] == ':' {
		return "/" + path
	}
	return path
}

// Path returns the absolute path of the SQLite database file.
func (s *Store) Path() string { return s.path }

// Close closes the underlying SQLite connection pool.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// SchemaVersion returns the applied schema version recorded in SQLite.
func (s *Store) SchemaVersion(ctx context.Context) (int, error) {
	var v int
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&v); err != nil {
		return 0, err
	}
	return v, nil
}

func (s *Store) init(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin migration tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version    INTEGER PRIMARY KEY,
			applied_at TEXT NOT NULL
		);
	`); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}

	var current int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&current); err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}
	if current > SchemaVersion {
		return fmt.Errorf("memory store schema version %d is newer than supported version %d", current, SchemaVersion)
	}
	if current < 1 {
		if err := applyMigrationV1(ctx, tx); err != nil {
			return fmt.Errorf("apply migration v1: %w", err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO schema_migrations(version, applied_at) VALUES (1, ?)`,
			time.Now().UTC().Format(timeLayout),
		); err != nil {
			return fmt.Errorf("record migration v1: %w", err)
		}
	}
	if current < 2 {
		if err := applyMigrationV2(ctx, tx); err != nil {
			return fmt.Errorf("apply migration v2: %w", err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO schema_migrations(version, applied_at) VALUES (2, ?)`,
			time.Now().UTC().Format(timeLayout),
		); err != nil {
			return fmt.Errorf("record migration v2: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit migrations: %w", err)
	}
	_, _ = s.db.ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version = %d`, SchemaVersion))
	return nil
}

func applyMigrationV1(ctx context.Context, tx *sql.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS app_profiles (
			application    TEXT NOT NULL,
			tenant         TEXT NOT NULL,
			window_title   TEXT NOT NULL,
			policy_sha256  TEXT NOT NULL,
			platforms_json TEXT NOT NULL,
			updated_at     TEXT NOT NULL,
			PRIMARY KEY (application, tenant)
		);`,
		`CREATE TABLE IF NOT EXISTS runs (
			run_id              TEXT PRIMARY KEY,
			application         TEXT NOT NULL,
			tenant              TEXT NOT NULL,
			kind                TEXT NOT NULL,
			capability_id       TEXT NOT NULL DEFAULT '',
			capability_revision TEXT NOT NULL DEFAULT '',
			phase               TEXT NOT NULL DEFAULT '',
			outcome             TEXT NOT NULL DEFAULT '',
			finished            INTEGER NOT NULL DEFAULT 0,
			timed_out           INTEGER NOT NULL DEFAULT 0,
			error_text          TEXT NOT NULL DEFAULT '',
			operator            TEXT NOT NULL DEFAULT '',
			evidence_dir        TEXT NOT NULL DEFAULT '',
			frame_count         INTEGER NOT NULL DEFAULT 0,
			started_at          TEXT NOT NULL,
			finished_at         TEXT NOT NULL
		);`,
		`CREATE INDEX IF NOT EXISTS idx_runs_app_tenant_started
			ON runs (application, tenant, started_at DESC);`,
		`CREATE INDEX IF NOT EXISTS idx_runs_started
			ON runs (started_at DESC);`,
		`CREATE TABLE IF NOT EXISTS ui_nodes (
			id              INTEGER PRIMARY KEY AUTOINCREMENT,
			run_id          TEXT NOT NULL,
			application     TEXT NOT NULL,
			tenant          TEXT NOT NULL,
			observation_id  TEXT NOT NULL DEFAULT '',
			frame_prefix    TEXT NOT NULL DEFAULT '',
			node_id         TEXT NOT NULL DEFAULT '',
			role            TEXT NOT NULL DEFAULT '',
			name            TEXT NOT NULL DEFAULT '',
			identifier      TEXT NOT NULL DEFAULT '',
			ancestor_name   TEXT NOT NULL DEFAULT '',
			ui_path         TEXT NOT NULL DEFAULT '',
			enabled         INTEGER NOT NULL DEFAULT 0,
			editable        INTEGER NOT NULL DEFAULT 0,
			value_redacted  TEXT NOT NULL DEFAULT '',
			seen_at         TEXT NOT NULL
		);`,
		`CREATE INDEX IF NOT EXISTS idx_ui_nodes_app_tenant_path
			ON ui_nodes (application, tenant, ui_path);`,
		`CREATE INDEX IF NOT EXISTS idx_ui_nodes_run_obs
			ON ui_nodes (run_id, observation_id);`,
		`CREATE TABLE IF NOT EXISTS selector_stats (
			application       TEXT NOT NULL,
			tenant            TEXT NOT NULL,
			target            TEXT NOT NULL,
			strategy_index    INTEGER NOT NULL DEFAULT 0,
			hits              INTEGER NOT NULL DEFAULT 0,
			fallback_hits     INTEGER NOT NULL DEFAULT 0,
			failures          INTEGER NOT NULL DEFAULT 0,
			reliability_score REAL NOT NULL DEFAULT 0,
			last_run_id       TEXT NOT NULL DEFAULT '',
			last_seen_at      TEXT NOT NULL,
			PRIMARY KEY (application, tenant, target, strategy_index)
		);`,
		`CREATE INDEX IF NOT EXISTS idx_selector_stats_app_tenant_score
			ON selector_stats (application, tenant, reliability_score DESC, hits DESC);`,
		`CREATE TABLE IF NOT EXISTS app_quirks (
			id            INTEGER PRIMARY KEY AUTOINCREMENT,
			application   TEXT NOT NULL,
			tenant        TEXT NOT NULL,
			kind          TEXT NOT NULL DEFAULT 'quirk',
			cue           TEXT NOT NULL,
			description   TEXT NOT NULL,
			confidence    REAL NOT NULL DEFAULT 0.5,
			source_run_id TEXT NOT NULL DEFAULT '',
			created_at    TEXT NOT NULL,
			updated_at    TEXT NOT NULL,
			decay_at      TEXT NOT NULL
		);`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_app_quirks_unique_cue
			ON app_quirks (application, tenant, kind, cue);`,
		`CREATE INDEX IF NOT EXISTS idx_app_quirks_app_tenant_conf
			ON app_quirks (application, tenant, confidence DESC, updated_at DESC);`,
		`CREATE VIRTUAL TABLE IF NOT EXISTS app_quirks_fts USING fts5(
			cue,
			description,
			application,
			tenant,
			content='app_quirks',
			content_rowid='id'
		);`,
		`CREATE TRIGGER IF NOT EXISTS app_quirks_ai AFTER INSERT ON app_quirks BEGIN
			INSERT INTO app_quirks_fts(rowid, cue, description, application, tenant)
			VALUES (new.id, new.cue, new.description, new.application, new.tenant);
		END;`,
		`CREATE TRIGGER IF NOT EXISTS app_quirks_ad AFTER DELETE ON app_quirks BEGIN
			INSERT INTO app_quirks_fts(app_quirks_fts, rowid, cue, description, application, tenant)
			VALUES ('delete', old.id, old.cue, old.description, old.application, old.tenant);
		END;`,
		`CREATE TRIGGER IF NOT EXISTS app_quirks_au AFTER UPDATE ON app_quirks BEGIN
			INSERT INTO app_quirks_fts(app_quirks_fts, rowid, cue, description, application, tenant)
			VALUES ('delete', old.id, old.cue, old.description, old.application, old.tenant);
			INSERT INTO app_quirks_fts(rowid, cue, description, application, tenant)
			VALUES (new.id, new.cue, new.description, new.application, new.tenant);
		END;`,
	}
	for _, stmt := range stmts {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("exec %q: %w", stmt[:min(len(stmt), 60)], err)
		}
	}
	return nil
}

func applyMigrationV2(ctx context.Context, tx *sql.Tx) error {
	stmts := []string{
		`ALTER TABLE ui_nodes ADD COLUMN native_path TEXT NOT NULL DEFAULT '';`,
		`ALTER TABLE ui_nodes ADD COLUMN interactive INTEGER NOT NULL DEFAULT 0;`,
		`UPDATE ui_nodes SET interactive = 1
			WHERE editable = 1 OR LOWER(TRIM(role)) IN (
				'button', 'push_button', 'toggle_button', 'axbutton',
				'text_field', 'textfield', 'text_area', 'textarea', 'text_box', 'textbox',
				'password_text', 'password_field', 'edit', 'input', 'file_input',
				'search_field', 'searchbox', 'axtextfield', 'axtextarea', 'axsecuretextfield',
				'check_box', 'checkbox', 'axcheckbox',
				'radio_button', 'radio', 'axradiobutton',
				'combo_box', 'combobox', 'popup_menu', 'dropdown', 'select', 'axcombobox', 'axpopupbutton',
				'menu_item', 'menuitem', 'axmenuitem',
				'tab', 'page_tab', 'tab_item', 'axtab',
				'switch', 'toggle', 'axswitch',
				'link', 'hyperlink', 'axlink',
				'slider', 'spin_button', 'spinbutton', 'axslider', 'axincrementor',
				'list_item', 'listitem', 'tree_item', 'treeitem', 'option',
				'row', 'cell', 'gridcell', 'axrow', 'axcell'
			);`,
		`CREATE INDEX IF NOT EXISTS idx_ui_nodes_app_tenant_interactive
			ON ui_nodes (application, tenant, interactive, ui_path);`,
		`CREATE VIRTUAL TABLE IF NOT EXISTS ui_nodes_fts USING fts5(
			name,
			role,
			identifier,
			ancestor_name,
			ui_path,
			application,
			tenant,
			content='ui_nodes',
			content_rowid='id'
		);`,
		`CREATE TRIGGER IF NOT EXISTS ui_nodes_ai AFTER INSERT ON ui_nodes BEGIN
			INSERT INTO ui_nodes_fts(rowid, name, role, identifier, ancestor_name, ui_path, application, tenant)
			VALUES (new.id, new.name, new.role, new.identifier, new.ancestor_name, new.ui_path, new.application, new.tenant);
		END;`,
		`CREATE TRIGGER IF NOT EXISTS ui_nodes_ad AFTER DELETE ON ui_nodes BEGIN
			INSERT INTO ui_nodes_fts(ui_nodes_fts, rowid, name, role, identifier, ancestor_name, ui_path, application, tenant)
			VALUES ('delete', old.id, old.name, old.role, old.identifier, old.ancestor_name, old.ui_path, old.application, old.tenant);
		END;`,
		`CREATE TRIGGER IF NOT EXISTS ui_nodes_au AFTER UPDATE ON ui_nodes BEGIN
			INSERT INTO ui_nodes_fts(ui_nodes_fts, rowid, name, role, identifier, ancestor_name, ui_path, application, tenant)
			VALUES ('delete', old.id, old.name, old.role, old.identifier, old.ancestor_name, old.ui_path, old.application, old.tenant);
			INSERT INTO ui_nodes_fts(rowid, name, role, identifier, ancestor_name, ui_path, application, tenant)
			VALUES (new.id, new.name, new.role, new.identifier, new.ancestor_name, new.ui_path, new.application, new.tenant);
		END;`,
		`INSERT INTO ui_nodes_fts(ui_nodes_fts) VALUES ('rebuild');`,
	}
	for _, stmt := range stmts {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("exec %q: %w", stmt[:min(len(stmt), 60)], err)
		}
	}
	return nil
}

// Checkpoint flushes WAL frames into the main SQLite file (useful for tests
// and maintenance operations).
func (s *Store) Checkpoint(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
	return err
}
