package agentgrpc

import (
	"context"
	"crypto/tls"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/moeryomenko/cluster-api-hypervisor/api/agent/v1"
	"github.com/moeryomenko/cluster-api-hypervisor/internal/agent/inventory"
	"github.com/moeryomenko/cluster-api-hypervisor/internal/agent/snapshotfence"
	"github.com/moeryomenko/cluster-api-hypervisor/internal/hostagent"
)

type snapshotBackendFixture struct{}

func (snapshotBackendFixture) Units(context.Context, snapshotfence.Scope) ([]snapshotfence.Unit, error) {
	return nil, nil
}

func (snapshotBackendFixture) Hold(context.Context, snapshotfence.Request, []snapshotfence.Unit) error {
	return nil
}

func (snapshotBackendFixture) Verify(context.Context, snapshotfence.Request, []snapshotfence.Unit) error {
	return nil
}

func (snapshotBackendFixture) Release(context.Context, snapshotfence.Request, []snapshotfence.Unit) error {
	return nil
}

func snapshotClients(t *testing.T) (agentv1.HostAgentClient, agentv1.HostAgentClient) {
	t.Helper()

	fence, err := snapshotfence.Open(filepath.Join(t.TempDir(), "fence"), "physical-agent", snapshotBackendFixture{})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = fence.Close() })

	ca, key, pool := certificateAuthority(t)
	serverTLS := leafCertificate(t, ca, key, "agent.test", "", false)
	server := grpc.NewServer(
		grpc.Creds(credentials.NewTLS(ServerTLSConfig(serverTLS, pool))),
		grpc.ChainUnaryInterceptor(ManagerAuthInterceptor, SnapshotWriterInterceptor(fence)),
	)
	t.Cleanup(server.Stop)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = listener.Close() })

	inventoryFunc := func(context.Context, string, string) (inventory.DiskInventory, error) {
		return inventory.DiskInventory{Disks: []inventory.Disk{{
			InstallationID: "install-a", OwnerUID: "machine-a", NodeID: "node-a",
			Path: "/vms/snapshot.qcow2", Kind: "root", Attached: true,
		}}}, nil
	}

	agentv1.RegisterHostAgentServer(server, &Server{
		Host: &recordingAgent{}, Snapshot: SnapshotService{Fence: fence, Inventory: inventoryFunc},
	})
	go func() { _ = server.Serve(listener) }()

	dial := func(uri string) agentv1.HostAgentClient {
		cert := leafCertificate(t, ca, key, "", uri, true)

		conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{
			RootCAs: pool, ServerName: "agent.test", Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13,
		})))
		if err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() { _ = conn.Close() })

		return agentv1.NewHostAgentClient(conn)
	}

	return dial(ManagerSPIFFEURI), dial("spiffe://k8labs/provider/other")
}

func TestSnapshotRPCFenceAndInventory(t *testing.T) {
	manager, foreign := snapshotClients(t)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	req := &agentv1.SnapshotFenceRequest{
		InstallationId: "install-a", NodeId: "node-a", Token: strings.Repeat("a", 64),
		Generation: 1, ProtocolMajor: hostagent.ProtocolMajor,
	}

	if _, err := foreign.AcquireSnapshotFence(ctx, req); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("foreign identity acquire: %v", err)
	}

	if _, err := manager.GetSnapshotInventory(ctx, req); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("unfenced inventory: %v", err)
	}

	for range 2 {
		if _, err := manager.AcquireSnapshotFence(ctx, req); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := manager.EnsureVM(ctx, request()); status.Code(err) != codes.Unavailable {
		t.Fatalf("VM write during snapshot: %v", err)
	}

	probe := &agentv1.HealthRequest{ProtocolMajor: hostagent.ProtocolMajor}

	observation, err := manager.GetSnapshotFenceStatus(ctx, probe)
	if err != nil || observation.GetGeneration() != 1 ||
		observation.GetPhase() != agentv1.SnapshotFencePhase_SNAPSHOT_FENCE_PHASE_HELD {
		t.Fatalf("fence status: %v, %v", observation, err)
	}

	disks, err := manager.GetSnapshotInventory(ctx, req)
	if err != nil || len(disks.GetDisks()) != 1 || disks.GetDisks()[0].GetOwner().GetUid() != "machine-a" {
		t.Fatalf("held inventory: %v, %v", disks, err)
	}

	wrong := proto.CloneOf(req)

	wrong.Token = strings.Repeat("b", 64)
	if _, err := manager.ReleaseSnapshotFence(ctx, wrong); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("wrong token released snapshot fence: %v", err)
	}

	for range 2 {
		if _, err := manager.ReleaseSnapshotFence(ctx, req); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := manager.EnsureVM(ctx, request()); err != nil {
		t.Fatalf("VM write after release: %v", err)
	}
}
