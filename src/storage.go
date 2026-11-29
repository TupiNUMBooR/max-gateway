// storage.go
package main

import (
	"context"
	"database/sql"
	"errors"
	"max-gateway/logger"
	"time"

	_ "modernc.org/sqlite"
)

type storage struct{ *sql.DB }

func openStore(path string) (*storage, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`
PRAGMA journal_mode=WAL;
PRAGMA synchronous=FULL;
PRAGMA busy_timeout=5000;
CREATE TABLE IF NOT EXISTS cursor (id INTEGER PRIMARY KEY CHECK(id=1), marker TEXT);
CREATE TABLE IF NOT EXISTS events (
 seq INTEGER PRIMARY KEY, id TEXT NOT NULL UNIQUE, chat TEXT NOT NULL,
 source BLOB, body BLOB, content_type TEXT,
 state TEXT NOT NULL DEFAULT 'pending', attempts INTEGER NOT NULL DEFAULT 0, due INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS events_queue ON events(state,chat,seq);
CREATE TABLE IF NOT EXISTS sends (
 key TEXT PRIMARY KEY, digest TEXT NOT NULL, status INTEGER NOT NULL DEFAULT 0,
 body BLOB, finished INTEGER NOT NULL DEFAULT 0
);`)
	if err == nil {
		unknown := problem(504, "delivery_unknown", "Message delivery could not be confirmed", "unknown")
		_, err = db.Exec("UPDATE sends SET status=?, body=?, finished=? WHERE status=0", unknown.Status, unknown.bytes(), time.Now().Unix())
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	return &storage{db}, nil
}

func (s *storage) marker(ctx context.Context) (string, error) {
	var marker string
	err := s.QueryRowContext(ctx, "SELECT marker FROM cursor WHERE id=1").Scan(&marker)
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
		result, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO events(id,chat,source) VALUES(?,?,?)", u.event.EventID, u.event.ChatID, u.raw)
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
		if _, err = tx.ExecContext(ctx, "INSERT INTO cursor(id,marker) VALUES(1,?) ON CONFLICT(id) DO UPDATE SET marker=excluded.marker", marker); err != nil {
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
	if _, err = tx.ExecContext(ctx, "DELETE FROM sends WHERE key=? AND status<>0 AND finished<=?", key, time.Now().Add(-24*time.Hour).Unix()); err != nil {
		return false, "", 0, nil, err
	}
	res, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO sends(key,digest) VALUES(?,?)", key, digest)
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
	if err = tx.QueryRowContext(ctx, "SELECT digest,status,body FROM sends WHERE key=?", key).Scan(&old, &code, &body); err != nil {
		return false, "", 0, nil, err
	}
	return count == 1, old, code, body, tx.Commit()
}
