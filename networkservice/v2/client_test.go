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

package networkservice

import (
	"context"
	"net"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"google.golang.org/grpc"
)

type testService struct {
	UnimplementedNetworkServiceServer
}

func (testService) GetStatus(context.Context, *StatusRequest) (*StatusResponse, error) {
	return &StatusResponse{Ready: true}, nil
}

func TestDialUnixSocket(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix-domain sockets are not supported by this test")
	}

	socketPath := filepath.Join(t.TempDir(), "network.sock")
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	RegisterNetworkServiceServer(server, testService{})
	go func() {
		_ = server.Serve(listener)
	}()
	t.Cleanup(server.Stop)

	conn, err := Dial(socketPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := conn.Close(); err != nil {
			t.Errorf("close client connection: %v", err)
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	response, err := NewNetworkServiceClient(conn).GetStatus(ctx, &StatusRequest{RuntimeId: "test-runtime"})
	if err != nil {
		t.Fatal(err)
	}
	if !response.GetReady() {
		t.Fatal("GetStatus returned not ready")
	}
}

func TestDialRequiresAbsoluteSocketPath(t *testing.T) {
	if _, err := Dial("relative/network.sock"); err == nil {
		t.Fatal("Dial accepted a relative socket path")
	}
}
