// storage_test.go

package main

import (
	"context"
	"reflect"
	"testing"
	"time"
)

func TestPruneKeepsUnfinishedAndRecentRecords(t *testing.T) {
	store := testStore(t)
	store.callbackRetention = 72 * time.Hour
	store.sendRetention = 24 * time.Hour
	_, err := store.Exec(`
INSERT INTO callbacks_to_app(id,chat,state,finished) VALUES
 ('old','42','delivered',unixepoch()-345600),
 ('recent','42','rejected',unixepoch()-172800),
 ('pending','42','pending',0);
INSERT INTO sends_to_max(key,digest,status,finished) VALUES
 ('old','digest',201,unixepoch()-172800),
 ('recent','digest',504,unixepoch()-3600),
 ('pending','digest',0,0);`)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.prune(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{
		"SELECT id FROM callbacks_to_app ORDER BY id",
		"SELECT key FROM sends_to_max ORDER BY key",
	} {
		rows, err := store.Query(query)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var got []string
		for rows.Next() {
			var key string
			if err := rows.Scan(&key); err != nil {
				t.Fatal(err)
			}
			got = append(got, key)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, []string{"pending", "recent"}) {
			t.Errorf("%s: remaining records %v", query, got)
		}
	}
}
