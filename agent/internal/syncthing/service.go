package syncthing

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/arkeep-io/arkeep/shared/filesync"
)

const (
	// driftInterval is how often the configuration of Syncthing is checked
	// against the desired state when nothing else triggers it: this is what
	// repairs a configuration changed behind the agent's back.
	driftInterval = 60 * time.Second
	// defaultMinInterval spaces the runs triggered by Syncthing events, which
	// come in bursts while a folder syncs.
	defaultMinInterval = 5 * time.Second
	// failureReportAfter is how long Syncthing may be down or refuse its
	// configuration before the folders are reported in error. A restart of
	// Syncthing is shorter than this.
	failureReportAfter = time.Minute
)

// Config configures the file-sync service of an agent.
type Config struct {
	// Binary is the path of the extracted Syncthing binary.
	Binary string
	// StateDir is the agent's state directory. Syncthing keeps its identity,
	// configuration and database in its "syncthing" subdirectory.
	StateDir string
	// HubAddresses are the addresses ("tcp://host:22000") spokes dial this
	// agent at. Setting them makes the agent a hub: it is the only kind of
	// agent that accepts connections, and the choice is made on the machine
	// itself, never by the server.
	HubAddresses []string
	// ListenAddr is the address ("tcp://:22000") a hub listens on. Ignored
	// unless HubAddresses is set.
	ListenAddr string
	// TranslatePath maps a path of the machine to where the agent sees it.
	// Set when the agent runs in a container with the host filesystem
	// mounted (/hostfs): the admin enters host paths, as for backups. Nil
	// leaves paths unchanged.
	TranslatePath func(string) string
}

// Reporter sends folder statuses to the server. Implemented by the
// connection manager.
type Reporter interface {
	ReportSyncStatus(ctx context.Context, folders []filesync.FolderStatus) error
}

// Service keeps the agent's Syncthing instance running and configured as the
// server asks, and reports the state of its folders.
//
// The server sends the complete desired state (ApplyConfig) when the agent
// connects and whenever it changes. Until the first one arrives after a
// start, the configuration Syncthing already has is left untouched: an agent
// that cannot reach its server keeps syncing as it last was told to.
type Service struct {
	cfg         Config
	sup         *supervisor
	rec         reconciler
	col         collector
	minInterval time.Duration
	logger      *zap.Logger

	// changed wakes the loop at once (new desired state); poked wakes it at
	// most once per minInterval (Syncthing events).
	changed chan struct{}
	poked   chan struct{}

	// mu guards desired and reported.
	mu      sync.Mutex
	desired *filesync.Config
	// reported is the last status the server acknowledged; nil when the next
	// one must be sent whatever it is.
	reported []filesync.FolderStatus

	// failingSince is when reconciling started to fail; zero while it works.
	// Only the Run goroutine uses it.
	failingSince time.Time
}

// New prepares Syncthing's home directory and identity. It does not start
// Syncthing: call Run.
func New(cfg Config, logger *zap.Logger) (*Service, error) {
	logger = logger.Named("syncthing")
	listen := spokeListenAddr
	if len(cfg.HubAddresses) > 0 {
		listen = cfg.ListenAddr
	}
	home := filepath.Join(cfg.StateDir, "syncthing")
	sup, err := newSupervisor(cfg.Binary, home, listen, logger)
	if err != nil {
		return nil, err
	}
	return &Service{
		cfg: cfg,
		sup: sup,
		rec: reconciler{
			selfID:   sup.deviceID,
			stateDir: cfg.StateDir,
			hubDir:   filepath.Join(home, "hub"),
			logger:   logger,
		},
		minInterval: defaultMinInterval,
		logger:      logger,
		changed:     make(chan struct{}, 1),
		poked:       make(chan struct{}, 1),
	}, nil
}

// StopLeftover asks a Syncthing left running in stateDir by an agent that was
// killed to exit. An agent started without file sync calls it: nothing else
// would stop that Syncthing, which would keep syncing with no one in charge.
func StopLeftover(stateDir string, logger *zap.Logger) {
	s := &supervisor{home: filepath.Join(stateDir, "syncthing"), logger: logger.Named("syncthing")}
	key, err := os.ReadFile(s.keyFile())
	if err != nil {
		return // file sync never ran here
	}
	s.apiKey = strings.TrimSpace(string(key))
	s.stopLeftover()
}

// DeviceID returns the Syncthing device ID of this agent.
func (s *Service) DeviceID() string { return s.sup.deviceID }

// Version returns the version of the embedded Syncthing.
func (s *Service) Version() string { return s.sup.version }

// HubAddresses returns the addresses this agent can be dialed at as a hub;
// empty when it is not one.
func (s *Service) HubAddresses() []string { return s.cfg.HubAddresses }

// ApplyConfig records the desired state sent by the server and schedules its
// reconciliation. It never blocks.
func (s *Service) ApplyConfig(cfg filesync.Config) {
	s.mu.Lock()
	s.desired = &cfg
	// The server asked again, typically after a reconnect: report again.
	s.reported = nil
	s.mu.Unlock()
	signal(s.changed)
}

// Action runs a folder action requested by the server.
func (s *Service) Action(ctx context.Context, a filesync.Action) error {
	client := s.sup.api()
	if client == nil {
		return errors.New("syncthing is not running")
	}
	switch a.Action {
	case filesync.ActionRescan:
		return client.Scan(ctx, a.FolderID)
	case filesync.ActionRevert:
		return client.Revert(ctx, a.FolderID)
	}
	return fmt.Errorf("unknown sync action %q", a.Action)
}

// Run supervises Syncthing, reconciles it with the desired state and reports
// folder statuses until ctx is cancelled, then stops Syncthing.
func (s *Service) Run(ctx context.Context, reporter Reporter) {
	var wg sync.WaitGroup
	wg.Go(func() { s.sup.Run(ctx) })
	wg.Go(func() { s.watchEvents(ctx) })
	defer wg.Wait()

	ticker := time.NewTicker(driftInterval)
	defer ticker.Stop()
	var last time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.changed:
		case <-ticker.C:
		case <-s.poked:
			if wait := s.minInterval - time.Since(last); wait > 0 {
				select {
				case <-ctx.Done():
					return
				case <-time.After(wait):
				}
			}
		}
		last = time.Now()
		s.reconcile(ctx, reporter)
	}
}

// reconcile applies the desired state to Syncthing once and reports the
// folder statuses when they changed.
func (s *Service) reconcile(ctx context.Context, reporter Reporter) {
	s.mu.Lock()
	want, reported := s.desired, s.reported
	s.mu.Unlock()

	if want == nil {
		return
	}
	local := s.localized(*want)

	statuses, err := s.sync(ctx, local)
	switch {
	case err == nil:
		s.failingSince = time.Time{}
	case ctx.Err() != nil:
		return
	default:
		s.logger.Warn("failed to reconcile syncthing with the desired state", zap.Error(err))
		if s.failingSince.IsZero() {
			s.failingSince = time.Now()
		}
		if time.Since(s.failingSince) < failureReportAfter {
			return
		}
		// Not a hiccup: the server must not keep showing the last good state.
		statuses = failed(local, err)
	}
	if reported != nil && reflect.DeepEqual(statuses, reported) {
		return
	}
	if err := reporter.ReportSyncStatus(ctx, statuses); err != nil {
		// Not connected to the server: the next run sends it.
		s.logger.Debug("sync status not reported", zap.Error(err))
		return
	}
	s.mu.Lock()
	// A desired state that arrived meanwhile asks for a fresh report.
	if s.desired == want {
		s.reported = statuses
	}
	s.mu.Unlock()
}

// sync reconciles Syncthing with want and returns the folder statuses.
func (s *Service) sync(ctx context.Context, want filesync.Config) ([]filesync.FolderStatus, error) {
	client := s.sup.api()
	if client == nil {
		return nil, errors.New("syncthing is not running")
	}
	results, err := s.rec.apply(ctx, client, want)
	if err != nil {
		return nil, err
	}
	return s.col.collect(ctx, client, want, results)
}

// failed returns the status of every folder when file sync does not work on
// the agent at all.
func failed(want filesync.Config, err error) []filesync.FolderStatus {
	statuses := make([]filesync.FolderStatus, 0, len(want.Folders))
	for _, f := range want.Folders {
		statuses = append(statuses, filesync.FolderStatus{
			FolderID:   f.FolderID,
			Generation: f.Generation,
			State:      filesync.StateError,
			Error:      "file sync is not working on this agent: " + err.Error(),
			// Unknown, and not the problem: keep the hub outage clock stopped.
			HubConnected: true,
			Bootstrapped: f.Bootstrapped,
		})
	}
	return statuses
}

// localized returns want with the path of every spoke folder translated to
// where the agent sees it.
func (s *Service) localized(want filesync.Config) filesync.Config {
	if s.cfg.TranslatePath == nil {
		return want
	}
	local := filesync.Config{Folders: slices.Clone(want.Folders)}
	for i := range local.Folders {
		if f := &local.Folders[i]; f.Role == filesync.RoleSpoke {
			f.Path = s.cfg.TranslatePath(f.Path)
		}
	}
	return local
}

// watchEvents wakes the loop when Syncthing reports a change that can alter
// a folder status: a state change, a connection, an error.
func (s *Service) watchEvents(ctx context.Context) {
	var current *Client
	since := 0
	for ctx.Err() == nil {
		client := s.sup.api()
		if client == nil {
			pause(ctx, time.Second)
			continue
		}
		if client != current {
			// A new Syncthing process: it numbers its events from the start
			// again, and may have to be configured.
			current, since = client, 0
			signal(s.poked)
		}
		id, err := client.Events(ctx, since, 60*time.Second)
		if err != nil {
			pause(ctx, 5*time.Second)
			continue
		}
		if id != since {
			since = id
			signal(s.poked)
		}
	}
}

// signal wakes the receiver of ch unless a wake-up is already pending.
func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// pause waits for d or until ctx is cancelled.
func pause(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}
