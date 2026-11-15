package integration_test

import (
	"context"
	"encoding/json"
	"net"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/arkeep-io/arkeep/server/internal/agentmanager"
	"github.com/arkeep-io/arkeep/server/internal/db"
	"github.com/arkeep-io/arkeep/server/internal/db/dbtest"
	"github.com/arkeep-io/arkeep/server/internal/filesync"
	grpcserver "github.com/arkeep-io/arkeep/server/internal/grpc"
	"github.com/arkeep-io/arkeep/server/internal/repositories"
	syncapi "github.com/arkeep-io/arkeep/shared/filesync"
	proto "github.com/arkeep-io/arkeep/shared/proto"
)

// File sync over the real gRPC service: what an agent advertises when it
// registers, the configuration it is sent on its job stream, and the status
// it reports back (ADR 0018).

const (
	syncHubDevice   = "HUBAAAA-HUBAAAA-HUBAAAA-HUBAAAA-HUBAAAA-HUBAAAA-HUBAAAA-HUBAAAA"
	syncSpokeDevice = "SPOKEAA-SPOKEAA-SPOKEAA-SPOKEAA-SPOKEAA-SPOKEAA-SPOKEAA-SPOKEAA"
	syncNewDevice   = "NEWAAAA-NEWAAAA-NEWAAAA-NEWAAAA-NEWAAAA-NEWAAAA-NEWAAAA-NEWAAAA"
	syncHubAddress  = "tcp://hub.example.com:22000"
)

type syncTestServer struct {
	addr      string
	agentRepo repositories.AgentRepository
	syncRepo  repositories.SyncRepository
	svc       *filesync.Service
}

// newSyncTestServer starts a gRPC server wired with the file-sync service.
func newSyncTestServer(t *testing.T) *syncTestServer {
	t.Helper()
	gdb := dbtest.New(t)
	agentRepo := repositories.NewAgentRepository(gdb)
	syncRepo := repositories.NewSyncRepository(gdb)
	agentMgr := agentmanager.New(zap.NewNop())
	svc := filesync.NewService(syncRepo, agentRepo, agentMgr, nil, zap.NewNop())

	srv := grpcserver.New(
		grpcserver.Config{SharedSecret: testAgentSecret, Sync: svc},
		agentMgr,
		agentRepo,
		repositories.NewJobRepository(gdb),
		repositories.NewSnapshotRepository(gdb),
		repositories.NewPolicyRepository(gdb),
		repositories.NewDestinationRepository(gdb),
		newTestHub(),
		zap.NewNop(),
	)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = srv.Serve(ctx, lis) }()
	t.Cleanup(func() {
		cancel()
		time.Sleep(50 * time.Millisecond) // let GracefulStop drain
	})
	return &syncTestServer{addr: lis.Addr().String(), agentRepo: agentRepo, syncRepo: syncRepo, svc: svc}
}

// syncAgent is a connected agent: registered, with its job stream open.
type syncAgent struct {
	id     uuid.UUID
	ctx    context.Context
	client proto.AgentServiceClient
	stream proto.AgentService_StreamJobsClient
}

// connectSyncAgent registers an agent advertising caps (nil: no file sync)
// and opens its job stream. agentID is empty on a first registration.
func connectSyncAgent(t *testing.T, addr, hostname, agentID string, caps *proto.SyncCapability) *syncAgent {
	t.Helper()
	client := newFakeAgent(t, addr).client
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	resp, err := client.Register(ctx, &proto.RegisterRequest{
		Hostname:     hostname,
		AgentId:      agentID,
		Capabilities: &proto.AgentCapabilities{Sync: caps},
	})
	if err != nil {
		t.Fatalf("Register %s: %v", hostname, err)
	}
	stream, err := client.StreamJobs(ctx, &proto.StreamJobsRequest{AgentId: resp.AgentId})
	if err != nil {
		t.Fatalf("StreamJobs %s: %v", hostname, err)
	}
	return &syncAgent{id: uuid.MustParse(resp.AgentId), ctx: ctx, client: client, stream: stream}
}

// nextConfig returns the next sync configuration on the agent's stream.
func (a *syncAgent) nextConfig(t *testing.T) syncapi.Config {
	t.Helper()
	type result struct {
		job *proto.JobAssignment
		err error
	}
	got := make(chan result, 1)
	go func() {
		job, err := a.stream.Recv()
		got <- result{job, err}
	}()
	select {
	case r := <-got:
		if r.err != nil {
			t.Fatalf("stream: %v", r.err)
		}
		if r.job.Type != proto.JobType_JOB_TYPE_SYNC_CONFIG {
			t.Fatalf("assignment type = %v, want a sync configuration", r.job.Type)
		}
		var cfg syncapi.Config
		if err := json.Unmarshal(r.job.Payload, &cfg); err != nil {
			t.Fatal(err)
		}
		return cfg
	case <-time.After(5 * time.Second):
		t.Fatal("no sync configuration received")
		return syncapi.Config{}
	}
}

func TestFileSync_RegisterConfigureAndReport(t *testing.T) {
	ts := newSyncTestServer(t)
	ctx := context.Background()

	hub := connectSyncAgent(t, ts.addr, "nas", "", &proto.SyncCapability{
		DeviceId: syncHubDevice, SyncthingVersion: "2.1.7", HubAddresses: []string{syncHubAddress},
	})
	spoke := connectSyncAgent(t, ts.addr, "laptop", "", &proto.SyncCapability{DeviceId: syncSpokeDevice, SyncthingVersion: "2.1.7"})

	// The capability is on record: this is what lets an admin pick the agents.
	record, err := ts.agentRepo.GetByID(ctx, hub.id)
	if err != nil {
		t.Fatal(err)
	}
	if record.SyncDeviceID != syncHubDevice || record.SyncHubAddresses != syncHubAddress || record.SyncVersion != "2.1.7" {
		t.Errorf("hub record = %q %q %q", record.SyncDeviceID, record.SyncHubAddresses, record.SyncVersion)
	}

	// Both are in no group yet and are told so when they connect.
	if cfg := hub.nextConfig(t); len(cfg.Folders) != 0 {
		t.Errorf("hub folders on connect = %d, want 0", len(cfg.Folders))
	}
	if cfg := spoke.nextConfig(t); len(cfg.Folders) != 0 {
		t.Errorf("spoke folders on connect = %d, want 0", len(cfg.Folders))
	}

	// An admin creates a group (the REST API does exactly this, then pushes).
	group := &db.SyncGroup{Name: "Docs", FolderID: "arkeep-docs", Password: db.EncryptedString("folder-secret"), IgnorePatterns: "[]"}
	hubMember := &db.SyncGroupMember{AgentID: hub.id, Role: syncapi.RoleHub, Mode: syncapi.ModeSendReceive, Bootstrapped: true, ConflictPaths: "[]"}
	if err := ts.syncRepo.CreateGroup(ctx, group, hubMember); err != nil {
		t.Fatal(err)
	}
	member := &db.SyncGroupMember{GroupID: group.ID, AgentID: spoke.id, Role: syncapi.RoleSpoke, Path: "/home/me/docs", Mode: syncapi.ModeSendReceive, ConflictPaths: "[]"}
	if err := ts.syncRepo.CreateMember(ctx, member); err != nil {
		t.Fatal(err)
	}
	ts.svc.PushAgents(ctx, hub.id, spoke.id)

	hubCfg := hub.nextConfig(t)
	if len(hubCfg.Folders) != 1 || hubCfg.Folders[0].Password != "" ||
		len(hubCfg.Folders[0].Devices) != 1 || hubCfg.Folders[0].Devices[0].DeviceID != syncSpokeDevice {
		t.Errorf("hub configuration = %+v, want the folder without a password, shared with the spoke", hubCfg.Folders)
	}
	spokeCfg := spoke.nextConfig(t)
	if len(spokeCfg.Folders) != 1 {
		t.Fatalf("spoke folders = %d, want 1", len(spokeCfg.Folders))
	}
	f := spokeCfg.Folders[0]
	if f.Password != "folder-secret" || f.Path != "/home/me/docs" || f.Bootstrapped ||
		len(f.Devices) != 1 || f.Devices[0].DeviceID != syncHubDevice || f.Devices[0].Addresses[0] != syncHubAddress {
		t.Errorf("spoke folder = %+v", f)
	}

	// The spoke reports its initial sync as done: the server records it and
	// sends the configuration again, now bootstrapped.
	_, err = spoke.client.ReportSyncStatus(spoke.ctx, &proto.SyncStatusReport{
		AgentId: spoke.id.String(),
		Folders: []*proto.SyncFolderStatus{{
			FolderId: "arkeep-docs", Generation: f.Generation, State: syncapi.StateIdle, GlobalBytes: 2048, HubConnected: true, Bootstrapped: true,
		}},
	})
	if err != nil {
		t.Fatalf("ReportSyncStatus: %v", err)
	}
	stored, err := ts.syncRepo.GetMember(ctx, member.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.State != syncapi.StateIdle || stored.GlobalBytes != 2048 || !stored.HubConnected || !stored.Bootstrapped || stored.LastSyncedAt == nil {
		t.Errorf("stored member = %+v", stored)
	}
	if cfg := spoke.nextConfig(t); !cfg.Folders[0].Bootstrapped {
		t.Error("the spoke was not told its bootstrap is on record")
	}

	// The laptop is reinstalled: same agent, new Syncthing identity. Its
	// membership starts over and the hub learns the new device ID.
	connectSyncAgent(t, ts.addr, "laptop", spoke.id.String(), &proto.SyncCapability{DeviceId: syncNewDevice})
	if stored, _ := ts.syncRepo.GetMember(ctx, member.ID); stored.Bootstrapped {
		t.Error("a new device ID did not restart the bootstrap")
	}
	if cfg := hub.nextConfig(t); cfg.Folders[0].Devices[0].DeviceID != syncNewDevice {
		t.Errorf("hub was not sent the new device ID: %+v", cfg.Folders[0].Devices)
	}
}

// An agent that does not advertise file sync predates it or has it turned
// off: it must never be sent an assignment it cannot handle.
func TestFileSync_AgentWithoutSyncIsLeftAlone(t *testing.T) {
	ts := newSyncTestServer(t)
	agent := connectSyncAgent(t, ts.addr, "old-agent", "", nil)

	// Give the connect hook time to run, then push explicitly as well.
	time.Sleep(200 * time.Millisecond)
	ts.svc.PushAgents(context.Background(), agent.id)

	got := make(chan *proto.JobAssignment, 1)
	go func() {
		if job, err := agent.stream.Recv(); err == nil {
			got <- job
		}
	}()
	select {
	case job := <-got:
		t.Errorf("an agent without file sync was sent %v", job.Type)
	case <-time.After(500 * time.Millisecond):
	}

	record, err := ts.agentRepo.GetByID(context.Background(), agent.id)
	if err != nil {
		t.Fatal(err)
	}
	if record.SyncDeviceID != "" {
		t.Errorf("sync device ID = %q, want empty", record.SyncDeviceID)
	}
}

// What an agent advertises is not trusted: a malformed device ID or address
// is dropped instead of being handed to its peers.
func TestFileSync_MalformedCapabilityIsIgnored(t *testing.T) {
	ts := newSyncTestServer(t)
	ctx := context.Background()

	bad := connectSyncAgent(t, ts.addr, "bad-id", "", &proto.SyncCapability{DeviceId: "not-a-device-id", HubAddresses: []string{syncHubAddress}})
	record, err := ts.agentRepo.GetByID(ctx, bad.id)
	if err != nil {
		t.Fatal(err)
	}
	if record.SyncDeviceID != "" || record.SyncHubAddresses != "" {
		t.Errorf("malformed device ID accepted: %q %q", record.SyncDeviceID, record.SyncHubAddresses)
	}

	addr := connectSyncAgent(t, ts.addr, "bad-addr", "", &proto.SyncCapability{
		DeviceId: syncHubDevice, HubAddresses: []string{"relay://evil.example.com:443", syncHubAddress},
	})
	record, err = ts.agentRepo.GetByID(ctx, addr.id)
	if err != nil {
		t.Fatal(err)
	}
	if record.SyncHubAddresses != syncHubAddress {
		t.Errorf("hub addresses = %q, want only the well-formed one", record.SyncHubAddresses)
	}
}
