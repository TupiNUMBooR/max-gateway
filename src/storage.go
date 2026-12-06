// storage.go
package main

import (
	"context"
	"database/sql"
	"errors"
	"github.com/tupinumboor/go-logger"
	"time"

	_ "modernc.org/sqlite"
)

const (
	defaultCallbackRetention = 168 * time.Hour
	defaultSendRetention     = 24 * time.Hour
)

type storage struct {
	*sql.DB
	callbackRetention time.Duration
	sendRetention     time.Duration
}

func openStore(path string) (*storage, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`
PRAGMA journal_mode=WAL;
PRAGMA synchronous=FULL;
PRAGMA busy_timeout=5000;`)
	if err == nil {
		err = migrateStore(db)
	}
	if err == nil {
		unknown := problem(504, "delivery_unknown", "Message delivery could not be confirmed", "unknown")
		_, err = db.Exec("UPDATE sends_to_max SET status=?, body=?, finished=? WHERE status=0", unknown.Status, unknown.bytes(), time.Now().Unix())
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	return &storage{DB: db, callbackRetention: defaultCallbackRetention, sendRetention: defaultSendRetention}, nil
}

func (s *storage) marker(ctx context.Context) (string, error) {
	var marker string
	err := s.QueryRowContext(ctx, "SELECT marker FROM max_cursor WHERE id=1").Scan(&marker)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return marker, err
}

func (s *storage) ingest(ctx context.Context, marker string, updates []queuedUpdate) error {
	tx, err := s.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	inserted := make([]queuedUpdate, 0, len(updates))
	for _, u := range updates {
		result, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO callbacks_to_app(id,chat,source) VALUES(?,?,?)", u.event.EventID, u.event.ChatID, u.raw)
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if count > 0 {
			inserted = append(inserted, u)
		}
	}
	if marker != "" {
		if _, err = tx.ExecContext(ctx, "INSERT INTO max_cursor(id,marker) VALUES(1,?) ON CONFLICT(id) DO UPDATE SET marker=excluded.marker", marker); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	for _, u := range inserted {
		if u.event.Type == "message_received" || u.event.Type == "message_edited" {
			logger.Info("Received from MAX: %s (attachments=%d)", eventLabel(u.event.Type), u.attachments)
		} else {
			logger.Info("Received from MAX: %s", eventLabel(u.event.Type))
		}
	}
	return nil
}

func (s *storage) reserve(ctx context.Context, key, digest string) (bool, string, int, []byte, error) {
	tx, err := s.BeginTx(ctx, nil)
	if err != nil {
		return false, "", 0, nil, err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "DELETE FROM sends_to_max WHERE key=? AND status<>0 AND finished<=?", key, time.Now().Add(-s.sendRetention).Unix()); err != nil {
		return false, "", 0, nil, err
	}
	res, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO sends_to_max(key,digest) VALUES(?,?)", key, digest)
	if err != nil {
		return false, "", 0, nil, err
	}
	count, err := res.RowsAffected()
	if err != nil {
		return false, "", 0, nil, err
	}
	var old string
	var code int
	var body []byte
	if err = tx.QueryRowContext(ctx, "SELECT digest,status,body FROM sends_to_max WHERE key=?", key).Scan(&old, &code, &body); err != nil {
		return false, "", 0, nil, err
	}
	return count == 1, old, code, body, tx.Commit()
}

func migrateStore(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`
CREATE TABLE IF NOT EXISTS max_cursor (id INTEGER PRIMARY KEY CHECK(id=1), marker TEXT);
CREATE TABLE IF NOT EXISTS callbacks_to_app (
 seq INTEGER PRIMARY KEY, id TEXT NOT NULL UNIQUE, chat TEXT NOT NULL,
 source BLOB, body BLOB, content_type TEXT,
 state TEXT NOT NULL DEFAULT 'pending', finished INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS callbacks_pending ON callbacks_to_app(state,seq);
CREATE INDEX IF NOT EXISTS callbacks_chat ON callbacks_to_app(state,chat,seq);
CREATE TABLE IF NOT EXISTS sends_to_max (
 key TEXT PRIMARY KEY, digest TEXT NOT NULL, status INTEGER NOT NULL DEFAULT 0,
 body BLOB, finished INTEGER NOT NULL DEFAULT 0
);`); err != nil {
		return err
	}
	migrations := []struct{ old, copy string }{
		{"cursor", "INSERT INTO max_cursor(id,marker) SELECT id,marker FROM cursor"},
		{"events", "INSERT INTO callbacks_to_app(seq,id,chat,source,body,content_type,state,finished) SELECT seq,id,chat,source,body,content_type,state,CASE WHEN state='pending' THEN 0 ELSE unixepoch() END FROM events"},
		{"sends", "INSERT INTO sends_to_max(key,digest,status,body,finished) SELECT key,digest,status,body,finished FROM sends"},
	}
	for _, migration := range migrations {
		var exists int
		if err = tx.QueryRow("SELECT count(*) FROM sqlite_schema WHERE type='table' AND name=?", migration.old).Scan(&exists); err != nil {
			return err
		}
		if exists == 0 {
			continue
		}
		if _, err = tx.Exec(migration.copy); err != nil {
			return err
		}
		if _, err = tx.Exec("DROP TABLE " + migration.old); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *storage) prune(ctx context.Context) error {
	now := time.Now()
	if _, err := s.ExecContext(ctx, "DELETE FROM callbacks_to_app WHERE state<>'pending' AND finished<=?", now.Add(-s.callbackRetention).Unix()); err != nil {
		return err
	}
	_, err := s.ExecContext(ctx, "DELETE FROM sends_to_max WHERE status<>0 AND finished<=?", now.Add(-s.sendRetention).Unix())
	return err
}

func (s *storage) pendingChats(ctx context.Context) ([]string, error) {
	rows, err := s.QueryContext(ctx, "SELECT chat FROM callbacks_to_app WHERE state='pending' GROUP BY chat ORDER BY min(seq)")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var chats []string
	for rows.Next() {
		var chat string
		if err := rows.Scan(&chat); err != nil {
			return nil, err
		}
		chats = append(chats, chat)
	}
	return chats, rows.Err()
}
