// storage_migration_test.go
package main

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

func TestLegacyStoreMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gateway.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`
 CREATE TABLE cursor(id INTEGER PRIMARY KEY, marker TEXT);
 INSERT INTO cursor VALUES(1,'123');
 CREATE TABLE events(seq INTEGER PRIMARY KEY,id TEXT,chat TEXT,source BLOB,body BLOB,content_type TEXT,state TEXT,attempts INTEGER,due INTEGER);
 INSERT INTO events VALUES(1,'event','chat',NULL,'payload','application/json','pending',4,9999999999);
 CREATE TABLE sends(key TEXT PRIMARY KEY,digest TEXT,status INTEGER,body BLOB,finished INTEGER);
 INSERT INTO sends VALUES('key','digest',201,'result',unixepoch());`)
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	store, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	marker, err := store.marker(ctx)
	if err != nil || marker != "123" {
		t.Fatalf("cursor %s: %v", marker, err)
	}
	var body string
	err = store.QueryRow("SELECT body FROM callbacks_to_app WHERE state='pending'").Scan(&body)
	if err != nil || body != "payload" {
		t.Fatalf("callback %q: %v", body, err)
	}
	fresh, _, status, result, err := store.reserve(ctx, "key", "digest")
	if err != nil || fresh || status != 201 || string(result) != "result" {
		t.Fatalf("send result %d %q: %v", status, result, err)
	}
}
