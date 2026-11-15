package connection

import (
	"context"
	"sync"
	"testing"

	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"

	"github.com/arkeep-io/arkeep/agent/internal/executor"
	"github.com/arkeep-io/arkeep/shared/filesync"
	proto "github.com/arkeep-io/arkeep/shared/proto"
)

// fakeSync records what the connection manager hands to the sync service.
type fakeSync struct {
	mu      sync.Mutex
	configs []filesync.Config
	actions chan filesync.Action
}

func (s *fakeSync) DeviceID() string       { return "DEVICE-ID" }
func (s *fakeSync) Version() string        { return "2.1.7" }
func (s *fakeSync) HubAddresses() []string { return []string{"tcp://hub.example.com:22000"} }

func (s *fakeSync) ApplyConfig(cfg filesync.Config) {
	s.mu.Lock()
	s.configs = append(s.configs, cfg)
	s.mu.Unlock()
}

func (s *fakeSync) Action(_ context.Context, a filesync.Action) error {
	s.actions <- a
	return nil
}

// syncAgentClient records registrations and sync status reports.
type syncAgentClient struct {
	fakeAgentClient
	registered *proto.RegisterRequest
	reports    []*proto.SyncStatusReport
	reportErr  error
}

func (c *syncAgentClient) Register(_ context.Context, r *proto.RegisterRequest, _ ...grpc.CallOption) (*proto.RegisterResponse, error) {
	c.registered = r
	return &proto.RegisterResponse{AgentId: "agent-1", AgentName: "agent"}, nil
}

func (c *syncAgentClient) ReportSyncStatus(_ context.Context, r *proto.SyncStatusReport, _ ...grpc.CallOption) (*proto.SyncStatusResponse, error) {
	c.reports = append(c.reports, r)
	return &proto.SyncStatusResponse{}, c.reportErr
}

// TestRegister_AdvertisesSync checks that the sync capability is advertised
// only by an agent started with file sync: without it the server must see
// nothing, so it never sends a sync configuration.
func TestRegister_AdvertisesSync(t *testing.T) {
	cases := []struct {
		name string
		sync SyncService
		want bool
	}{
		{"sync enabled", &fakeSync{}, true},
		{"sync disabled", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := &syncAgentClient{}
			m := &Manager{cfg: Config{StateDir: t.TempDir(), Hostname: "host", Sync: tc.sync}, logger: zap.NewNop()}
			if _, _, err := m.register(context.Background(), client); err != nil {
				t.Fatal(err)
			}
			got := client.registered.Capabilities.GetSync()
			if (got != nil) != tc.want {
				t.Fatalf("sync capability advertised = %v, want %v", got != nil, tc.want)
			}
			if tc.want && (got.DeviceId != "DEVICE-ID" || got.SyncthingVersion != "2.1.7" || len(got.HubAddresses) != 1) {
				t.Errorf("sync capability = %v", got)
			}
		})
	}
}

// TestJobStreamLoop_Sync checks that sync assignments reach the sync service
// and never the executor, and that an agent without file sync ignores them.
func TestJobStreamLoop_Sync(t *testing.T) {
	assignments := func() []*proto.JobAssignment {
		return []*proto.JobAssignment{
			{JobId: "c1", Type: proto.JobType_JOB_TYPE_SYNC_CONFIG, Payload: []byte(`{"folders":[{"folder_id":"arkeep-docs","role":"spoke","path":"/data","devices":[]}]}`)},
			{JobId: "c2", Type: proto.JobType_JOB_TYPE_SYNC_CONFIG, Payload: []byte(`{not json`)},
			// Without an explicit list these would read as "sync nothing".
			{JobId: "c3", Type: proto.JobType_JOB_TYPE_SYNC_CONFIG, Payload: []byte(`{}`)},
			{JobId: "c4", Type: proto.JobType_JOB_TYPE_SYNC_CONFIG, Payload: []byte(`{"folders":null}`)},
			{JobId: "c5", Type: proto.JobType_JOB_TYPE_SYNC_CONFIG, Payload: []byte(`null`)},
			{JobId: "a1", Type: proto.JobType_JOB_TYPE_SYNC_ACTION, Payload: []byte(`{"folder_id":"arkeep-docs","action":"rescan"}`)},
		}
	}

	t.Run("sync enabled", func(t *testing.T) {
		svc := &fakeSync{actions: make(chan filesync.Action, 1)}
		client := &fakeAgentClient{stream: &fakeJobStream{assignments: assignments()}}
		m := &Manager{cfg: Config{Sync: svc}, exec: executor.New(nil, nil, nil, zap.NewNop(), "", ""), logger: zap.NewNop()}

		_ = m.jobStreamLoop(context.Background(), client, "agent-1")

		// A malformed configuration is dropped whole: applying part of it, or
		// reading it as empty, would remove folders the server still wants.
		if len(svc.configs) != 1 || len(svc.configs[0].Folders) != 1 || svc.configs[0].Folders[0].Path != "/data" {
			t.Errorf("configs applied = %+v, want the one valid configuration", svc.configs)
		}
		if a := <-svc.actions; a.FolderID != "arkeep-docs" || a.Action != filesync.ActionRescan {
			t.Errorf("action = %+v", a)
		}
		if len(client.statuses) != 0 {
			t.Errorf("a sync assignment was reported as a job: %v", client.statuses)
		}
	})

	t.Run("sync disabled", func(t *testing.T) {
		client := &fakeAgentClient{stream: &fakeJobStream{assignments: assignments()}}
		m := &Manager{exec: executor.New(nil, nil, nil, zap.NewNop(), "", ""), logger: zap.NewNop()}
		_ = m.jobStreamLoop(context.Background(), client, "agent-1")
		if len(client.statuses) != 0 {
			t.Errorf("a sync assignment was reported as a job: %v", client.statuses)
		}
	})
}

func TestReportSyncStatus(t *testing.T) {
	folders := []filesync.FolderStatus{{
		FolderID: "arkeep-docs", Generation: "gen-1", State: filesync.StateSyncing, NeedItems: 2, NeedBytes: 10, GlobalBytes: 100,
		Conflicts: 1, ConflictPaths: []string{"a.sync-conflict-x.txt"}, HubConnected: true, Bootstrapped: true,
	}}

	t.Run("sends every field", func(t *testing.T) {
		client := &syncAgentClient{}
		m := &Manager{logger: zap.NewNop(), client: client, agentID: "agent-1", sessionCtx: context.Background()}
		if err := m.ReportSyncStatus(context.Background(), folders); err != nil {
			t.Fatal(err)
		}
		got := client.reports[0]
		f := got.Folders[0]
		if got.AgentId != "agent-1" || f.FolderId != "arkeep-docs" || f.Generation != "gen-1" || f.State != filesync.StateSyncing || f.NeedItems != 2 ||
			f.NeedBytes != 10 || f.GlobalBytes != 100 || f.Conflicts != 1 || len(f.ConflictPaths) != 1 || !f.HubConnected || !f.Bootstrapped {
			t.Errorf("report = %v", got)
		}
	})

	t.Run("not connected is an error, so the status is sent again later", func(t *testing.T) {
		m := &Manager{logger: zap.NewNop()}
		if err := m.ReportSyncStatus(context.Background(), folders); err == nil {
			t.Error("no error while disconnected")
		}
	})

	t.Run("a server without file sync is not an error", func(t *testing.T) {
		client := &syncAgentClient{reportErr: grpcstatus.Error(codes.Unimplemented, "unknown method ReportSyncStatus")}
		m := &Manager{logger: zap.NewNop(), client: client, agentID: "agent-1", sessionCtx: context.Background()}
		if err := m.ReportSyncStatus(context.Background(), folders); err != nil {
			t.Errorf("err = %v, want nil", err)
		}
	})
}
