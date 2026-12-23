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
	"encoding/json"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

type recordingService struct {
	UnimplementedNetworkServiceServer
	requests  chan proto.Message
	addResult *NetworkResult
	addErr    error
}

func (s *recordingService) GetCapabilities(_ context.Context, req *GetCapabilitiesRequest) (*GetCapabilitiesResponse, error) {
	s.requests <- req
	return &GetCapabilitiesResponse{SupportedVersions: []string{"v2"}, Capabilities: []string{"check"}}, nil
}

func (s *recordingService) GetStatus(_ context.Context, req *StatusRequest) (*StatusResponse, error) {
	s.requests <- req
	return &StatusResponse{Reason: "recovering", Message: "pending cleanup"}, nil
}

func (s *recordingService) Add(_ context.Context, req *AddRequest) (*AddResponse, error) {
	s.requests <- req
	if s.addErr != nil {
		return nil, s.addErr
	}
	return &AddResponse{Result: s.addResult}, nil
}

func (s *recordingService) Del(_ context.Context, req *DelRequest) (*DelResponse, error) {
	s.requests <- req
	return &DelResponse{}, nil
}

func (s *recordingService) Check(_ context.Context, req *CheckRequest) (*CheckResponse, error) {
	s.requests <- req
	return &CheckResponse{}, nil
}

func (s *recordingService) GC(_ context.Context, req *GCRequest) (*GCResponse, error) {
	s.requests <- req
	return &GCResponse{}, nil
}

func (s *recordingService) GetAttachment(_ context.Context, req *GetAttachmentRequest) (*GetAttachmentResponse, error) {
	s.requests <- req
	return &GetAttachmentResponse{State: AttachmentState_ATTACHMENT_STATE_READY, Revision: 7, Result: s.addResult}, nil
}

func newTestWrapper(t *testing.T, service *recordingService) *Client {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Unix-domain sockets are not supported by this test")
	}
	dir, err := os.MkdirTemp("", "cni-net-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Remove(dir); err != nil {
			t.Errorf("remove socket directory: %v", err)
		}
	})
	path := filepath.Join(dir, "service.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	RegisterNetworkServiceServer(server, service)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	client, err := NewClient(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := client.Close(); err != nil {
			t.Errorf("close client: %v", err)
		}
	})
	return client
}

func TestClientLifecycle(t *testing.T) {
	wireResult := &NetworkResult{
		Interfaces: []*NetworkInterface{{Name: "eth0", MacAddress: "02:00:00:00:00:01", Mtu: 1500}},
		Addresses:  []*IPAddress{{InterfaceName: "eth0", Cidr: "192.0.2.10/24", Gateway: "192.0.2.1"}, {InterfaceName: "eth0", Cidr: "2001:db8::10/64"}},
		Routes:     []*Route{{DestinationCidr: "0.0.0.0/0", Gateway: "192.0.2.1", InterfaceName: "eth0"}},
		Dns:        &DNSConfig{Servers: []string{"192.0.2.53"}, SearchDomains: []string{"example.test"}},
		Devices: []*DeviceRequirement{
			{CdiDevices: []string{"vendor.example/rdma=dev0"}, Target: &DeviceRequirement_ContainerNames{ContainerNames: &ContainerNames{Names: []string{"app"}}}},
			{CdiDevices: []string{"vendor.example/net=dev1"}, Target: &DeviceRequirement_AllContainers{AllContainers: true}},
		},
	}
	service := &recordingService{requests: make(chan proto.Message, 10), addResult: wireResult}
	client := newTestWrapper(t, service)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	caps, err := client.GetCapabilities(ctx)
	if err != nil || !reflect.DeepEqual(caps.SupportedVersions, []string{"v2"}) {
		t.Fatalf("GetCapabilities = %+v, %v", caps, err)
	}
	<-service.requests
	readiness, err := client.GetStatus(ctx, "runtime-a")
	if err != nil || readiness.Ready || readiness.Reason != "recovering" {
		t.Fatalf("GetStatus = %+v, %v", readiness, err)
	}
	<-service.requests

	key := AttachmentRef{RuntimeID: "runtime-a", ContainerID: "sandbox-a", InterfaceName: "eth0"}
	sandbox := SandboxInfo{ID: key.ContainerID, NetworkNamespacePath: "/run/netns/test", PortMappings: []PortMappingInfo{{HostPort: 8080, ContainerPort: 80, Protocol: TCP}}}
	network := NetworkInfo{CNIVersion: "1.1.0", Name: "test", ConfigType: "application/json", Config: []byte(`{"name":"test"}`)}
	runtimeInfo := RuntimeInfo{Args: map[string]string{"K8S_POD_NAME": "pod"}, CapabilityArgs: map[string]json.RawMessage{"portMappings": json.RawMessage(`[{"hostPort":8080}]`)}}
	op := OperationInfo{Attachment: key, ID: "add-1", Revision: 1}
	result, err := client.Add(ctx, AddParams{Operation: op, Sandbox: sandbox, Network: network, Runtime: runtimeInfo})
	if err != nil {
		t.Fatal(err)
	}
	request := (<-service.requests).(*AddRequest)
	if request.Operation.OperationId != "add-1" || request.Operation.Revision != 1 ||
		request.Sandbox.PortMappings[0].Protocol != PortProtocol_PORT_PROTOCOL_TCP ||
		string(request.Runtime.CapabilityArgs["portMappings"]) != `[{"hostPort":8080}]` {
		t.Fatalf("unexpected Add request: %v", request)
	}
	if result.Addresses[0].CIDR != netip.MustParsePrefix("192.0.2.10/24") ||
		result.Addresses[1].CIDR != netip.MustParsePrefix("2001:db8::10/64") ||
		result.Devices[0].ContainerNames[0] != "app" || !result.Devices[1].AllContainers {
		t.Fatalf("unexpected result: %+v", result)
	}

	if err := client.Check(ctx, CheckParams{Attachment: key, Sandbox: sandbox, Network: network, Runtime: runtimeInfo, PreviousResult: result}); err != nil {
		t.Fatal(err)
	}
	check := (<-service.requests).(*CheckRequest)
	if !proto.Equal(check.PreviousResult, wireResult) {
		t.Fatalf("CHECK result changed: got %v, want %v", check.PreviousResult, wireResult)
	}

	op.ID, op.Revision = "del-1", 2
	if err := client.Del(ctx, DelParams{Operation: op, Network: network, Sandbox: sandbox, Runtime: runtimeInfo}); err != nil {
		t.Fatal(err)
	}
	del := (<-service.requests).(*DelRequest)
	if del.NetworkNamespacePath != "" || del.Sandbox.NetworkNamespacePath != "" || del.PreviousResult != nil || string(del.Network.Config) != string(network.Config) {
		t.Fatalf("unexpected DEL request: %v", del)
	}
	op.ID, op.Revision = "del-2", 3
	if err := client.Del(ctx, DelParams{Operation: op, NetworkNamespacePath: "/run/netns/test", PreviousResult: result, Network: network, Sandbox: sandbox, Runtime: runtimeInfo}); err != nil {
		t.Fatal(err)
	}
	del = (<-service.requests).(*DelRequest)
	if del.Sandbox.NetworkNamespacePath != del.NetworkNamespacePath || !proto.Equal(del.PreviousResult, wireResult) {
		t.Fatalf("DEL previous result or namespace changed: %v", del)
	}

	if err := client.GC(ctx, GCParams{RuntimeID: key.RuntimeID, ValidAttachments: []ValidAttachmentInfo{{Attachment: key, Network: network, Runtime: runtimeInfo}}}); err != nil {
		t.Fatal(err)
	}
	gc := (<-service.requests).(*GCRequest)
	if gc.RuntimeId != key.RuntimeID || len(gc.ValidAttachments) != 1 || gc.ValidAttachments[0].Attachment.ContainerId != key.ContainerID {
		t.Fatalf("unexpected GC request: %v", gc)
	}
	if err := client.GC(ctx, GCParams{RuntimeID: key.RuntimeID, ValidAttachments: []ValidAttachmentInfo{}}); err != nil {
		t.Fatalf("GC with explicitly empty inventory: %v", err)
	}
	<-service.requests

	attachment, err := client.GetAttachment(ctx, key)
	if err != nil || attachment.State != Ready || attachment.Revision != 7 || !reflect.DeepEqual(attachment.Result, result) {
		t.Fatalf("GetAttachment = %+v, %v", attachment, err)
	}
	<-service.requests
}

func TestClientReturnsRPCAndConversionErrors(t *testing.T) {
	service := &recordingService{requests: make(chan proto.Message, 10), addErr: status.Error(codes.Unavailable, "unavailable")}
	client := newTestWrapper(t, service)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	params := AddParams{Operation: OperationInfo{Attachment: AttachmentRef{RuntimeID: "r", ContainerID: "c", InterfaceName: "eth0"}, ID: "op", Revision: 1}}

	if _, err := client.Add(ctx, params); status.Code(err) != codes.Unavailable {
		t.Fatalf("RPC error = %v, want Unavailable", err)
	}
	<-service.requests
	service.addErr = nil
	service.addResult = &NetworkResult{Addresses: []*IPAddress{{Cidr: "not-a-prefix"}}}
	if _, err := client.Add(ctx, params); err == nil || !strings.Contains(err.Error(), "address 0 CIDR") {
		t.Fatalf("invalid result error = %v", err)
	}
	<-service.requests
	service.addResult = nil
	if _, err := client.Add(ctx, params); err == nil || !strings.Contains(err.Error(), "network result is missing") {
		t.Fatalf("missing result error = %v", err)
	}
	<-service.requests
	if _, err := client.GetAttachment(ctx, params.Operation.Attachment); err == nil || !strings.Contains(err.Error(), "ready attachment has no result") {
		t.Fatalf("ready attachment without result error = %v", err)
	}
	<-service.requests

	params.Runtime.CapabilityArgs = map[string]json.RawMessage{"invalid": json.RawMessage(`{`)}
	if _, err := client.Add(ctx, params); err == nil || !strings.Contains(err.Error(), "invalid") {
		t.Fatalf("invalid capability error = %v", err)
	}
	if err := client.GC(ctx, GCParams{RuntimeID: "r", ValidAttachments: []ValidAttachmentInfo{{Attachment: AttachmentRef{RuntimeID: "other"}}}}); err == nil {
		t.Fatal("GC accepted another runtime's attachment")
	}
	if err := client.GC(ctx, GCParams{RuntimeID: "r"}); err == nil {
		t.Fatal("GC accepted an unspecified inventory")
	}
	select {
	case req := <-service.requests:
		t.Fatalf("invalid request reached service: %v", req)
	default:
	}
}

func TestResultDeviceTargets(t *testing.T) {
	for _, target := range []isDeviceRequirement_Target{
		nil,
		&DeviceRequirement_AllContainers{AllContainers: false},
		&DeviceRequirement_ContainerNames{ContainerNames: &ContainerNames{}},
	} {
		_, err := resultFromMessage(&NetworkResult{Devices: []*DeviceRequirement{{CdiDevices: []string{"vendor.example/test=device"}, Target: target}}})
		if err == nil {
			t.Fatalf("accepted invalid device target %v", target)
		}
	}
	if _, err := optionalResultMessage(&Result{Devices: []DeviceInfo{{CDIDevices: []string{"vendor.example/test=device"}, AllContainers: true, ContainerNames: []string{"app"}}}}); err == nil {
		t.Fatal("accepted conflicting device targets")
	}
	if _, err := resultFromMessage(&NetworkResult{Devices: []*DeviceRequirement{{Target: &DeviceRequirement_AllContainers{AllContainers: true}}}}); err == nil {
		t.Fatal("accepted a device requirement without CDI references")
	}
}
