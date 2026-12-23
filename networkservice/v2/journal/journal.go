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
	"errors"
	"time"
)

var (
	// ErrNotFound indicates that no journal record exists for an attachment.
	ErrNotFound = errors.New("attachment not found")
	// ErrStaleRevision indicates that a write has an older revision.
	ErrStaleRevision = errors.New("stale attachment revision")
	// ErrOperationConflict indicates reuse of an operation ID with different data.
	ErrOperationConflict = errors.New("conflicting operation")
	// ErrInvalidTransition indicates a write that violates the attachment state machine.
	ErrInvalidTransition = errors.New("invalid attachment state transition")
	// ErrUnsupportedSchemaVersion indicates an unknown or malformed journal schema.
	ErrUnsupportedSchemaVersion = errors.New("unsupported journal schema version")
)

// State describes the last durable attachment lifecycle state.
type State string

const (
	// StateAddPending is committed before invoking provider setup.
	StateAddPending State = "add_pending"
	// StateReady means setup completed and its result is journaled.
	StateReady State = "ready"
	// StateDelPending is committed before invoking provider cleanup.
	StateDelPending State = "del_pending"
	// StateDeleted means cleanup completed.
	StateDeleted State = "deleted"
)

// Key identifies a network attachment within a runtime.
type Key struct {
	RuntimeID     string `json:"runtime_id"`
	ContainerID   string `json:"container_id"`
	InterfaceName string `json:"interface_name"`
}

// Record is the durable state needed to resume an attachment operation.
type Record struct {
	Key         Key       `json:"key"`
	OperationID string    `json:"operation_id"`
	Revision    uint64    `json:"revision"`
	State       State     `json:"state"`
	Request     []byte    `json:"request"`
	Result      []byte    `json:"result,omitempty"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// Journal stores durable per-attachment operation state. Put is idempotent
// for an identical record and validates revisions and state transitions.
type Journal interface {
	Get(context.Context, Key) (Record, error)
	List(context.Context, string) ([]Record, error)
	Put(context.Context, Record) error
	Close() error
}

func validateRecord(record Record) error {
	if record.Key.RuntimeID == "" || record.Key.ContainerID == "" || record.Key.InterfaceName == "" {
		return errors.New("runtime ID, container ID, and interface name are required")
	}
	if record.OperationID == "" {
		return errors.New("operation ID is required")
	}
	if record.Revision == 0 {
		return errors.New("revision must be greater than zero")
	}
	if len(record.Request) == 0 {
		return errors.New("operation request is required")
	}
	switch record.State {
	case StateAddPending, StateReady, StateDelPending, StateDeleted:
		return nil
	default:
		return errors.New("invalid attachment state")
	}
}

func validateTransition(current, next Record) error {
	if next.Revision < current.Revision {
		return ErrStaleRevision
	}
	if next.Revision == current.Revision {
		if next.OperationID != current.OperationID || !bytes.Equal(next.Request, current.Request) {
			return ErrOperationConflict
		}
		if next.State == current.State && bytes.Equal(next.Result, current.Result) {
			return nil
		}
		if current.State == StateAddPending && next.State == StateReady {
			return nil
		}
		if current.State == StateDelPending && next.State == StateDeleted && len(next.Result) == 0 {
			return nil
		}
		return ErrInvalidTransition
	}

	if next.OperationID == current.OperationID {
		return ErrOperationConflict
	}
	switch current.State {
	case StateAddPending, StateReady:
		if next.State == StateDelPending {
			return nil
		}
	case StateDeleted:
		if next.State == StateAddPending || next.State == StateDelPending {
			return nil
		}
	}
	return ErrInvalidTransition
}

func cloneRecord(record Record) Record {
	record.Request = append([]byte(nil), record.Request...)
	record.Result = append([]byte(nil), record.Result...)
	return record
}
