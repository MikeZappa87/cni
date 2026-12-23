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
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"time"

	bolt "go.etcd.io/bbolt"
)

const (
	schemaVersion    uint64 = 1
	recordsBucket           = "attachments"
	metadataBucket          = "metadata"
	schemaVersionKey        = "schema_version"
)

// BoltJournal stores attachment records in a single-writer bbolt database.
type BoltJournal struct {
	db *bolt.DB
}

var _ Journal = (*BoltJournal)(nil)

// Open opens or initializes a bbolt journal at an absolute path.
func Open(path string) (*BoltJournal, error) {
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("journal path must be absolute: %q", path)
	}

	db, err := bolt.Open(path, 0o600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		return nil, fmt.Errorf("open bbolt journal: %w", err)
	}

	journal := &BoltJournal{db: db}
	if err := journal.initialize(); err != nil {
		if closeErr := db.Close(); closeErr != nil {
			return nil, errors.Join(err, fmt.Errorf("close bbolt journal after initialization failure: %w", closeErr))
		}
		return nil, err
	}
	return journal, nil
}

func (j *BoltJournal) initialize() error {
	err := j.db.Update(func(tx *bolt.Tx) error {
		meta := tx.Bucket([]byte(metadataBucket))
		records := tx.Bucket([]byte(recordsBucket))
		if meta == nil && records == nil {
			if key, _ := tx.Cursor().First(); key != nil {
				return fmt.Errorf("%w: unexpected bucket %q", ErrUnsupportedSchemaVersion, key)
			}
			var err error
			meta, err = tx.CreateBucket([]byte(metadataBucket))
			if err != nil {
				return fmt.Errorf("create metadata bucket: %w", err)
			}
			if _, err := tx.CreateBucket([]byte(recordsBucket)); err != nil {
				return fmt.Errorf("create attachments bucket: %w", err)
			}
			var encoded [8]byte
			binary.BigEndian.PutUint64(encoded[:], schemaVersion)
			if err := meta.Put([]byte(schemaVersionKey), encoded[:]); err != nil {
				return fmt.Errorf("write journal schema version: %w", err)
			}
			return nil
		}
		if meta == nil || records == nil {
			return fmt.Errorf("%w: required bucket missing", ErrUnsupportedSchemaVersion)
		}

		version := meta.Get([]byte(schemaVersionKey))
		if version == nil {
			return fmt.Errorf("%w: schema version missing", ErrUnsupportedSchemaVersion)
		}
		if len(version) != 8 {
			return fmt.Errorf("%w: invalid schema version encoding", ErrUnsupportedSchemaVersion)
		}
		found := binary.BigEndian.Uint64(version)
		if found != schemaVersion {
			return fmt.Errorf("%w: found %d, support %d", ErrUnsupportedSchemaVersion, found, schemaVersion)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("initialize bbolt journal: %w", err)
	}
	return nil
}

func (j *BoltJournal) Get(ctx context.Context, key Key) (Record, error) {
	if err := ctx.Err(); err != nil {
		return Record{}, err
	}
	encodedKey, err := encodeKey(key)
	if err != nil {
		return Record{}, err
	}

	var record Record
	err = j.db.View(func(tx *bolt.Tx) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		data := tx.Bucket([]byte(recordsBucket)).Get(encodedKey)
		if data == nil {
			return ErrNotFound
		}
		if err := json.Unmarshal(data, &record); err != nil {
			return fmt.Errorf("decode journal record: %w", err)
		}
		if err := validateStoredRecord(encodedKey, record); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return Record{}, err
	}
	return cloneRecord(record), nil
}

func (j *BoltJournal) List(ctx context.Context, runtimeID string) ([]Record, error) {
	if runtimeID == "" {
		return nil, errors.New("runtime ID is required")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var records []Record
	err := j.db.View(func(tx *bolt.Tx) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return tx.Bucket([]byte(recordsBucket)).ForEach(func(key, data []byte) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			var record Record
			if err := json.Unmarshal(data, &record); err != nil {
				return fmt.Errorf("decode journal record: %w", err)
			}
			if err := validateStoredRecord(key, record); err != nil {
				return err
			}
			if record.Key.RuntimeID == runtimeID {
				records = append(records, cloneRecord(record))
			}
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(records, func(i, k int) bool {
		if records[i].Key.ContainerID != records[k].Key.ContainerID {
			return records[i].Key.ContainerID < records[k].Key.ContainerID
		}
		return records[i].Key.InterfaceName < records[k].Key.InterfaceName
	})
	return records, nil
}

func (j *BoltJournal) Put(ctx context.Context, record Record) error {
	if err := validateRecord(record); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	encodedKey, err := encodeKey(record.Key)
	if err != nil {
		return err
	}
	err = j.db.Update(func(tx *bolt.Tx) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		bucket := tx.Bucket([]byte(recordsBucket))
		currentData := bucket.Get(encodedKey)
		if currentData != nil {
			var current Record
			if err := json.Unmarshal(currentData, &current); err != nil {
				return fmt.Errorf("decode existing journal record: %w", err)
			}
			if err := validateStoredRecord(encodedKey, current); err != nil {
				return fmt.Errorf("validate existing journal record: %w", err)
			}
			if err := validateTransition(current, record); err != nil {
				return err
			}
			if record.Revision == current.Revision &&
				record.State == current.State &&
				bytes.Equal(record.Result, current.Result) {
				return nil
			}
		} else if record.State != StateAddPending && record.State != StateDelPending {
			return ErrInvalidTransition
		}

		record.UpdatedAt = time.Now().UTC()
		data, err := json.Marshal(record)
		if err != nil {
			return fmt.Errorf("encode journal record: %w", err)
		}
		if err := bucket.Put(encodedKey, data); err != nil {
			return fmt.Errorf("write journal record: %w", err)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("write journal record: %w", err)
	}
	return nil
}

func (j *BoltJournal) Close() error {
	if err := j.db.Close(); err != nil {
		return fmt.Errorf("close bbolt journal: %w", err)
	}
	return nil
}

func encodeKey(key Key) ([]byte, error) {
	if key.RuntimeID == "" || key.ContainerID == "" || key.InterfaceName == "" {
		return nil, errors.New("runtime ID, container ID, and interface name are required")
	}
	encoded, err := json.Marshal(key)
	if err != nil {
		return nil, fmt.Errorf("encode attachment key: %w", err)
	}
	return encoded, nil
}

func validateStoredRecord(key []byte, record Record) error {
	if err := validateRecord(record); err != nil {
		return fmt.Errorf("validate journal record: %w", err)
	}
	storedKey, err := encodeKey(record.Key)
	if err != nil {
		return fmt.Errorf("validate journal record key: %w", err)
	}
	if !bytes.Equal(storedKey, key) {
		return errors.New("journal record key does not match its database key")
	}
	return nil
}
