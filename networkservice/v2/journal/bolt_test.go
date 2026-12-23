// Copyright 2026 CNI authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package journal

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"testing"

	bolt "go.etcd.io/bbolt"
)

func TestBoltJournalLifecyclePersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "journal.db")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("journal permissions are too broad: %o", info.Mode().Perm())
	}

	key := Key{RuntimeID: "runtime-a", ContainerID: "sandbox-a", InterfaceName: "eth0"}
	add := Record{
		Key:         key,
		OperationID: "add-1",
		Revision:    1,
		State:       StateAddPending,
		Request:     []byte(`{"network":"test"}`),
	}
	if err := store.Put(context.Background(), add); err != nil {
		t.Fatal(err)
	}

	add.State = StateReady
	add.Result = []byte(`{"ip":"192.0.2.10/24"}`)
	if err := store.Put(context.Background(), add); err != nil {
		t.Fatal(err)
	}

	del := Record{
		Key:         key,
		OperationID: "del-1",
		Revision:    2,
		State:       StateDelPending,
		Request:     []byte(`{"network":"test","operation":"DEL"}`),
		Result:      add.Result,
	}
	if err := store.Put(context.Background(), del); err != nil {
		t.Fatal(err)
	}
	del.State = StateDeleted
	del.Result = nil
	if err := store.Put(context.Background(), del); err != nil {
		t.Fatal(err)
	}
	del.OperationID = "del-2"
	del.Revision = 3
	del.State = StateDelPending
	if err := store.Put(context.Background(), del); err != nil {
		t.Fatalf("repeated DEL: %v", err)
	}
	del.State = StateDeleted
	if err := store.Put(context.Background(), del); err != nil {
		t.Fatalf("complete repeated DEL: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	store, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	got, err := store.Get(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != StateDeleted || got.Revision != 3 || got.OperationID != "del-2" {
		t.Fatalf("unexpected recovered record: %+v", got)
	}
	if len(got.Result) != 0 {
		t.Fatalf("deleted attachment retained result: %q", got.Result)
	}
}

func TestBoltJournalAllowsCleanupAfterPendingAdd(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "journal.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	key := Key{RuntimeID: "runtime-a", ContainerID: "sandbox-a", InterfaceName: "eth0"}
	if err := store.Put(context.Background(), Record{
		Key:         key,
		OperationID: "add-1",
		Revision:    1,
		State:       StateAddPending,
		Request:     []byte("add request"),
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(context.Background(), Record{
		Key:         key,
		OperationID: "del-1",
		Revision:    2,
		State:       StateDelPending,
		Request:     []byte("delete request"),
	}); err != nil {
		t.Fatalf("DEL after pending ADD: %v", err)
	}
}

func TestBoltJournalValidatesRevisionsAndTransitions(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "journal.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	key := Key{RuntimeID: "runtime-a", ContainerID: "sandbox-a", InterfaceName: "eth0"}
	add := Record{
		Key:         key,
		OperationID: "add-2",
		Revision:    2,
		State:       StateAddPending,
		Request:     []byte("add request"),
	}
	if err := store.Put(context.Background(), add); err != nil {
		t.Fatal(err)
	}

	stale := add
	stale.OperationID = "add-1"
	stale.Revision = 1
	if err := store.Put(context.Background(), stale); !errors.Is(err, ErrStaleRevision) {
		t.Fatalf("Put(stale) error = %v, want %v", err, ErrStaleRevision)
	}

	conflict := add
	conflict.Request = []byte("different request")
	if err := store.Put(context.Background(), conflict); !errors.Is(err, ErrOperationConflict) {
		t.Fatalf("Put(conflict) error = %v, want %v", err, ErrOperationConflict)
	}

	ready := add
	ready.State = StateReady
	ready.Result = []byte("result")
	if err := store.Put(context.Background(), ready); err != nil {
		t.Fatal(err)
	}

	invalid := ready
	invalid.State = StateAddPending
	invalid.Result = nil
	if err := store.Put(context.Background(), invalid); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("Put(invalid transition) error = %v, want %v", err, ErrInvalidTransition)
	}

	del := Record{
		Key:         key,
		OperationID: "del-3",
		Revision:    3,
		State:       StateDelPending,
		Request:     []byte("delete request"),
	}
	if err := store.Put(context.Background(), del); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(context.Background(), del); err != nil {
		t.Fatalf("identical retry: %v", err)
	}
}

func TestBoltJournalListIsScopedAndSorted(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "journal.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	records := []Record{
		{Key: Key{RuntimeID: "runtime-a", ContainerID: "sandbox-b", InterfaceName: "eth0"}, OperationID: "op-b", Revision: 1, State: StateAddPending, Request: []byte("b")},
		{Key: Key{RuntimeID: "runtime-a", ContainerID: "sandbox-a", InterfaceName: "net1"}, OperationID: "op-a2", Revision: 1, State: StateAddPending, Request: []byte("a2")},
		{Key: Key{RuntimeID: "runtime-a", ContainerID: "sandbox-a", InterfaceName: "eth0"}, OperationID: "op-a1", Revision: 1, State: StateAddPending, Request: []byte("a1")},
		{Key: Key{RuntimeID: "runtime-b", ContainerID: "sandbox-c", InterfaceName: "eth0"}, OperationID: "op-c", Revision: 1, State: StateAddPending, Request: []byte("c")},
	}
	for _, record := range records {
		if err := store.Put(context.Background(), record); err != nil {
			t.Fatal(err)
		}
	}

	got, err := store.List(context.Background(), "runtime-a")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("List returned %d records, want 3", len(got))
	}
	if got[0].Key.ContainerID != "sandbox-a" || got[0].Key.InterfaceName != "eth0" ||
		got[1].Key.ContainerID != "sandbox-a" || got[1].Key.InterfaceName != "net1" ||
		got[2].Key.ContainerID != "sandbox-b" {
		t.Fatalf("List returned records in unexpected order: %+v", got)
	}
}

func TestBoltJournalCopiesRecordBytes(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "journal.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	key := Key{RuntimeID: "runtime-a", ContainerID: "sandbox-a", InterfaceName: "eth0"}
	request := []byte("request")
	record := Record{
		Key:         key,
		OperationID: "add-1",
		Revision:    1,
		State:       StateAddPending,
		Request:     request,
	}
	if err := store.Put(context.Background(), record); err != nil {
		t.Fatal(err)
	}
	request[0] = 'X'

	got, err := store.Get(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Request, []byte("request")) {
		t.Fatalf("stored request was mutated: %q", got.Request)
	}

	got.Request[0] = 'Y'
	again, err := store.Get(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(again.Request, []byte("request")) {
		t.Fatalf("returned request aliases stored data: %q", again.Request)
	}
}

func TestBoltJournalGetNotFoundAndCanceledContext(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "journal.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	key := Key{RuntimeID: "runtime-a", ContainerID: "sandbox-a", InterfaceName: "eth0"}
	if _, err := store.Get(context.Background(), key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get(missing) error = %v, want %v", err, ErrNotFound)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := store.Put(ctx, Record{
		Key:         key,
		OperationID: "add-1",
		Revision:    1,
		State:       StateAddPending,
		Request:     []byte("request"),
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Put(canceled) error = %v, want %v", err, context.Canceled)
	}
}

func TestBoltJournalRejectsUnknownSchemaVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "journal.db")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	db, err := bolt.Open(path, 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	err = db.Update(func(tx *bolt.Tx) error {
		var version [8]byte
		binary.BigEndian.PutUint64(version[:], schemaVersion+1)
		return tx.Bucket([]byte(metadataBucket)).Put([]byte(schemaVersionKey), version[:])
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := Open(path); !errors.Is(err, ErrUnsupportedSchemaVersion) {
		t.Fatalf("Open(unknown schema) error = %v, want %v", err, ErrUnsupportedSchemaVersion)
	}
}

func TestBoltJournalRejectsMissingRequiredBucket(t *testing.T) {
	path := filepath.Join(t.TempDir(), "journal.db")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	db, err := bolt.Open(path, 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Update(func(tx *bolt.Tx) error {
		return tx.DeleteBucket([]byte(recordsBucket))
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := Open(path); !errors.Is(err, ErrUnsupportedSchemaVersion) {
		t.Fatalf("Open(missing bucket) error = %v, want %v", err, ErrUnsupportedSchemaVersion)
	}
}
