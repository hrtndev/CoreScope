// Package admindb owns the server's admin-account and session store.
//
// It is the ONE writable database in the whole system that the server
// (cmd/server) itself opens read-write. Unlike meshcore.db — which the
// server only ever opens mode=ro, per the invariant enforced by
// cmd/server/readonly_invariant_test.go — admin.db holds no mesh data at
// all, just admin accounts and login sessions, so the read-only
// invariant for meshcore.db is untouched. Living in its own module
// (rather than directly in cmd/server/*.go) also keeps the writer call
// site out of the files that invariant test scans.
package admindb

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/bcrypt"
	_ "modernc.org/sqlite"
)

// Role distinguishes admins who can manage the site from super-admins,
// who can additionally create new admin accounts.
type Role string

const (
	RoleAdmin      Role = "admin"
	RoleSuperAdmin Role = "super_admin"
)

// Valid reports whether r is a known role.
func (r Role) Valid() bool {
	return r == RoleAdmin || r == RoleSuperAdmin
}

// Admin is an admin account, never carrying its password hash outward.
type Admin struct {
	ID        int64
	Username  string
	Role      Role
	Disabled  bool
	CreatedAt time.Time
	CreatedBy *int64
}

// HashRegionDefinition is the operator-managed metadata for one MeshCore
// transport scope. GeometryJSON contains a validated GeoJSON Polygon or
// MultiPolygon; validation belongs to the HTTP boundary, while this package
// persists the exact JSON text.
type HashRegionDefinition struct {
	Name         string
	ParentName   string
	Description  string
	Color        string
	GeometryJSON string
}

// ErrInvalidCredentials is returned by Authenticate for any failure —
// unknown username, wrong password, or a disabled account — so callers
// never leak which case occurred (no username enumeration).
var ErrInvalidCredentials = errors.New("invalid username or password")

// ErrUsernameTaken is returned by CreateAdmin on a duplicate username.
var ErrUsernameTaken = errors.New("username already taken")

// ErrSessionInvalid is returned by ValidateSession for an unknown or
// expired session token.
var ErrSessionInvalid = errors.New("session invalid or expired")

// ErrPasswordTooShort is returned when a newly chosen password is under
// minPasswordLen.
var ErrPasswordTooShort = errors.New("password must be at least 8 characters")

// ErrPasswordTooLong is returned when a password exceeds bcrypt's
// 72-byte input limit. Rejecting it explicitly avoids accepting a value
// that bcrypt cannot represent safely.
var ErrPasswordTooLong = errors.New("password must be at most 72 bytes")

const (
	minPasswordLen   = 8
	maxPasswordBytes = 72
)

// sessionTTL is how long a session stays valid after its last use;
// ValidateSession slides this window forward on every successful check.
const sessionTTL = 24 * time.Hour

// bcryptCost is one step above bcrypt.DefaultCost (10). This is a
// low-traffic admin panel, not a consumer service hashing thousands of
// logins/sec, so the extra ~4x hashing time is free in practice and
// buys real brute-force margin. Safe to raise further later — bcrypt
// embeds its cost in the hash string itself, so existing hashes keep
// verifying correctly no matter what this constant changes to.
const bcryptCost = 12

// invalidCredentialHash makes an unknown-username failure perform the
// same deliberately expensive bcrypt operation as a wrong password. It
// is a hash of a fixed, non-secret value and exists only to prevent the
// database lookup result from becoming a username-enumeration timing
// signal. Keep its cost aligned with bcryptCost (enforced by a test).
const invalidCredentialHash = "$2a$12$D6YuKS5ry8/SJJEDvG4QbeHoDLgY5n50DYtuP4umv2EvpqAMFFSkC"

func validatePassword(password string) error {
	if utf8.RuneCountInString(password) < minPasswordLen {
		return ErrPasswordTooShort
	}
	if len(password) > maxPasswordBytes {
		return ErrPasswordTooLong
	}
	return nil
}

// Store wraps a read-write SQLite connection dedicated to admin.db.
type Store struct {
	db               *sql.DB
	path             string
	passwordComparer func([]byte, []byte) error
}

// setPasswordComparer configures a private per-store observation seam before
// the Store is used concurrently. Production stores always use real bcrypt.
func (s *Store) setPasswordComparer(compare func([]byte, []byte) error) {
	s.passwordComparer = compare
}

// ErrHashRegionDefinitionsChanged indicates that a conditional replacement
// lost an optimistic-concurrency race and must be retried from a fresh read.
var ErrHashRegionDefinitionsChanged = errors.New("hash region definitions changed concurrently")

// ErrHashRegionDefinitionConflict indicates that an editor save carried a
// stale hash-region save revision: some other writer published into
// hash_regions after the client loaded its list, so a blind full replace would
// silently erase work the editor never saw (the approve-then-stale-save race,
// finding 9). The save wrote nothing; reload and retry from fresh state.
var ErrHashRegionDefinitionConflict = errors.New("hash region definitions changed since this list was loaded")

// Open opens (creating if necessary) the admin database at path and
// ensures its schema exists. Safe to call repeatedly / idempotent.
func Open(path string) (*Store, error) {
	dsn := fmt.Sprintf("file:%s?_journal_mode=WAL&_busy_timeout=5000", path)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open admin db: %w", err)
	}
	db.SetMaxOpenConns(1) // SQLite single-writer; avoid SQLITE_BUSY under concurrent admin writes
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("ping admin db: %w", err)
	}
	if err := ensureSchema(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("ensure admin db schema: %w", err)
	}
	return &Store{db: db, path: path}, nil
}

// Close closes the underlying database connection.
func (s *Store) Close() error {
	return s.db.Close()
}

func ensureSchema(db *sql.DB) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS admins (
			id            INTEGER PRIMARY KEY AUTOINCREMENT,
			username      TEXT NOT NULL UNIQUE COLLATE NOCASE,
			password_hash TEXT NOT NULL,
			role          TEXT NOT NULL CHECK(role IN ('admin','super_admin')),
			disabled      INTEGER NOT NULL DEFAULT 0,
			created_at    TEXT NOT NULL,
			created_by    INTEGER
		)`,
		`CREATE TABLE IF NOT EXISTS admin_sessions (
			token_hash   TEXT PRIMARY KEY,
			admin_id     INTEGER NOT NULL REFERENCES admins(id),
			created_at   TEXT NOT NULL,
			expires_at   TEXT NOT NULL,
			last_seen_at TEXT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_admin_sessions_admin_id ON admin_sessions(admin_id)`,
		// hash_regions holds the MeshCore transport-scope names (e.g. "#eu")
		// the ingestor hashes into HMAC keys for scope-matching. Storing
		// these here — rather than in meshcore.db or config.json — means
		// cmd/server can CRUD them directly: it's the one process with a
		// writable handle onto admin.db, same as admin accounts above.
		`CREATE TABLE IF NOT EXISTS hash_regions (
			name          TEXT PRIMARY KEY,
			parent_name   TEXT NOT NULL DEFAULT '',
			description   TEXT NOT NULL DEFAULT '',
			color         TEXT NOT NULL DEFAULT '',
			geometry_json TEXT NOT NULL DEFAULT '',
			created_at    TEXT NOT NULL
		)`,
		// hash_region_proposals holds one row per proposal THREAD: the current
		// head candidate a visitor submitted (or an admin corrected last). The
		// permanent record lives in hash_region_proposal_events below; the head
		// exists only so the admin queue and the atomic approve path can read
		// the live candidate without replaying every event. Approved names are
		// never stored here - approval inserts into hash_regions above, which
		// is the only table the ingestor's ReadOnlyStore ever reads, so pending
		// and rejected proposals cannot classify a single packet.
		//
		// submission_key_hash is a SHA-256 digest of a client-supplied
		// idempotency token, never the token itself: it exists to make a
		// double-clicked submission reuse its existing thread instead of
		// minting a duplicate, and is not visitor identity. No IP address,
		// User-Agent, browser fingerprint, or raw upload bytes live here.
		`CREATE TABLE IF NOT EXISTS hash_region_proposals (
			id                 INTEGER PRIMARY KEY AUTOINCREMENT,
			name               TEXT NOT NULL,
			parent_name        TEXT NOT NULL DEFAULT '',
			note               TEXT NOT NULL DEFAULT '',
			geometry_json      TEXT NOT NULL,
			status             TEXT NOT NULL DEFAULT 'pending' CHECK(status IN ('pending','approved','rejected')),
			revision           INTEGER NOT NULL DEFAULT 1,
			note_redacted      INTEGER NOT NULL DEFAULT 0,
			submission_key_hash TEXT DEFAULT '',
			created_at         TEXT NOT NULL,
			updated_at         TEXT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_hash_region_proposals_status ON hash_region_proposals(status)`,
		`CREATE INDEX IF NOT EXISTS idx_hash_region_proposals_submission_key ON hash_region_proposals(submission_key_hash)`,
		// hash_region_proposal_events is APPEND-ONLY: every submission,
		// comment, correction, decision, reopening and redaction is one row
		// that is never edited or deleted, so review history stays permanent
		// with no time-based purge. Snapshot columns freeze the candidate as
		// that event saw it (original values and every revision), which is
		// what the admin review queue and the redaction tombstone read.
		// The note column means one thing per kind: the visitor's submitted
		// note, an admin comment body, a corrected candidate note, a rejection
		// reason, or a redaction reason. kind decides, so a single column never
		// needs two readings at once.
		`CREATE TABLE IF NOT EXISTS hash_region_proposal_events (
			id                 INTEGER PRIMARY KEY AUTOINCREMENT,
			proposal_id        INTEGER NOT NULL REFERENCES hash_region_proposals(id),
			revision           INTEGER NOT NULL,
			kind               TEXT NOT NULL CHECK(kind IN ('submitted','comment','revision','approve','reject','reopen','redaction')),
			actor_type         TEXT NOT NULL CHECK(actor_type IN ('visitor','admin')),
			actor_id           INTEGER NOT NULL DEFAULT 0,
			actor_username     TEXT NOT NULL DEFAULT '',
			note               TEXT NOT NULL DEFAULT '',
			redacted           INTEGER NOT NULL DEFAULT 0,
			redaction_target   INTEGER NOT NULL DEFAULT 0,
			name               TEXT NOT NULL DEFAULT '',
			parent_name        TEXT NOT NULL DEFAULT '',
			geometry_json      TEXT NOT NULL DEFAULT '',
			created_at         TEXT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_hash_region_proposal_events_proposal ON hash_region_proposal_events(proposal_id)`,
		// hash_regions_save_revision is the optimistic-concurrency token for
		// ordinary editor saves (finding 9). One row, bumped inside every
		// transaction that publishes into hash_regions — editor saves, merge
		// imports, bootstrap replaces and proposal approvals alike. The editor
		// GET returns the live token; a PUT carrying any other token was
		// composed from a list that predates some publish (exactly the
		// approve-then-stale-save interleaving) and is refused with a conflict
		// instead of silently erasing the just-approved region. A PUT with no
		// token keeps legacy blind-replace semantics for older callers.
		`CREATE TABLE IF NOT EXISTS hash_regions_save_revision (
			id       INTEGER PRIMARY KEY CHECK (id = 1),
			revision INTEGER NOT NULL
		)`,
		`INSERT OR IGNORE INTO hash_regions_save_revision (id, revision) VALUES (1, 1)`,
		// regions holds the IATA observer code -> friendly display name
		// map used by the region filter UI. Distinct from hash_regions
		// above — same word ("region"), unrelated concept. Only cmd/server
		// ever reads this (the ingestor has no use for display names), so
		// unlike hash_regions there's no ReadOnlyStore reader for it.
		`CREATE TABLE IF NOT EXISTS regions (
			code       TEXT PRIMARY KEY,
			name       TEXT NOT NULL,
			created_at TEXT NOT NULL
		)`,
	}
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			return fmt.Errorf("exec %q: %w", stmt, err)
		}
	}
	return ensureHashRegionDefinitionColumns(db)
}

// ensureHashRegionDefinitionColumns upgrades databases created before hash
// regions carried hierarchy and boundary metadata. SQLite lacks ADD COLUMN IF
// NOT EXISTS, so inspect the live schema before each idempotent ALTER.
func ensureHashRegionDefinitionColumns(db *sql.DB) error {
	rows, err := db.Query(`PRAGMA table_info(hash_regions)`)
	if err != nil {
		return fmt.Errorf("inspect hash_regions schema: %w", err)
	}
	columns := make(map[string]bool)
	for rows.Next() {
		var cid, notNull, primaryKey int
		var name, columnType string
		var defaultValue sql.NullString
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &primaryKey); err != nil {
			rows.Close()
			return fmt.Errorf("scan hash_regions schema: %w", err)
		}
		columns[name] = true
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close hash_regions schema rows: %w", err)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read hash_regions schema: %w", err)
	}

	for name, definition := range map[string]string{
		"parent_name":   `TEXT NOT NULL DEFAULT ''`,
		"description":   `TEXT NOT NULL DEFAULT ''`,
		"color":         `TEXT NOT NULL DEFAULT ''`,
		"geometry_json": `TEXT NOT NULL DEFAULT ''`,
	} {
		if columns[name] {
			continue
		}
		if _, err := db.Exec(fmt.Sprintf(`ALTER TABLE hash_regions ADD COLUMN %s %s`, name, definition)); err != nil {
			return fmt.Errorf("add hash_regions.%s: %w", name, err)
		}
	}
	return nil
}

// CreateAdmin hashes password and inserts a new admin account.
// createdBy is the ID of the super-admin who created it, or nil for the
// bootstrap account created by cmd/admin.
func (s *Store) CreateAdmin(username, password string, role Role, createdBy *int64) (*Admin, error) {
	username = strings.TrimSpace(username)
	if username == "" {
		return nil, errors.New("username is required")
	}
	if err := validatePassword(password); err != nil {
		return nil, err
	}
	if !role.Valid() {
		return nil, fmt.Errorf("invalid role %q", role)
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcryptCost)
	if err != nil {
		return nil, fmt.Errorf("hash password: %w", err)
	}
	now := time.Now().UTC()
	res, err := s.db.Exec(
		`INSERT INTO admins (username, password_hash, role, disabled, created_at, created_by) VALUES (?, ?, ?, 0, ?, ?)`,
		username, string(hash), string(role), now.Format(time.RFC3339), createdBy,
	)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint failed") {
			return nil, ErrUsernameTaken
		}
		return nil, fmt.Errorf("insert admin: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, fmt.Errorf("last insert id: %w", err)
	}
	return &Admin{ID: id, Username: username, Role: role, CreatedAt: now, CreatedBy: createdBy}, nil
}

// Authenticate verifies username/password and returns the matching
// account. Returns ErrInvalidCredentials for any failure — unknown
// user, wrong password, or a disabled account.
func (s *Store) Authenticate(username, password string) (*Admin, error) {
	compare := s.passwordComparer
	if compare == nil {
		compare = bcrypt.CompareHashAndPassword
	}
	row := s.db.QueryRow(
		`SELECT id, username, password_hash, role, disabled, created_at, created_by FROM admins WHERE username = ? COLLATE NOCASE`,
		strings.TrimSpace(username),
	)
	var (
		a         Admin
		hash      string
		disabled  int
		createdAt string
		createdBy sql.NullInt64
	)
	if err := row.Scan(&a.ID, &a.Username, &hash, &a.Role, &disabled, &createdAt, &createdBy); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// Deliberately discard the result: this comparison equalizes the
			// dominant work with the known-user wrong-password path.
			_ = compare([]byte(invalidCredentialHash), []byte(password))
			return nil, ErrInvalidCredentials
		}
		return nil, fmt.Errorf("query admin: %w", err)
	}
	if err := compare([]byte(hash), []byte(password)); err != nil {
		return nil, ErrInvalidCredentials
	}
	if disabled != 0 {
		return nil, ErrInvalidCredentials
	}
	a.Disabled = disabled != 0
	if t, err := time.Parse(time.RFC3339, createdAt); err == nil {
		a.CreatedAt = t
	}
	if createdBy.Valid {
		id := createdBy.Int64
		a.CreatedBy = &id
	}
	return &a, nil
}

// ChangePassword verifies oldPassword against adminID's stored hash,
// then replaces it with newPassword. The current password is always
// required, even when called on behalf of the account's own owner —
// a stolen or idle session cookie alone must not be enough to change
// (and thereby lock out) the account. Returns ErrInvalidCredentials if
// oldPassword doesn't match (never distinguishes that from "unknown
// admin", consistent with Authenticate), or a password-policy error if
// newPassword is outside the accepted length range.
func (s *Store) ChangePassword(adminID int64, oldPassword, newPassword string) error {
	if err := validatePassword(newPassword); err != nil {
		return err
	}
	var hash string
	if err := s.db.QueryRow(`SELECT password_hash FROM admins WHERE id = ?`, adminID).Scan(&hash); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrInvalidCredentials
		}
		return fmt.Errorf("query admin: %w", err)
	}
	if err := bcrypt.CompareHashAndPassword([]byte(hash), []byte(oldPassword)); err != nil {
		return ErrInvalidCredentials
	}
	newHash, err := bcrypt.GenerateFromPassword([]byte(newPassword), bcryptCost)
	if err != nil {
		return fmt.Errorf("hash password: %w", err)
	}
	if _, err := s.db.Exec(`UPDATE admins SET password_hash = ? WHERE id = ?`, string(newHash), adminID); err != nil {
		return fmt.Errorf("update password: %w", err)
	}
	return nil
}

// CreateSession issues a new random session token for adminID and
// returns the raw token (only its SHA-256 hash is persisted).
func (s *Store) CreateSession(adminID int64) (token string, expiresAt time.Time, err error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", time.Time{}, fmt.Errorf("generate session token: %w", err)
	}
	token = base64.RawURLEncoding.EncodeToString(raw)
	now := time.Now().UTC()
	expiresAt = now.Add(sessionTTL)
	_, err = s.db.Exec(
		`INSERT INTO admin_sessions (token_hash, admin_id, created_at, expires_at, last_seen_at) VALUES (?, ?, ?, ?, ?)`,
		hashToken(token), adminID, now.Format(time.RFC3339), expiresAt.Format(time.RFC3339), now.Format(time.RFC3339),
	)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("insert session: %w", err)
	}
	return token, expiresAt, nil
}

// ValidateSession looks up token and returns the associated admin if
// the session exists and has not expired. On success it slides the
// session's expiry forward by sessionTTL.
func (s *Store) ValidateSession(token string) (*Admin, error) {
	if token == "" {
		return nil, ErrSessionInvalid
	}
	th := hashToken(token)
	row := s.db.QueryRow(
		`SELECT a.id, a.username, a.role, a.disabled, a.created_at, a.created_by, s.expires_at
		 FROM admin_sessions s JOIN admins a ON a.id = s.admin_id
		 WHERE s.token_hash = ?`,
		th,
	)
	var (
		a         Admin
		disabled  int
		createdAt string
		createdBy sql.NullInt64
		expiresAt string
	)
	if err := row.Scan(&a.ID, &a.Username, &a.Role, &disabled, &createdAt, &createdBy, &expiresAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrSessionInvalid
		}
		return nil, fmt.Errorf("query session: %w", err)
	}
	exp, err := time.Parse(time.RFC3339, expiresAt)
	if err != nil || time.Now().UTC().After(exp) {
		return nil, ErrSessionInvalid
	}
	if disabled != 0 {
		return nil, ErrSessionInvalid
	}
	a.Disabled = disabled != 0
	if t, err := time.Parse(time.RFC3339, createdAt); err == nil {
		a.CreatedAt = t
	}
	if createdBy.Valid {
		id := createdBy.Int64
		a.CreatedBy = &id
	}

	now := time.Now().UTC()
	newExpiry := now.Add(sessionTTL).Format(time.RFC3339)
	if _, err := s.db.Exec(
		`UPDATE admin_sessions SET last_seen_at = ?, expires_at = ? WHERE token_hash = ?`,
		now.Format(time.RFC3339), newExpiry, th,
	); err != nil {
		return nil, fmt.Errorf("slide session expiry: %w", err)
	}

	return &a, nil
}

// DeleteSession removes a session (logout). Deleting an unknown token
// is a no-op, not an error.
func (s *Store) DeleteSession(token string) error {
	if token == "" {
		return nil
	}
	_, err := s.db.Exec(`DELETE FROM admin_sessions WHERE token_hash = ?`, hashToken(token))
	if err != nil {
		return fmt.Errorf("delete session: %w", err)
	}
	return nil
}

// DeleteOtherSessions removes every session belonging to adminID except
// the one matching keepToken (pass "" to remove all of them). Called
// after a password change so any other logged-in session — e.g. on a
// device that's since been lost, or if the old password had leaked —
// doesn't silently stay valid; the session making the change itself
// stays logged in.
func (s *Store) DeleteOtherSessions(adminID int64, keepToken string) error {
	keep := ""
	if keepToken != "" {
		keep = hashToken(keepToken)
	}
	_, err := s.db.Exec(`DELETE FROM admin_sessions WHERE admin_id = ? AND token_hash != ?`, adminID, keep)
	if err != nil {
		return fmt.Errorf("delete other sessions: %w", err)
	}
	return nil
}

// ListAdmins returns every admin account, ordered by creation time.
func (s *Store) ListAdmins() ([]*Admin, error) {
	rows, err := s.db.Query(`SELECT id, username, role, disabled, created_at, created_by FROM admins ORDER BY created_at ASC`)
	if err != nil {
		return nil, fmt.Errorf("query admins: %w", err)
	}
	defer rows.Close()

	var out []*Admin
	for rows.Next() {
		var (
			a         Admin
			disabled  int
			createdAt string
			createdBy sql.NullInt64
		)
		if err := rows.Scan(&a.ID, &a.Username, &a.Role, &disabled, &createdAt, &createdBy); err != nil {
			return nil, fmt.Errorf("scan admin: %w", err)
		}
		a.Disabled = disabled != 0
		if t, err := time.Parse(time.RFC3339, createdAt); err == nil {
			a.CreatedAt = t
		}
		if createdBy.Valid {
			id := createdBy.Int64
			a.CreatedBy = &id
		}
		out = append(out, &a)
	}
	return out, rows.Err()
}

// ListHashRegions returns every configured hash-region name, alphabetically.
func (s *Store) ListHashRegions() ([]string, error) {
	return listHashRegions(s.db)
}

// ListHashRegionDefinitions returns all configured scopes and their metadata,
// alphabetically by scope name.
func (s *Store) ListHashRegionDefinitions() ([]HashRegionDefinition, error) {
	return listHashRegionDefinitions(s.db)
}

// ListHashRegionDefinitionsWithRevision reads the definitions and their save
// revision from one SQLite snapshot. Reading them separately can pair an
// older list with a newer token, allowing the next save to erase a publish.
func (s *Store) ListHashRegionDefinitionsWithRevision() ([]HashRegionDefinition, int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, 0, fmt.Errorf("begin hash region definition snapshot: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // no-op if Commit succeeded

	definitions, err := listHashRegionDefinitions(tx)
	if err != nil {
		return nil, 0, err
	}
	revision, err := getHashRegionsSaveRevisionTx(tx)
	if err != nil {
		return nil, 0, err
	}
	if err := tx.Commit(); err != nil {
		return nil, 0, fmt.Errorf("close hash region definition snapshot: %w", err)
	}
	return definitions, revision, nil
}

// ReplaceHashRegionDefinitions atomically replaces the complete set of scope
// definitions and bumps the save revision. Callers validate names, parent
// relationships, and geometry. Test fixtures and bootstrap paths use this;
// editor saves use SaveHashRegionDefinitions with an expected revision.
func (s *Store) ReplaceHashRegionDefinitions(definitions []HashRegionDefinition) error {
	_, err := s.SaveHashRegionDefinitions(definitions, nil)
	return err
}

// CommitHashRegionDefinitions atomically replaces the complete set of scope
// definitions under an optimistic-concurrency token (finding 9). expectedRev
// is the save revision the client's edited list was composed from; if it does
// not match the live revision, some other writer published after that read —
// typically a proposal approval — and the save returns
// ErrHashRegionDefinitionConflict with nothing written, instead of erasing the
// concurrently published region while permanent history still says approved.
// On success the revision is bumped inside the same transaction, so every
// competing editor holding the old token conflicts too.
func (s *Store) CommitHashRegionDefinitions(definitions []HashRegionDefinition, expectedRev int64) error {
	_, err := s.SaveHashRegionDefinitions(definitions, &expectedRev)
	return err
}

// SaveHashRegionDefinitions replaces the complete set and returns the revision
// created by that transaction, not the revision of a later publish. A nil
// expectedRev preserves the legacy unconditional replacement behavior.
func (s *Store) SaveHashRegionDefinitions(definitions []HashRegionDefinition, expectedRev *int64) (int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, fmt.Errorf("begin hash region definition save: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // no-op if Commit succeeded

	if expectedRev != nil {
		liveRev, err := getHashRegionsSaveRevisionTx(tx)
		if err != nil {
			return 0, err
		}
		if liveRev != *expectedRev {
			return 0, ErrHashRegionDefinitionConflict
		}
	}
	if err := replaceHashRegionDefinitionsTx(tx, definitions); err != nil {
		return 0, err
	}
	if err := bumpHashRegionsSaveRevisionTx(tx); err != nil {
		return 0, err
	}
	revision, err := getHashRegionsSaveRevisionTx(tx)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit hash region definitions: %w", err)
	}
	return revision, nil
}

// GetHashRegionsSaveRevision returns the current save revision token for the
// hash_regions table. Use ListHashRegionDefinitionsWithRevision to pair a
// token with the corresponding definitions.
func (s *Store) GetHashRegionsSaveRevision() (int64, error) {
	return getHashRegionsSaveRevisionTx(s.db)
}

// queryRower and execer let the save-revision helpers run against either a
// connection or an in-flight transaction.
type queryRower interface {
	QueryRow(query string, args ...interface{}) *sql.Row
}

type execer interface {
	Exec(query string, args ...interface{}) (sql.Result, error)
}

func getHashRegionsSaveRevisionTx(q queryRower) (int64, error) {
	var revision int64
	if err := q.QueryRow(`SELECT revision FROM hash_regions_save_revision WHERE id = 1`).Scan(&revision); err != nil {
		return 0, fmt.Errorf("read hash regions save revision: %w", err)
	}
	return revision, nil
}

func bumpHashRegionsSaveRevisionTx(q execer) error {
	if _, err := q.Exec(`UPDATE hash_regions_save_revision SET revision = revision + 1 WHERE id = 1`); err != nil {
		return fmt.Errorf("bump hash regions save revision: %w", err)
	}
	return nil
}

type queryer interface {
	Query(query string, args ...interface{}) (*sql.Rows, error)
}

func listHashRegionDefinitions(q queryer) ([]HashRegionDefinition, error) {
	rows, err := q.Query(`
		SELECT name, parent_name, description, color, geometry_json
		FROM hash_regions
		ORDER BY name ASC`)
	if err != nil {
		return nil, fmt.Errorf("query hash region definitions: %w", err)
	}
	defer rows.Close()
	var out []HashRegionDefinition
	for rows.Next() {
		var definition HashRegionDefinition
		if err := rows.Scan(&definition.Name, &definition.ParentName, &definition.Description, &definition.Color, &definition.GeometryJSON); err != nil {
			return nil, fmt.Errorf("scan hash region definition: %w", err)
		}
		out = append(out, definition)
	}
	return out, rows.Err()
}

// ReplaceHashRegionDefinitionsIfUnchanged performs an optimistic, atomic
// replacement. It refuses to overwrite edits committed after the caller read
// expected, preventing a merge import from silently dropping concurrent work.
func (s *Store) ReplaceHashRegionDefinitionsIfUnchanged(definitions, expected []HashRegionDefinition) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // no-op if Commit succeeded

	current, err := listHashRegionDefinitions(tx)
	if err != nil {
		return err
	}
	if !hashRegionDefinitionsEqual(current, expected) {
		return ErrHashRegionDefinitionsChanged
	}
	if err := replaceHashRegionDefinitionsTx(tx, definitions); err != nil {
		return err
	}
	if err := bumpHashRegionsSaveRevisionTx(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit hash region definitions: %w", err)
	}
	return nil
}

func hashRegionDefinitionsEqual(left, right []HashRegionDefinition) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

func replaceHashRegionDefinitionsTx(tx *sql.Tx, definitions []HashRegionDefinition) error {
	if _, err := tx.Exec(`DELETE FROM hash_regions`); err != nil {
		return fmt.Errorf("clear hash_regions: %w", err)
	}
	now := time.Now().UTC().Format(time.RFC3339)
	for _, definition := range definitions {
		if _, err := tx.Exec(`
			INSERT INTO hash_regions (name, parent_name, description, color, geometry_json, created_at)
			VALUES (?, ?, ?, ?, ?, ?)`,
			definition.Name, definition.ParentName, definition.Description, definition.Color, definition.GeometryJSON, now,
		); err != nil {
			return fmt.Errorf("insert hash region definition %q: %w", definition.Name, err)
		}
	}
	return nil
}

// ReplaceHashRegions atomically replaces the full hash-region set with
// names — full-replace semantics, mirroring how the admin UI submits its
// complete edited list (same as PUT /api/admin/regions for IATA names).
// Callers are expected to have already normalized/deduped/validated names
// (see handleAdminPutHashRegions).
func (s *Store) ReplaceHashRegions(names []string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // no-op if Commit succeeded

	now := time.Now().UTC().Format(time.RFC3339)
	for _, name := range names {
		// Preserve metadata for names retained by the legacy name-only UI.
		if _, err := tx.Exec(`INSERT OR IGNORE INTO hash_regions (name, created_at) VALUES (?, ?)`, name, now); err != nil {
			return fmt.Errorf("insert hash_region %q: %w", name, err)
		}
	}
	if len(names) == 0 {
		if _, err := tx.Exec(`DELETE FROM hash_regions`); err != nil {
			return fmt.Errorf("clear hash_regions: %w", err)
		}
	} else {
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(names)), ",")
		args := make([]interface{}, len(names))
		for i, name := range names {
			args[i] = name
		}
		if _, err := tx.Exec(`DELETE FROM hash_regions WHERE name NOT IN (`+placeholders+`)`, args...); err != nil {
			return fmt.Errorf("remove stale hash_regions: %w", err)
		}
	}
	if _, err := tx.Exec(`
		UPDATE hash_regions
		SET parent_name = ''
		WHERE parent_name != ''
		  AND parent_name NOT IN (SELECT name FROM hash_regions)`); err != nil {
		return fmt.Errorf("clear stale hash region parents: %w", err)
	}
	if err := bumpHashRegionsSaveRevisionTx(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// ListRegions returns the configured IATA code -> display name map.
func (s *Store) ListRegions() (map[string]string, error) {
	rows, err := s.db.Query(`SELECT code, name FROM regions`)
	if err != nil {
		return nil, fmt.Errorf("query regions: %w", err)
	}
	defer rows.Close()

	out := make(map[string]string)
	for rows.Next() {
		var code, name string
		if err := rows.Scan(&code, &name); err != nil {
			return nil, fmt.Errorf("scan region: %w", err)
		}
		out[code] = name
	}
	return out, rows.Err()
}

// ReplaceRegions atomically replaces the full code -> display name map —
// full-replace semantics, mirroring how the admin UI submits its complete
// edited map. Callers are expected to have already normalized/validated
// entries (see handleAdminPutRegions).
func (s *Store) ReplaceRegions(regions map[string]string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // no-op if Commit succeeded

	if _, err := tx.Exec(`DELETE FROM regions`); err != nil {
		return fmt.Errorf("clear regions: %w", err)
	}
	now := time.Now().UTC().Format(time.RFC3339)
	for code, name := range regions {
		if _, err := tx.Exec(`INSERT INTO regions (code, name, created_at) VALUES (?, ?, ?)`, code, name, now); err != nil {
			return fmt.Errorf("insert region %q: %w", code, err)
		}
	}
	return tx.Commit()
}

// listHashRegions is shared by Store (read-write, cmd/server) and
// ReadOnlyStore (read-only, cmd/ingestor) so both query the same SQL.
func listHashRegions(db *sql.DB) ([]string, error) {
	rows, err := db.Query(`SELECT name FROM hash_regions ORDER BY name ASC`)
	if err != nil {
		return nil, fmt.Errorf("query hash_regions: %w", err)
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("scan hash_region: %w", err)
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

// ReadOnlyStore is a read-only handle onto admin.db for processes that
// only need to read admin-managed config, never write it — writes to
// admin.db are owned exclusively by cmd/server (mirrors the read-only
// invariant cmd/server itself enforces on meshcore.db, just inverted: here
// the ingestor is the reader, cmd/server is the sole writer). Used by the
// ingestor to poll hash_regions so admin-portal edits apply without a
// restart (see reloadRegionKeys in cmd/ingestor/main.go).
type ReadOnlyStore struct {
	db *sql.DB
}

// OpenReadOnly opens admin.db at path in SQLite mode=ro. Returns an error
// if the file doesn't exist yet (e.g. cmd/server hasn't created it on this
// volume yet) — callers on a retry loop should treat that as transient.
func OpenReadOnly(path string) (*ReadOnlyStore, error) {
	dsn := fmt.Sprintf("file:%s?mode=ro&_journal_mode=WAL&_busy_timeout=5000", path)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open admin db read-only: %w", err)
	}
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("ping admin db read-only: %w", err)
	}
	return &ReadOnlyStore{db: db}, nil
}

// Close closes the underlying database connection.
func (s *ReadOnlyStore) Close() error {
	return s.db.Close()
}

// ListHashRegions returns every configured hash-region name, alphabetically.
func (s *ReadOnlyStore) ListHashRegions() ([]string, error) {
	return listHashRegions(s.db)
}

// ---------------------------------------------------------------------------
// Visitor-proposed hash regions (issue PRO-1427 /
// docs/proposals/public-region-submissions.md). Any public visitor may propose
// a NEW named hash region by upload or paste; the HTTP boundary (slice 2)
// validates name/parent/geometry with the canonical hash-region validators and
// then hands the already-canonical candidate to RecordHashRegionProposal.
// Nothing in this layer is public and nothing in this layer can classify a
// packet: the ingestor only ever reads hash_regions, and the ONLY thing that
// puts a name into hash_regions is ApproveHashRegionProposal, which re-checks
// the then-current approved set and parent in the same transaction that inserts
// the definition and appends the approval event.
//
// Every proposal mutation appends exactly one hash_region_proposal_events row
// and never edits or deletes a history row, so decisions, corrections,
// comments, reopenings and redactions stay permanent and attributable.
// ---------------------------------------------------------------------------

// HashRegionProposal is the current head of one proposal thread: the live
// candidate plus its status. Decisions live in the event stream, not here.
type HashRegionProposal struct {
	ProposalID   int64
	Revision     int64
	ProposalName string
	ParentName   string
	Note         string
	GeometryJSON string
	Status       string
	NoteRedacted bool
	SubmittedAt  time.Time
	UpdatedAt    time.Time
}

// ProposalEvent is one append-only row of proposal history: the attributed
// action itself plus the candidate snapshot as that action saw it, so review
// can show the original submission, every correction, and every comment.
type ProposalEvent struct {
	ProposalEventID      int64
	ProposalID           int64
	Revision             int64
	Kind                 string
	ActorType            string
	ActorID              int64
	ActorLabel           string
	Note                 string
	Redacted             bool
	RedactionTargetID    int64
	SnapshotName         string
	SnapshotParentName   string
	SnapshotGeometryJSON string
	OccurredAt           time.Time
}

const (
	proposalStatusPending  = "pending"
	proposalStatusApproved = "approved"
	proposalStatusRejected = "rejected"

	proposalKindSubmitted = "submitted"
	proposalKindComment   = "comment"
	proposalKindRevision  = "revision"
	proposalKindApprove   = "approve"
	proposalKindReject    = "reject"
	proposalKindReopen    = "reopen"
	proposalKindRedaction = "redaction"

	proposalActorVisitor = "visitor"
	proposalActorAdmin   = "admin"
)

// Storage-side caps. The HTTP boundary enforces the same limits for
// request bytes and geometry WORK (slice 2 reuses the canonical validators);
// repeating the field caps here keeps a hand-built Store call from writing an
// unbounded free-text value into admin.db, which backup/restore and the admin
// queue display page both have to stay inside.
const (
	proposalMaxNoteRunes      = 2000
	proposalMaxCommentRunes   = 2000
	proposalMaxReasonRunes    = 2000
	proposalMaxGeometryBytes  = 256 * 1024
	proposalMaxPendingThreads = 200
	proposalMaxEventsPage     = 200
	proposalMaxQueuePage      = 200
	// proposalMaxNameRunes and proposalMaxApprovedRegions mirror the canonical
	// hash-region rules the admin editor enforces in cmd/server (routes.go
	// maxHashRegionNameLen / maxHashRegionEntries). Names are additionally
	// normalized to the '#' spelling before any check or write, so a moderation
	// correction can never store or publish an unnormalized name.
	proposalMaxNameRunes       = 64
	proposalMaxApprovedRegions = 100
)

// normalizeProposalRegionName applies the canonical '#' prefix rule to a
// proposal/correction name. It is the same single rule the ordinary editor's
// normalizeHashRegionName uses; keeping it here means every writer of the
// hash_regions table — public submission, admin correction and approval —
// funnels through identical spelling before uniqueness or capacity is judged.
func normalizeProposalRegionName(raw string) string {
	name := strings.TrimSpace(raw)
	if name == "" {
		return ""
	}
	if !strings.HasPrefix(name, "#") {
		name = "#" + name
	}
	return name
}

// ErrProposalMissing is returned for a proposal thread that does not exist.
var ErrProposalMissing = errors.New("hash region proposal is not present")

// ErrProposalNameTaken is returned when a proposed name is already used by an
// approved region or by another still-pending proposal. Names that were only
// ever rejected stay available, so a visitor can retry a rejected name.
var ErrProposalNameTaken = errors.New("name already used by an approved or pending hash region")

// ErrProposalStaleRevision is the concurrent-edit conflict (HTTP 409 style):
// the caller's expected revision is no longer the head, so their edit would
// otherwise silently overwrite another administrator's work.
var ErrProposalStaleRevision = errors.New("proposal candidate changed concurrently")

// ErrProposalAlreadyDecided refuses a second approve/reject on a thread that
// already carries a decision, which is what keeps approve-once from inserting
// a second definition.
var ErrProposalAlreadyDecided = errors.New("hash region proposal already carries a decision")

// ErrProposalReasonRequired enforces the product rule that a rejection always
// carries an administrator-written reason in the permanent history.
var ErrProposalReasonRequired = errors.New("rejection requires an administrator-written reason")

// ErrProposalLimitReached is returned when the pending-proposal capacity is
// reached; anonymous visitors cannot stack the queue without bound.
var ErrProposalLimitReached = errors.New("pending hash region proposal capacity reached")

// ErrProposalApprovedLimitReached is returned when approving would publish
// beyond the canonical approved-region capacity; like the editor's entry cap,
// it refuses the publish instead of silently exceeding the ingestor's budget.
var ErrProposalApprovedLimitReached = errors.New("approved hash region capacity reached")

// ErrProposalParentUnapproved is returned at approval time when the selected
// parent is no longer an approved region (an intervening admin change), so the
// child is never published against a missing parent.
var ErrProposalParentUnapproved = errors.New("proposal parent is no longer an approved hash region")

// ErrProposalRetryUnverifiable avoids comparing a note that was redacted.
var ErrProposalRetryUnverifiable = errors.New("could not verify this retry; no new proposal was created")

// ErrProposalRedactionTargetMissing is returned when a redaction names a
// record that is not there (or is already redacted and holds nothing to mask).
var ErrProposalRedactionTargetMissing = errors.New("redaction target is not present")

// proposalHeadColumns is shared by every head read so the queue, the single
// thread read, and the atomic approve path all see the same field order.
const proposalHeadColumns = "id, name, parent_name, note, geometry_json, status, revision, note_redacted, created_at, updated_at"

// proposalEventColumns is shared by every history read.
const proposalEventColumns = "id, proposal_id, revision, kind, actor_type, actor_id, actor_username, note, redacted, redaction_target, name, parent_name, geometry_json, created_at"

// insertProposalEventTx appends exactly one history row inside the caller's
// transaction, so a decision and its event are always visible (or absent)
// together. Rows are appended, never edited: the one exception is
// RedactHashRegionProposalEvent, which masks content columns on a named row
// and appends this kind of row to say that it did.
//
// snapshot* freeze the candidate as this action saw it, which is how review
// shows the original submission plus every correction.
func insertProposalEventTx(
	tx *sql.Tx,
	proposalID int64,
	revision int64,
	kind string,
	actorType string,
	actorID int64,
	actorLabel string,
	note string,
	redactionTargetID int64,
	snapshotName string,
	snapshotParentName string,
	snapshotGeometryJSON string,
	createdAt string,
) error {
	_, err := tx.Exec(
		"INSERT INTO hash_region_proposal_events (proposal_id, revision, kind, actor_type, actor_id, actor_username, note, redacted, redaction_target, name, parent_name, geometry_json, created_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)",
		proposalID,
		revision,
		kind,
		actorType,
		actorID,
		actorLabel,
		note,
		0,
		redactionTargetID,
		snapshotName,
		snapshotParentName,
		snapshotGeometryJSON,
		createdAt,
	)
	return err
}

// decodeProposalHead maps one row of proposalHeadColumns onto the model type.
// Every head read funnels through here so the queue, the single-thread read,
// and the atomic approve path cannot drift apart.
func decodeProposalHead(
	proposalID int64,
	proposalName string,
	parentName string,
	note string,
	geometryJSON string,
	status string,
	revision int64,
	redactedFlag int,
	submittedText string,
	updatedText string,
) (HashRegionProposal, error) {
	if len(geometryJSON) == 0 {
		return HashRegionProposal{}, fmt.Errorf("proposal %d has no stored geometry", proposalID)
	}
	return HashRegionProposal{
		ProposalID:   proposalID,
		Revision:     revision,
		ProposalName: proposalName,
		ParentName:   parentName,
		Note:         note,
		GeometryJSON: geometryJSON,
		Status:       status,
		NoteRedacted: redactedFlag != 0,
		SubmittedAt:  proposalTimestamp(submittedText),
		UpdatedAt:    proposalTimestamp(updatedText),
	}, nil
}

// decodeProposalEvent maps one row of proposalEventColumns onto the model type.
func decodeProposalEvent(
	eventID int64,
	proposalID int64,
	revision int64,
	kind string,
	actorType string,
	actorID int64,
	actorLabel string,
	note string,
	redactedFlag int,
	redactionTargetID int64,
	snapshotName string,
	snapshotParentName string,
	snapshotGeometryJSON string,
	occurredText string,
) ProposalEvent {
	return ProposalEvent{
		ProposalEventID:      eventID,
		ProposalID:           proposalID,
		Revision:             revision,
		Kind:                 kind,
		ActorType:            actorType,
		ActorID:              actorID,
		ActorLabel:           actorLabel,
		Note:                 note,
		Redacted:             redactedFlag != 0,
		RedactionTargetID:    redactionTargetID,
		SnapshotName:         snapshotName,
		SnapshotParentName:   snapshotParentName,
		SnapshotGeometryJSON: snapshotGeometryJSON,
		OccurredAt:           proposalTimestamp(occurredText),
	}
}

// proposalTimestamp converts persisted RFC3339 text back into a time. A
// corrupt value leaves the zero time rather than failing the read: the rest of
// the row is still the truth the admin queue needs to show.
func proposalTimestamp(raw string) time.Time {
	moment, _ := time.Parse(time.RFC3339, raw)
	return moment
}

// proposalNowText is the single timestamp format every proposal write uses.
func proposalNowText() string {
	return time.Now().UTC().Format(time.RFC3339)
}

// proposalNameApprovedTx reports whether name is already taken by an APPROVED
// region. Name uniqueness is checked against hash_regions (the published set)
// and separately against pending threads, because the two tables answer
// different questions and both refusals carry different meanings upstream.
func proposalNameApprovedTx(tx *sql.Tx, name string) (bool, error) {
	var count int
	query := "SELECT COUNT(name) FROM hash_regions WHERE name = ?"
	if err := tx.QueryRow(query, name).Scan(&count); err != nil {
		return false, fmt.Errorf("count approved region names: %w", err)
	}
	return count > 0, nil
}

// pendingProposalWithNameTx returns the id of a pending thread already
// carrying this name (ignoring ignoreID, pass 0 to honour every thread), or
// 0 when none does. Zero is never a real id: AUTOINCREMENT ids start at 1.
func pendingProposalWithNameTx(tx *sql.Tx, name string, ignoreID int64) (int64, error) {
	var found int64
	query := "SELECT COALESCE(MAX(id), 0) FROM hash_region_proposals WHERE status = 'pending' AND name = ? AND id != ?"
	if err := tx.QueryRow(query, name, ignoreID).Scan(&found); err != nil {
		return 0, fmt.Errorf("look up pending proposal name: %w", err)
	}
	return found, nil
}

// proposalSubmissionSnapshot is the STABLE acknowledgement a visitor's
// submission key + payload pair entitles them to: the thread id and the
// candidate exactly as it was FIRST submitted. It is read from the immutable
// append-only 'submitted' event, never from the mutable live head, so a
// private admin rename/reparent/revision afterwards can never leak through a
// public replay (finding 1).
type proposalSubmissionSnapshot struct {
	proposalID int64
	name       string
	parentName string
	note       string
	geometry   string
	submitted  string
}

// submittedSnapshotWithKeyTx returns the earliest 'submitted' event whose
// snapshot payload byte-matches this visitor's candidate under the given
// hashed submission token, or nil when no thread was ever acknowledged to
// that key with exactly that payload. The match is bound to the immutable
// submitted record (finding 1): a private admin correction moves the live
// head but never rewrites this event, so replaying the ORIGINAL payload and
// key keeps returning the same stable acknowledgement; an EDITED candidate
// reusing a stale client key never matches and falls through to the normal
// name/capacity path instead of being silently acknowledged as some other
// thread that merely shares the key.
func submittedSnapshotWithKeyTx(tx *sql.Tx, keyHash, regionName, parent, noteText, geometryText string) (*proposalSubmissionSnapshot, error) {
	query := `SELECT e.proposal_id, e.name, e.parent_name, e.note, e.geometry_json, e.created_at
		FROM hash_region_proposal_events e
		JOIN hash_region_proposals p ON p.id = e.proposal_id
		WHERE e.kind = 'submitted' AND e.redacted = 0 AND p.submission_key_hash = ?
		  AND e.name = ? AND e.parent_name = ? AND e.note = ? AND e.geometry_json = ?
		ORDER BY e.id ASC LIMIT 1`
	var snap proposalSubmissionSnapshot
	scanErr := tx.QueryRow(query, keyHash, regionName, parent, noteText, geometryText).
		Scan(&snap.proposalID, &snap.name, &snap.parentName, &snap.note, &snap.geometry, &snap.submitted)
	if scanErr == sql.ErrNoRows {
		return nil, nil
	}
	if scanErr != nil {
		return nil, fmt.Errorf("look up submitted acknowledgement for token: %w", scanErr)
	}
	return &snap, nil
}

// submissionAckFromSnapshot rebuilds the visitor-visible acknowledgement of a
// stored submission from its immutable snapshot. The head row only needs to
// still exist (proposal history is permanent and never auto-deleted); its
// mutable columns are deliberately NOT consulted, which is what keeps the
// public replay answer stable across private moderation.
func submissionAckFromSnapshot(snap proposalSubmissionSnapshot) HashRegionProposal {
	return HashRegionProposal{
		ProposalID:   snap.proposalID,
		Revision:     1,
		ProposalName: snap.name,
		ParentName:   snap.parentName,
		Note:         snap.note,
		GeometryJSON: snap.geometry,
		Status:       proposalStatusPending,
		SubmittedAt:  proposalTimestamp(snap.submitted),
		UpdatedAt:    proposalTimestamp(snap.submitted),
	}
}

// submissionKeyStillOwnedByTx reports whether the given thread still answers
// to this hashed submission token. A visitor who edits their candidate and
// reuses the stale client key mints a NEW thread that shares the same token
// — that is the same session rotating its own payload, not a new visitor
// taking over the key, so every thread this token created still acknowledges
// it. A thread created under a DIFFERENT token can never answer to this one:
// its rows carry their own digest, so an old session whose payload happens to
// byte-match another session's submission is never acknowledged as that one.
func submissionKeyStillOwnedByTx(tx *sql.Tx, proposalID int64, keyHash string) (bool, error) {
	var matches int64
	err := tx.QueryRow(
		"SELECT COUNT(*) FROM hash_region_proposals WHERE submission_key_hash = ? AND id = ?",
		keyHash, proposalID,
	).Scan(&matches)
	if err != nil {
		return false, fmt.Errorf("look up submission token ownership: %w", err)
	}
	return matches > 0, nil
}

// countPendingProposalsTx counts pending threads inside a transaction, so the
// capacity gate and the insert it protects are decided against the same
// instant of the record.
func countPendingProposalsTx(tx *sql.Tx) (int64, error) {
	var count int64
	if err := tx.QueryRow("SELECT COUNT(id) FROM hash_region_proposals WHERE status = 'pending'").Scan(&count); err != nil {
		return 0, fmt.Errorf("count pending proposals: %w", err)
	}
	return count, nil
}

// countApprovedRegionsTx counts the live approved set inside a transaction, so
// the approval capacity gate is judged against the same snapshot that publishes.
func countApprovedRegionsTx(tx *sql.Tx) (int64, error) {
	var count int64
	if err := tx.QueryRow("SELECT COUNT(name) FROM hash_regions").Scan(&count); err != nil {
		return 0, fmt.Errorf("count approved hash regions: %w", err)
	}
	return count, nil
}

// readProposalTx reads one head inside a transaction. Every guarded write
// starts here so the guard and the write it guards are decided against the
// same instant of the record.
func readProposalTx(tx *sql.Tx, proposalID int64) (HashRegionProposal, error) {
	var (
		threadID     int64
		regionName   string
		parentName   string
		noteText     string
		geometryText string
		statusText   string
		revision     int64
		redactedFlag int
		createdText  string
		updatedText  string
	)
	headSQL := "SELECT " + proposalHeadColumns + " FROM hash_region_proposals WHERE id = ?"
	scanErr := tx.QueryRow(headSQL, proposalID).Scan(
		&threadID, &regionName, &parentName, &noteText, &geometryText,
		&statusText, &revision, &redactedFlag, &createdText, &updatedText,
	)
	if scanErr != nil {
		if errors.Is(scanErr, sql.ErrNoRows) {
			return HashRegionProposal{}, ErrProposalMissing
		}
		return HashRegionProposal{}, fmt.Errorf("read proposal head: %w", scanErr)
	}
	return decodeProposalHead(threadID, regionName, parentName, noteText, geometryText, statusText, revision, redactedFlag, createdText, updatedText)
}

// readProposalDB is the ungarded read for GetHashRegionProposal.
func readProposalDB(db *sql.DB, proposalID int64) (HashRegionProposal, error) {
	var (
		threadID     int64
		regionName   string
		parentName   string
		noteText     string
		geometryText string
		statusText   string
		revision     int64
		redactedFlag int
		createdText  string
		updatedText  string
	)
	headSQL := "SELECT " + proposalHeadColumns + " FROM hash_region_proposals WHERE id = ?"
	scanErr := db.QueryRow(headSQL, proposalID).Scan(
		&threadID, &regionName, &parentName, &noteText, &geometryText,
		&statusText, &revision, &redactedFlag, &createdText, &updatedText,
	)
	if scanErr != nil {
		if errors.Is(scanErr, sql.ErrNoRows) {
			return HashRegionProposal{}, ErrProposalMissing
		}
		return HashRegionProposal{}, fmt.Errorf("read proposal head: %w", scanErr)
	}
	return decodeProposalHead(threadID, regionName, parentName, noteText, geometryText, statusText, revision, redactedFlag, createdText, updatedText)
}

// GetHashRegionProposal reads one proposal thread's current head.
func (s *Store) GetHashRegionProposal(proposalID int64) (HashRegionProposal, error) {
	return readProposalDB(s.db, proposalID)
}

// ListPendingHashRegionProposals pages the admin review queue oldest-first.
// limit is clamped to proposalMaxQueuePage so a queue page cannot be asked to
// render an unbounded number of candidates.
func (s *Store) ListPendingHashRegionProposals(limit, offset int64) ([]HashRegionProposal, error) {
	return s.ListHashRegionProposals("pending", limit, offset)
}

// ListHashRegionProposals pages proposal threads oldest-first under a status
// filter: "pending" is the review queue, "approved"/"rejected" are the decided
// threads an admin must still be able to find, inspect and reopen after a
// reload (finding 6), and "" or "all" returns every thread. The window stays
// bounded by proposalMaxQueuePage whatever the filter, so no filter turns the
// queue into an unbounded render. An unknown status is refused rather than
// silently answered with an empty page that looks like an empty queue.
func (s *Store) ListHashRegionProposals(status string, limit, offset int64) ([]HashRegionProposal, error) {
	window := limit
	if window > proposalMaxQueuePage {
		window = proposalMaxQueuePage
	}
	if window < 0 {
		window = 0
	}
	var queueSQL string
	args := []interface{}{}
	switch status {
	case "pending":
		queueSQL = "SELECT " + proposalHeadColumns + " FROM hash_region_proposals WHERE status = ? ORDER BY id ASC LIMIT ? OFFSET ?"
		args = append(args, proposalStatusPending)
	case "approved":
		queueSQL = "SELECT " + proposalHeadColumns + " FROM hash_region_proposals WHERE status = ? ORDER BY id ASC LIMIT ? OFFSET ?"
		args = append(args, proposalStatusApproved)
	case "rejected":
		queueSQL = "SELECT " + proposalHeadColumns + " FROM hash_region_proposals WHERE status = ? ORDER BY id ASC LIMIT ? OFFSET ?"
		args = append(args, proposalStatusRejected)
	case "", "all":
		queueSQL = "SELECT " + proposalHeadColumns + " FROM hash_region_proposals ORDER BY id ASC LIMIT ? OFFSET ?"
	default:
		return nil, fmt.Errorf("unknown proposal thread filter %q", status)
	}
	args = append(args, window, offset)
	rows, queryErr := s.db.Query(queueSQL, args...)
	if queryErr != nil {
		return nil, fmt.Errorf("query pending proposals: %w", queryErr)
	}
	defer rows.Close()
	var (
		threadID     int64
		regionName   string
		parentName   string
		noteText     string
		geometryText string
		statusText   string
		revision     int64
		redactedFlag int
		createdText  string
		updatedText  string
	)
	out := make([]HashRegionProposal, 0)
	for rows.Next() {
		if err := rows.Scan(&threadID, &regionName, &parentName, &noteText, &geometryText, &statusText, &revision, &redactedFlag, &createdText, &updatedText); err != nil {
			return nil, fmt.Errorf("scan pending proposal: %w", err)
		}
		decoded, decodeErr := decodeProposalHead(threadID, regionName, parentName, noteText, geometryText, statusText, revision, redactedFlag, createdText, updatedText)
		if decodeErr != nil {
			return nil, decodeErr
		}
		out = append(out, decoded)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// CountPendingHashRegionProposals backs the pending count the admin hash-
// region area shows, and the capacity gate RecordHashRegionProposal enforces.
func (s *Store) CountPendingHashRegionProposals() (int64, error) {
	var count int64
	if err := s.db.QueryRow("SELECT COUNT(id) FROM hash_region_proposals WHERE status = 'pending'").Scan(&count); err != nil {
		return 0, fmt.Errorf("count pending proposals: %w", err)
	}
	return count, nil
}

// CountHashRegionProposals counts every proposal thread regardless of status.
// It is the durability signal for backup/restore coverage: proposal threads
// live in their own tables, so replacing the whole set of APPROVED definitions
// can never drop them, and a restored admin.db keeps the review history.
// CountHashRegionProposalsFiltered counts threads under the same status
// filter ListHashRegionProposals answers with, so a paginated decided-thread
// window can report a total that matches ITS filter instead of the whole
// table. "" or "all" counts every thread, matching CountHashRegionProposals.
func (s *Store) CountHashRegionProposalsFiltered(status string) (int64, error) {
	switch status {
	case "", "all":
		return s.CountHashRegionProposals()
	case "pending", "approved", "rejected":
		var count int64
		if err := s.db.QueryRow("SELECT COUNT(id) FROM hash_region_proposals WHERE status = ?", status).Scan(&count); err != nil {
			return 0, fmt.Errorf("count filtered proposal threads: %w", err)
		}
		return count, nil
	default:
		return 0, fmt.Errorf("unknown proposal thread filter %q", status)
	}
}

func (s *Store) CountHashRegionProposals() (int64, error) {
	var count int64
	if err := s.db.QueryRow("SELECT COUNT(id) FROM hash_region_proposals").Scan(&count); err != nil {
		return 0, fmt.Errorf("count proposal threads: %w", err)
	}
	return count, nil
}

// CountHashRegionProposalEvents counts one thread's history rows, which is
// what lets a redaction report how much permanent record it preserved.
func (s *Store) CountHashRegionProposalEvents(proposalID int64) (int64, error) {
	var count int64
	if err := s.db.QueryRow("SELECT COUNT(id) FROM hash_region_proposal_events WHERE proposal_id = ?", proposalID).Scan(&count); err != nil {
		return 0, fmt.Errorf("count proposal events: %w", err)
	}
	return count, nil
}

// ListHashRegionProposalEvents pages one thread's permanent history oldest-
// first: the submission, every correction, every attributed comment and
// decision, and every redaction tombstone. limit is clamped to the display
// page cap the admin area renders.
func (s *Store) ListHashRegionProposalEvents(proposalID int64, limit, offset int64) ([]ProposalEvent, error) {
	window := limit
	if window > proposalMaxEventsPage {
		window = proposalMaxEventsPage
	}
	if window < 0 {
		window = 0
	}
	historySQL := "SELECT " + proposalEventColumns + " FROM hash_region_proposal_events WHERE proposal_id = ? ORDER BY id ASC LIMIT ? OFFSET ?"
	rows, queryErr := s.db.Query(historySQL, proposalID, window, offset)
	if queryErr != nil {
		return nil, fmt.Errorf("query proposal history: %w", queryErr)
	}
	defer rows.Close()
	var (
		threadID           int64
		ownerID            int64
		revision           int64
		kind               string
		actorType          string
		actorID            int64
		actorLabel         string
		noteText           string
		redactedFlag       int
		targetID           int64
		snapshotName       string
		snapshotParentName string
		snapshotGeometry   string
		occurredText       string
	)
	out := make([]ProposalEvent, 0)
	for rows.Next() {
		if err := rows.Scan(&threadID, &ownerID, &revision, &kind, &actorType, &actorID, &actorLabel, &noteText, &redactedFlag, &targetID, &snapshotName, &snapshotParentName, &snapshotGeometry, &occurredText); err != nil {
			return nil, fmt.Errorf("scan proposal event: %w", err)
		}
		out = append(out, decodeProposalEvent(threadID, ownerID, revision, kind, actorType, actorID, actorLabel, noteText, redactedFlag, targetID, snapshotName, snapshotParentName, snapshotGeometry, occurredText))
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// ListHashRegionProposalRevisions returns every candidate version ever stored
// for one thread, oldest first: the original submission plus each admin
// correction. Masked versions keep their identity and timestamp and show
// blank text: history rows are never deleted.
func (s *Store) ListHashRegionProposalRevisions(proposalID int64) ([]HashRegionProposal, error) {
	head, headErr := readProposalDB(s.db, proposalID)
	if headErr != nil {
		return nil, headErr
	}
	versionSQL := "SELECT revision, name, parent_name, note, geometry_json, created_at FROM hash_region_proposal_events WHERE proposal_id = ? AND (kind = 'submitted' OR kind = 'revision') ORDER BY revision ASC"
	rows, queryErr := s.db.Query(versionSQL, proposalID)
	if queryErr != nil {
		return nil, fmt.Errorf("query proposal versions: %w", queryErr)
	}
	defer rows.Close()
	var (
		revision     int64
		regionName   string
		parentName   string
		noteText     string
		geometryText string
		occurredText string
	)
	out := make([]HashRegionProposal, 0)
	for rows.Next() {
		if err := rows.Scan(&revision, &regionName, &parentName, &noteText, &geometryText, &occurredText); err != nil {
			return nil, fmt.Errorf("scan proposal version: %w", err)
		}
		decoded, decodeErr := decodeProposalHead(proposalID, regionName, parentName, noteText, geometryText, head.Status, revision, 0, occurredText, occurredText)
		if decodeErr != nil {
			return nil, decodeErr
		}
		out = append(out, decoded)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// RecordHashRegionProposal stores one validated visitor submission.
// The HTTP boundary canonicalises the name and validates the geometry with the shared
// hash-region validators; this layer keeps the exact submitted fields, keeps
// the pending queue from holding two threads for one name, caps how many
// threads anonymous visitors can stack, and treats a repeated client token as
// the SAME submission rather than a second candidate.
func (s *Store) RecordHashRegionProposal(name, parentName, note, geometryJSON, submissionKey string) (HashRegionProposal, error) {
	return s.recordHashRegionProposal(name, parentName, note, geometryJSON, submissionKey, false)
}

// RecordPublicHashRegionProposal validates the current parent in the same transaction as insertion.
func (s *Store) RecordPublicHashRegionProposal(name, parentName, note, geometryJSON, submissionKey string) (HashRegionProposal, error) {
	return s.recordHashRegionProposal(name, parentName, note, geometryJSON, submissionKey, true)
}

func (s *Store) recordHashRegionProposal(name, parentName, note, geometryJSON, submissionKey string, requireParent bool) (HashRegionProposal, error) {
	regionName := normalizeProposalRegionName(name)
	parent := normalizeProposalRegionName(parentName)
	noteText := strings.TrimSpace(note)
	geometryText := strings.TrimSpace(geometryJSON)
	if len(regionName) == 0 {
		return HashRegionProposal{}, errors.New("proposal name is required")
	}
	if utf8.RuneCountInString(regionName) > proposalMaxNameRunes {
		return HashRegionProposal{}, fmt.Errorf("hash region name %q exceeds %d characters", regionName, proposalMaxNameRunes)
	}
	if len(geometryText) == 0 {
		return HashRegionProposal{}, errors.New("proposal geometry is required")
	}
	if len(geometryText) > proposalMaxGeometryBytes {
		return HashRegionProposal{}, ErrProposalLimitReached
	}
	if utf8.RuneCountInString(noteText) > proposalMaxNoteRunes {
		return HashRegionProposal{}, fmt.Errorf("proposal note exceeds %d characters", proposalMaxNoteRunes)
	}
	tx, beginErr := s.db.Begin()
	if beginErr != nil {
		return HashRegionProposal{}, fmt.Errorf("begin proposal tx: %w", beginErr)
	}
	defer tx.Rollback() //nolint:errcheck // no-op once Commit succeeds

	keyHash := ""
	trimmedKey := strings.TrimSpace(submissionKey)
	if len(trimmedKey) > 0 {
		keyHash = hashToken(trimmedKey)
	}
	if len(keyHash) > 0 {
		snapshot, snapshotErr := submittedSnapshotWithKeyTx(tx, keyHash, regionName, parent, noteText, geometryText)
		if snapshotErr != nil {
			return HashRegionProposal{}, snapshotErr
		}
		if snapshot != nil {
			stillOwned, ownerErr := submissionKeyStillOwnedByTx(tx, snapshot.proposalID, keyHash)
			if ownerErr != nil {
				return HashRegionProposal{}, ownerErr
			}
			if stillOwned {
				return submissionAckFromSnapshot(*snapshot), nil
			}
		}
		var redacted int
		err := tx.QueryRow(`SELECT EXISTS(
			SELECT 1 FROM hash_region_proposal_events e
			JOIN hash_region_proposals p ON p.id = e.proposal_id
			WHERE e.kind = 'submitted' AND e.redacted = 1 AND p.submission_key_hash = ?
			  AND e.name = ? AND e.parent_name = ? AND e.geometry_json = ?
		)`, keyHash, regionName, parent, geometryText).Scan(&redacted)
		if err != nil {
			return HashRegionProposal{}, fmt.Errorf("look up unverifiable submission: %w", err)
		}
		if redacted != 0 {
			return HashRegionProposal{}, ErrProposalRetryUnverifiable
		}
	}

	if requireParent && parent != "" {
		approved, err := proposalNameApprovedTx(tx, parent)
		if err != nil {
			return HashRegionProposal{}, err
		}
		if !approved {
			return HashRegionProposal{}, ErrProposalParentUnapproved
		}
	}
	approved, approvedErr := proposalNameApprovedTx(tx, regionName)
	if approvedErr != nil {
		return HashRegionProposal{}, approvedErr
	}
	if approved {
		return HashRegionProposal{}, ErrProposalNameTaken
	}
	claimant, claimantErr := pendingProposalWithNameTx(tx, regionName, 0)
	if claimantErr != nil {
		return HashRegionProposal{}, claimantErr
	}
	if claimant > 0 {
		return HashRegionProposal{}, ErrProposalNameTaken
	}

	pending, pendingErr := countPendingProposalsTx(tx)
	if pendingErr != nil {
		return HashRegionProposal{}, pendingErr
	}
	if pending >= proposalMaxPendingThreads {
		return HashRegionProposal{}, ErrProposalLimitReached
	}

	now := proposalNowText()
	inserted, insertErr := tx.Exec(
		"INSERT INTO hash_region_proposals (name, parent_name, note, geometry_json, status, revision, submission_key_hash, created_at, updated_at) VALUES (?,?,?,?,?,?,?,?,?)",
		regionName, parent, noteText, geometryText, proposalStatusPending, 1, keyHash, now, now,
	)
	if insertErr != nil {
		return HashRegionProposal{}, fmt.Errorf("insert proposal thread: %w", insertErr)
	}
	threadID, idErr := inserted.LastInsertId()
	if idErr != nil {
		return HashRegionProposal{}, fmt.Errorf("proposal thread id: %w", idErr)
	}
	eventErr := insertProposalEventTx(tx, threadID, 1, proposalKindSubmitted, proposalActorVisitor, 0, "", noteText, 0, regionName, parent, geometryText, now)
	if eventErr != nil {
		return HashRegionProposal{}, eventErr
	}
	if err := tx.Commit(); err != nil {
		return HashRegionProposal{}, fmt.Errorf("commit proposal: %w", err)
	}
	return submissionAckFromSnapshot(proposalSubmissionSnapshot{
		proposalID: threadID, name: regionName, parentName: parent, note: noteText, geometry: geometryText, submitted: now,
	}), nil
}

// ReviseHashRegionProposal records an admin correction as a NEW version.
// The previous head stays in the event stream, so an administrator editing a
// candidate that another administrator already changed cannot silently drop
// that other work: the stale expectedRevision returns ErrProposalStaleRevision
// and the caller re-reads before trying again.
func (s *Store) ReviseHashRegionProposal(proposalID, expectedRevision int64, name, parentName, note, geometryJSON string, adminID int64, adminLabel string) (HashRegionProposal, error) {
	// Canonical spelling and length are enforced HERE, not just at the HTTP
	// boundary: correction is one of the two writers of a live proposal name,
	// and approval publishes whatever this stores. A hand-built Store call can
	// no longer smuggle an unnormalized or over-length name into history.
	regionName := normalizeProposalRegionName(name)
	parent := normalizeProposalRegionName(parentName)
	noteText := strings.TrimSpace(note)
	geometryText := strings.TrimSpace(geometryJSON)
	if len(regionName) == 0 || len(geometryText) == 0 {
		return HashRegionProposal{}, errors.New("proposal correction requires a name and geometry")
	}
	if utf8.RuneCountInString(regionName) > proposalMaxNameRunes {
		return HashRegionProposal{}, fmt.Errorf("hash region name %q exceeds %d characters", regionName, proposalMaxNameRunes)
	}
	if len(geometryText) > proposalMaxGeometryBytes {
		return HashRegionProposal{}, ErrProposalLimitReached
	}
	if utf8.RuneCountInString(noteText) > proposalMaxNoteRunes {
		return HashRegionProposal{}, fmt.Errorf("proposal correction note exceeds %d characters", proposalMaxNoteRunes)
	}
	tx, beginErr := s.db.Begin()
	if beginErr != nil {
		return HashRegionProposal{}, fmt.Errorf("begin correction tx: %w", beginErr)
	}
	defer tx.Rollback() //nolint:errcheck // no-op once Commit succeeds

	head, headErr := readProposalTx(tx, proposalID)
	if headErr != nil {
		return HashRegionProposal{}, headErr
	}
	if head.Status != proposalStatusPending {
		return HashRegionProposal{}, ErrProposalAlreadyDecided
	}
	if head.Revision != expectedRevision {
		return HashRegionProposal{}, ErrProposalStaleRevision
	}
	if regionName != head.ProposalName {
		taken, takenErr := proposalNameApprovedTx(tx, regionName)
		if takenErr != nil {
			return HashRegionProposal{}, takenErr
		}
		if taken {
			return HashRegionProposal{}, ErrProposalNameTaken
		}
		otherPending, otherErr := pendingProposalWithNameTx(tx, regionName, proposalID)
		if otherErr != nil {
			return HashRegionProposal{}, otherErr
		}
		if otherPending > 0 {
			return HashRegionProposal{}, ErrProposalNameTaken
		}
	}
	if len(parent) > 0 {
		parentReady, parentErr := proposalNameApprovedTx(tx, parent)
		if parentErr != nil {
			return HashRegionProposal{}, parentErr
		}
		if !parentReady {
			return HashRegionProposal{}, ErrProposalParentUnapproved
		}
	}
	revision := head.Revision + 1
	now := proposalNowText()
	// A clean replacement note IS the un-masking path: once an administrator
	// writes fresh content over a masked head, the live candidate no longer
	// carries anything the redaction ordered removed, so the flag must clear
	// with it. Leaving note_redacted stuck at 1 would keep queue tombstones
	// claiming the head is masked while it visibly shows new text — and would
	// lock the thread out of its own redaction control (double-mask conflict).
	replacementRedacted := 0
	if len(noteText) == 0 {
		if head.NoteRedacted {
			replacementRedacted = 1
		}
	}
	if _, updateErr := tx.Exec(
		"UPDATE hash_region_proposals SET name = ?, parent_name = ?, note = ?, geometry_json = ?, revision = ?, note_redacted = ?, updated_at = ? WHERE id = ?",
		regionName, parent, noteText, geometryText, revision, replacementRedacted, now, proposalID,
	); updateErr != nil {
		return HashRegionProposal{}, fmt.Errorf("apply proposal correction: %w", updateErr)
	}
	eventErr := insertProposalEventTx(tx, proposalID, revision, proposalKindRevision, proposalActorAdmin, adminID, adminLabel, noteText, 0, regionName, parent, geometryText, now)
	if eventErr != nil {
		return HashRegionProposal{}, eventErr
	}
	if err := tx.Commit(); err != nil {
		return HashRegionProposal{}, fmt.Errorf("commit proposal correction: %w", err)
	}
	return readProposalDB(s.db, proposalID)
}

// AddHashRegionProposalComment appends an admin-only discussion row.
// expectedRevision keeps a comment attached to the candidate version it was
// written against: if an admin corrected the candidate in between, the stale
// revision is refused rather than posting the comment onto a different shape.
func (s *Store) AddHashRegionProposalComment(proposalID, expectedRevision int64, comment string, adminID int64, adminLabel string) error {
	body := strings.TrimSpace(comment)
	if len(body) == 0 {
		return errors.New("proposal comment cannot be blank")
	}
	if utf8.RuneCountInString(body) > proposalMaxCommentRunes {
		return fmt.Errorf("proposal comment exceeds %d characters", proposalMaxCommentRunes)
	}
	tx, beginErr := s.db.Begin()
	if beginErr != nil {
		return fmt.Errorf("begin comment tx: %w", beginErr)
	}
	defer tx.Rollback() //nolint:errcheck // no-op once Commit succeeds

	head, headErr := readProposalTx(tx, proposalID)
	if headErr != nil {
		return headErr
	}
	if head.Revision != expectedRevision {
		return ErrProposalStaleRevision
	}
	if err := insertProposalEventTx(tx, proposalID, expectedRevision, proposalKindComment, proposalActorAdmin, adminID, adminLabel, body, 0, "", "", "", proposalNowText()); err != nil {
		return err
	}
	return tx.Commit()
}

// ApproveHashRegionProposal is the whole publish step in ONE transaction:
// re-check the live candidate and its then-current approved set/parent, insert
// the definition into hash_regions (the only table the ingestor reads), append
// the approval event, and move the thread out of pending. Anything that fails
// leaves nothing behind, so a half-approved candidate cannot exist and a
// second approve can never insert a second definition.
func (s *Store) ApproveHashRegionProposal(proposalID, expectedRevision, adminID int64, adminLabel string) (HashRegionProposal, error) {
	tx, beginErr := s.db.Begin()
	if beginErr != nil {
		return HashRegionProposal{}, fmt.Errorf("begin approval tx: %w", beginErr)
	}
	defer tx.Rollback() //nolint:errcheck // no-op once Commit succeeds

	head, headErr := readProposalTx(tx, proposalID)
	if headErr != nil {
		return HashRegionProposal{}, headErr
	}
	if head.Status != proposalStatusPending {
		return HashRegionProposal{}, ErrProposalAlreadyDecided
	}
	if head.Revision != expectedRevision {
		return HashRegionProposal{}, ErrProposalStaleRevision
	}
	published, publishedErr := proposalNameApprovedTx(tx, head.ProposalName)
	if publishedErr != nil {
		return HashRegionProposal{}, publishedErr
	}
	if published {
		return HashRegionProposal{}, ErrProposalNameTaken
	}
	// The canonical approved-region capacity is judged inside this same
	// transaction, against the snapshot that publishes: approval can never
	// push hash_regions past the editor's max-entries budget, and a refused
	// approval leaves no definition, decision or event behind.
	approvedCount, capacityErr := countApprovedRegionsTx(tx)
	if capacityErr != nil {
		return HashRegionProposal{}, capacityErr
	}
	if approvedCount >= proposalMaxApprovedRegions {
		return HashRegionProposal{}, ErrProposalApprovedLimitReached
	}
	if len(head.ParentName) > 0 {
		parentReady, parentErr := proposalNameApprovedTx(tx, head.ParentName)
		if parentErr != nil {
			return HashRegionProposal{}, parentErr
		}
		if !parentReady {
			return HashRegionProposal{}, ErrProposalParentUnapproved
		}
	}
	now := proposalNowText()
	// Candidate notes remain in private proposal history; public descriptions
	// are written separately through the approved-region editor.
	if _, err := tx.Exec(
		"INSERT INTO hash_regions (name, parent_name, description, color, geometry_json, created_at) VALUES (?,?,?,?,?,?)",
		head.ProposalName, head.ParentName, "", "", head.GeometryJSON, now,
	); err != nil {
		return HashRegionProposal{}, fmt.Errorf("publish approved hash region: %w", err)
	}
	// The save revision must advance in the same transaction that publishes
	// the approved region (finding 9): an ordinary editor save whose token
	// predates this approval then conflicts instead of erasing it. Bumping any
	// later would let a stale save slip between publish and bump.
	if err := bumpHashRegionsSaveRevisionTx(tx); err != nil {
		return HashRegionProposal{}, err
	}
	if _, err := tx.Exec(
		"UPDATE hash_region_proposals SET status = ?, updated_at = ? WHERE id = ?",
		proposalStatusApproved, now, proposalID,
	); err != nil {
		return HashRegionProposal{}, fmt.Errorf("record proposal decision: %w", err)
	}
	if err := insertProposalEventTx(tx, proposalID, head.Revision, proposalKindApprove, proposalActorAdmin, adminID, adminLabel, "", 0, head.ProposalName, head.ParentName, head.GeometryJSON, now); err != nil {
		return HashRegionProposal{}, err
	}
	if err := tx.Commit(); err != nil {
		return HashRegionProposal{}, fmt.Errorf("commit proposal approval: %w", err)
	}
	return readProposalDB(s.db, proposalID)
}

// RejectHashRegionProposal records a rejection together with the required
// administrator-written reason. The reason is never optional: a rejection
// without one leaves no usable history, and visitors do not receive it in v1
// but administrators must be able to read it later. Rejected threads keep
// their prior events and can be reopened.
func (s *Store) RejectHashRegionProposal(proposalID, expectedRevision int64, reason string, adminID int64, adminLabel string) (HashRegionProposal, error) {
	explanation := strings.TrimSpace(reason)
	if len(explanation) == 0 {
		return HashRegionProposal{}, ErrProposalReasonRequired
	}
	if utf8.RuneCountInString(explanation) > proposalMaxReasonRunes {
		return HashRegionProposal{}, fmt.Errorf("rejection reason exceeds %d characters", proposalMaxReasonRunes)
	}
	tx, beginErr := s.db.Begin()
	if beginErr != nil {
		return HashRegionProposal{}, fmt.Errorf("begin rejection tx: %w", beginErr)
	}
	defer tx.Rollback() //nolint:errcheck // no-op once Commit succeeds

	head, headErr := readProposalTx(tx, proposalID)
	if headErr != nil {
		return HashRegionProposal{}, headErr
	}
	if head.Status != proposalStatusPending {
		return HashRegionProposal{}, ErrProposalAlreadyDecided
	}
	if head.Revision != expectedRevision {
		return HashRegionProposal{}, ErrProposalStaleRevision
	}
	now := proposalNowText()
	if _, err := tx.Exec(
		"UPDATE hash_region_proposals SET status = ?, updated_at = ? WHERE id = ?",
		proposalStatusRejected, now, proposalID,
	); err != nil {
		return HashRegionProposal{}, fmt.Errorf("record proposal rejection: %w", err)
	}
	if err := insertProposalEventTx(tx, proposalID, head.Revision, proposalKindReject, proposalActorAdmin, adminID, adminLabel, explanation, 0, head.ProposalName, head.ParentName, head.GeometryJSON, now); err != nil {
		return HashRegionProposal{}, err
	}
	if err := tx.Commit(); err != nil {
		return HashRegionProposal{}, fmt.Errorf("commit proposal rejection: %w", err)
	}
	return readProposalDB(s.db, proposalID)
}

// ReopenHashRegionProposal returns a rejected thread to pending.
// Reopening is another appended event: the rejection and its reason stay in
// the permanent history, and the candidate returns with the same revision so
// reviewers can see exactly which version was reconsidered.
func (s *Store) ReopenHashRegionProposal(proposalID, expectedRevision, adminID int64, adminLabel string) (HashRegionProposal, error) {
	tx, beginErr := s.db.Begin()
	if beginErr != nil {
		return HashRegionProposal{}, fmt.Errorf("begin reopen tx: %w", beginErr)
	}
	defer tx.Rollback() //nolint:errcheck // no-op once Commit succeeds

	head, headErr := readProposalTx(tx, proposalID)
	if headErr != nil {
		return HashRegionProposal{}, headErr
	}
	if head.Status != proposalStatusRejected {
		return HashRegionProposal{}, ErrProposalAlreadyDecided
	}
	if head.Revision != expectedRevision {
		return HashRegionProposal{}, ErrProposalStaleRevision
	}

	// Reopening re-enters the LIVE candidate set, so the same uniqueness and
	// capacity invariants Record enforces must be rechecked inside THIS
	// transaction: while this thread sat rejected an approved region or
	// another pending thread may have claimed its name, and the pending queue
	// may have filled to its cap. Skipping these checks lets admins stack
	// duplicate live candidates for one name or push the queue past its bound
	// through the moderation door (finding 8).
	approvedClaim, approvedErr := proposalNameApprovedTx(tx, head.ProposalName)
	if approvedErr != nil {
		return HashRegionProposal{}, approvedErr
	}
	if approvedClaim {
		return HashRegionProposal{}, ErrProposalNameTaken
	}
	claimant, claimantErr := pendingProposalWithNameTx(tx, head.ProposalName, proposalID)
	if claimantErr != nil {
		return HashRegionProposal{}, claimantErr
	}
	if claimant > 0 {
		return HashRegionProposal{}, ErrProposalNameTaken
	}
	pending, pendingErr := countPendingProposalsTx(tx)
	if pendingErr != nil {
		return HashRegionProposal{}, pendingErr
	}
	if pending >= proposalMaxPendingThreads {
		return HashRegionProposal{}, ErrProposalLimitReached
	}

	now := proposalNowText()
	if _, err := tx.Exec(
		"UPDATE hash_region_proposals SET status = ?, updated_at = ? WHERE id = ?",
		proposalStatusPending, now, proposalID,
	); err != nil {
		return HashRegionProposal{}, fmt.Errorf("record proposal reopening: %w", err)
	}
	if err := insertProposalEventTx(tx, proposalID, head.Revision, proposalKindReopen, proposalActorAdmin, adminID, adminLabel, "", 0, head.ProposalName, head.ParentName, head.GeometryJSON, now); err != nil {
		return HashRegionProposal{}, err
	}
	if err := tx.Commit(); err != nil {
		return HashRegionProposal{}, fmt.Errorf("commit proposal reopening: %w", err)
	}
	return readProposalDB(s.db, proposalID)
}

// RedactHashRegionProposalEvent is the narrow content mask for an
// accidentally submitted secret or personal datum. It is the ONE permitted
// update to a history row: the row's identity (id, kind, actor, revision,
// timestamp, redaction flag) and its candidate snapshot survive, and only the
// free-text column for that kind is blanked — names are normalized transport-
// scope labels and geometry is validator-canonicalised numbers, so the note is
// the only field that can carry an accidentally included secret, and keeping
// the snapshot is what keeps every proposed version readable after masking.
// No row is ever deleted, and this call always appends a redaction event
// naming the masked row, so the record says that something was removed
// without still carrying it.
//
// When the masked row is also the live candidate, the head note is masked in
// the same transaction: otherwise the queue would keep showing the leak even
// though the history no longer does.
func (s *Store) RedactHashRegionProposalEvent(eventID int64, reason string, adminID int64, adminLabel string) error {
	return s.redactHashRegionProposalEvent(0, 0, eventID, reason, adminID, adminLabel)
}

// RedactHashRegionProposalEventScoped binds a moderation request to the
// selected thread and its current revision within the redaction transaction.
func (s *Store) RedactHashRegionProposalEventScoped(proposalID, expectedRevision, eventID int64, reason string, adminID int64, adminLabel string) error {
	if proposalID <= 0 || expectedRevision <= 0 {
		return ErrProposalMissing
	}
	return s.redactHashRegionProposalEvent(proposalID, expectedRevision, eventID, reason, adminID, adminLabel)
}

func (s *Store) redactHashRegionProposalEvent(proposalID, expectedRevision, eventID int64, reason string, adminID int64, adminLabel string) error {
	explanation := strings.TrimSpace(reason)
	if len(explanation) == 0 {
		return errors.New("redaction requires a reason")
	}
	if utf8.RuneCountInString(explanation) > proposalMaxReasonRunes {
		return fmt.Errorf("redaction reason exceeds %d characters", proposalMaxReasonRunes)
	}
	tx, beginErr := s.db.Begin()
	if beginErr != nil {
		return fmt.Errorf("begin redaction tx: %w", beginErr)
	}
	defer tx.Rollback() //nolint:errcheck // no-op once Commit succeeds

	if proposalID != 0 {
		head, err := readProposalTx(tx, proposalID)
		if err != nil {
			return err
		}
		if head.Revision != expectedRevision {
			return ErrProposalStaleRevision
		}
	}

	var stillOpen int64
	markerSQL := "SELECT COALESCE(MAX(id), 0) FROM hash_region_proposal_events WHERE id = ? AND redacted = 0"
	if err := tx.QueryRow(markerSQL, eventID).Scan(&stillOpen); err != nil {
		return fmt.Errorf("inspect redaction target: %w", err)
	}
	if stillOpen == 0 {
		return ErrProposalRedactionTargetMissing
	}
	var (
		targetProposalID int64
		targetRevision   int64
		targetKind       string
	)
	readBackSQL := "SELECT proposal_id, revision, kind FROM hash_region_proposal_events WHERE id = ?"
	if err := tx.QueryRow(readBackSQL, eventID).Scan(&targetProposalID, &targetRevision, &targetKind); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrProposalRedactionTargetMissing
		}
		return fmt.Errorf("read redaction target: %w", err)
	}
	if proposalID != 0 && targetProposalID != proposalID {
		return ErrProposalRedactionTargetMissing
	}
	now := proposalNowText()
	maskSQL := "UPDATE hash_region_proposal_events SET redacted = 1, note = '' WHERE id = ?"
	if _, err := tx.Exec(maskSQL, eventID); err != nil {
		return fmt.Errorf("apply redaction mask: %w", err)
	}
	if targetKind == proposalKindSubmitted || targetKind == proposalKindRevision {
		head, headErr := readProposalTx(tx, targetProposalID)
		if headErr != nil {
			return headErr
		}
		if head.Revision == targetRevision && !head.NoteRedacted {
			// Redaction rewrites LIVE content, so it participates in the same
			// optimistic-concurrency contract as every other write: bumping
			// the revision here is what makes a correction drafted before the
			// mask conflict instead of silently republishing the text that was
			// just removed from history. The redaction event keeps recording
			// targetRevision — the candidate version it masked — so permanent
			// history and the conflict baseline stay distinct and both honest.
			if _, err := tx.Exec(
				"UPDATE hash_region_proposals SET note = '', note_redacted = 1, revision = ?, updated_at = ? WHERE id = ?",
				head.Revision+1, now, targetProposalID,
			); err != nil {
				return fmt.Errorf("mask proposal head note: %w", err)
			}
		}
	}
	if err := insertProposalEventTx(tx, targetProposalID, targetRevision, proposalKindRedaction, proposalActorAdmin, adminID, adminLabel, explanation, eventID, "", "", "", now); err != nil {
		return err
	}
	return tx.Commit()
}

// RedactHashRegionProposalNote masks the live head note of a thread.
// It exists because a leaked note in the head would otherwise keep being
// re-displayed by the queue on every page load while the masked history rows
// stay silent. The thread, its revision counter and every event survive; only
// the head's note text is blanked, note_redacted flags that it was, and the
// appended redaction event (redaction target 0, meaning this head row) records
// why.
func (s *Store) RedactHashRegionProposalNote(proposalID, expectedRevision int64, reason string, adminID int64, adminLabel string) error {
	explanation := strings.TrimSpace(reason)
	if len(explanation) == 0 {
		return errors.New("redaction requires a reason")
	}
	if utf8.RuneCountInString(explanation) > proposalMaxReasonRunes {
		return fmt.Errorf("redaction reason exceeds %d characters", proposalMaxReasonRunes)
	}
	tx, beginErr := s.db.Begin()
	if beginErr != nil {
		return fmt.Errorf("begin head redaction tx: %w", beginErr)
	}
	defer tx.Rollback() //nolint:errcheck // no-op once Commit succeeds

	head, headErr := readProposalTx(tx, proposalID)
	if headErr != nil {
		return headErr
	}
	if head.Revision != expectedRevision {
		return ErrProposalStaleRevision
	}
	if head.NoteRedacted {
		return ErrProposalRedactionTargetMissing
	}
	now := proposalNowText()
	// Same contract as event redaction above: masking live content advances
	// the revision so a stale correction written against the unmasked head
	// conflicts instead of reintroducing the sensitive note. The tombstone
	// event keeps recording head.Revision — the version whose note was masked.
	if _, err := tx.Exec(
		"UPDATE hash_region_proposals SET note = '', note_redacted = 1, revision = ?, updated_at = ? WHERE id = ?",
		head.Revision+1, now, proposalID,
	); err != nil {
		return fmt.Errorf("mask proposal head note: %w", err)
	}
	if err := insertProposalEventTx(tx, proposalID, head.Revision, proposalKindRedaction, proposalActorAdmin, adminID, adminLabel, explanation, 0, head.ProposalName, head.ParentName, head.GeometryJSON, now); err != nil {
		return err
	}
	return tx.Commit()
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}
