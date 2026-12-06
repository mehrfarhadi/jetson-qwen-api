package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"
	_ "modernc.org/sqlite"
)

type account struct {
	ID                            int64
	Name, Role                    string
	Active                        bool
	RPM, Requests, Hits, Failures int64
}

type apiKey struct {
	ID, UserID           int64
	Owner, Label, Prefix string
	Revoked              bool
}

type auditEvent struct{ Time, Actor, Action string }

const schema = `
PRAGMA journal_mode = WAL;
PRAGMA foreign_keys = ON;
PRAGMA busy_timeout = 5000;
CREATE TABLE IF NOT EXISTS users (
 id INTEGER PRIMARY KEY,
 name TEXT UNIQUE NOT NULL,
 role TEXT NOT NULL CHECK (role IN ('admin','user')),
 active INTEGER NOT NULL DEFAULT 1,
 password BLOB,
 session_epoch INTEGER NOT NULL DEFAULT 0,
 invite BLOB,
 invite_until INTEGER,
 rpm INTEGER NOT NULL DEFAULT 30,
 rate_minute INTEGER NOT NULL DEFAULT 0,
 rate_count INTEGER NOT NULL DEFAULT 0,
 requests INTEGER NOT NULL DEFAULT 0,
 hits INTEGER NOT NULL DEFAULT 0,
 failures INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS keys (
 id INTEGER PRIMARY KEY,
 user_id INTEGER NOT NULL REFERENCES users(id),
 label TEXT NOT NULL,
 prefix TEXT NOT NULL,
 digest BLOB UNIQUE NOT NULL,
 revoked INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS sessions (
 digest BLOB PRIMARY KEY,
 user_id INTEGER NOT NULL REFERENCES users(id),
 epoch INTEGER NOT NULL,
 expires INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS audit (
 id INTEGER PRIMARY KEY,
 actor TEXT NOT NULL,
 action TEXT NOT NULL,
 created TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP
);
`

type store struct{ *sql.DB }

func openStore(path string) (*store, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err = db.Exec(schema); err != nil {
		db.Close()
		return nil, err
	}
	return &store{db}, nil
}

func token(prefix string) (string, []byte, error) {
	var random [32]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", nil, err
	}
	raw := prefix + hex.EncodeToString(random[:])
	return raw, digest(raw), nil
}

func digest(value string) []byte {
	hash := sha256.Sum256([]byte(value))
	return hash[:]
}

func passwordHash(password string) ([]byte, error) {
	if len(password) < 12 || len(password) > 72 {
		return nil, errors.New("password must be 12–72 bytes")
	}
	return bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
}

func (s *store) bootstrap(name, path string) error {
	var existing int
	if err := s.QueryRow("SELECT count(*) FROM users WHERE role='admin'").Scan(&existing); err != nil {
		return err
	}
	if existing > 0 {
		return nil
	}
	if !validUsername(name) || path == "" {
		return errors.New("set a valid ADMIN_USERNAME and ADMIN_PASSWORD_FILE for the first start")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	hash, err := passwordHash(strings.TrimRight(string(data), "\r\n"))
	if err != nil {
		return err
	}
	_, err = s.Exec("INSERT INTO users(name, role, password) VALUES(?, 'admin', ?)", name, hash)
	return err
}

const accountFields = "id, name, role, active, rpm, requests, hits, failures"

func scanAccount(row interface{ Scan(...any) error }) (account, error) {
	var a account
	err := row.Scan(&a.ID, &a.Name, &a.Role, &a.Active, &a.RPM, &a.Requests, &a.Hits, &a.Failures)
	return a, err
}

func (s *store) authenticated(ctx context.Context, table, credential string) (account, error) {
	query := "SELECT " + accountFields + " FROM users WHERE active=1 AND id=(SELECT user_id FROM keys WHERE digest=? AND revoked=0)"
	args := []any{digest(credential)}
	if table == "sessions" {
		query = "SELECT " + accountFields + " FROM users WHERE active=1 AND id=(SELECT user_id FROM sessions WHERE digest=? AND expires>? AND epoch=users.session_epoch)"
		args = append(args, time.Now().Unix())
	}
	return scanAccount(s.QueryRowContext(ctx, query, args...))
}

func (s *store) allow(ctx context.Context, id int64) (bool, error) {
	minute := time.Now().Unix() / 60
	result, err := s.ExecContext(ctx, `UPDATE users SET rate_count=CASE WHEN rate_minute=? THEN rate_count+1 ELSE 1 END,
 rate_minute=? WHERE id=? AND active=1 AND (rate_minute<>? OR rate_count<rpm)`, minute, minute, id, minute)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	return affected == 1, err
}

func (s *store) usage(id int64, hit, failed bool) error {
	_, err := s.Exec("UPDATE users SET requests=requests+1, hits=hits+?, failures=failures+? WHERE id=?", hit, failed, id)
	return err
}

func (s *store) accounts() ([]account, error) {
	rows, err := s.Query("SELECT " + accountFields + " FROM users ORDER BY name")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var records []account
	for rows.Next() {
		a, err := scanAccount(rows)
		if err != nil {
			return nil, err
		}
		records = append(records, a)
	}
	return records, rows.Err()
}

func (s *store) keys(owner int64) ([]apiKey, error) {
	rows, err := s.Query(`SELECT keys.id, users.id, users.name, keys.label, keys.prefix, keys.revoked
 FROM keys JOIN users ON users.id=keys.user_id WHERE (?=0 OR users.id=?) ORDER BY keys.id DESC`, owner, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var records []apiKey
	for rows.Next() {
		var key apiKey
		if err := rows.Scan(&key.ID, &key.UserID, &key.Owner, &key.Label, &key.Prefix, &key.Revoked); err != nil {
			return nil, err
		}
		records = append(records, key)
	}
	return records, rows.Err()
}

func (s *store) recentEvents() ([]auditEvent, error) {
	rows, err := s.Query("SELECT created, actor, action FROM audit ORDER BY id DESC LIMIT 25")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var events []auditEvent
	for rows.Next() {
		var event auditEvent
		if err := rows.Scan(&event.Time, &event.Actor, &event.Action); err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	return events, rows.Err()
}

func (s *store) change(actor, action, query string, args ...any) error {
	tx, err := s.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.Exec(query, args...)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected != 1 {
		return sql.ErrNoRows
	}
	if _, err := tx.Exec("INSERT INTO audit(actor, action) VALUES(?,?)", actor, action); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *store) inviteUser(actor, name string, rpm int) (string, error) {
	raw, hash, err := token("")
	if err != nil {
		return "", err
	}
	err = s.change(actor, "Created user "+name,
		"INSERT INTO users(name, role, rpm, invite, invite_until) VALUES(?, 'user', ?, ?, ?)",
		name, rpm, hash, time.Now().Add(48*time.Hour).Unix())
	return raw, err
}

func (s *store) issueKey(actor string, owner int64, label string) (string, error) {
	raw, hash, err := token("jet_")
	if err != nil {
		return "", err
	}
	err = s.change(actor, fmt.Sprintf("Issued key %q for user #%d", label, owner),
		"INSERT INTO keys(user_id,label,prefix,digest) SELECT id,?,?,? FROM users WHERE id=? AND active=1",
		label, raw[:12], hash, owner)
	return raw, err
}
