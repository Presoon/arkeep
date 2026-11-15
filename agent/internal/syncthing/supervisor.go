// Package syncthing is the sole component responsible for running Syncthing,
// the file-sync engine Arkeep orchestrates (ADR 0018). No other package in the
// agent may start or configure it.
//
// The agent supervises its own Syncthing instance, separate from any the user
// may run: its own home directory under the agent's state directory, its own
// identity, and a REST API bound to loopback on a port chosen at every start.
// The instance never looks for peers: discovery, relays and NAT traversal are
// off, and unless the agent was started as a hub it accepts no connection
// from another machine.
package syncthing

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
)

const (
	// spokeListenAddr is the listen address of an agent that is not a hub.
	// Syncthing cannot run without a listener (an empty list falls back to
	// the default, every interface on port 22000, at the next start), so a
	// spoke listens on loopback, on a port nothing is told about.
	spokeListenAddr = "tcp://127.0.0.1:0"

	restartInitial = 1 * time.Second
	restartMax     = 60 * time.Second
	// stopTimeout is how long Syncthing gets to exit after being asked to,
	// before its process tree is killed. Closing the database takes about
	// ten seconds.
	stopTimeout = 30 * time.Second

	// seedConfigVersion is the configuration version of the pinned Syncthing
	// release. A later release migrates the seed like any older configuration.
	seedConfigVersion = 52
)

// hardenedOptions are the global options Arkeep enforces: written to the
// configuration before the first start, and again through the API at every
// start, so that Syncthing never announces itself, never asks a router for a
// port, never dials a relay and never phones home.
func hardenedOptions(listenAddr string) object {
	return object{
		"listenAddresses":       []string{listenAddr},
		"globalAnnounceEnabled": false,
		"localAnnounceEnabled":  false,
		"relaysEnabled":         false,
		"natEnabled":            false,
		"urAccepted":            -1,
		"crashReportingEnabled": false,
		"autoUpgradeIntervalH":  0,
		"startBrowser":          false,
	}
}

// seedConfig is the configuration Syncthing starts from the first time.
// Without it the first start would run with Syncthing's defaults (global
// discovery, relays, UPnP, a listener on every interface) until the API is up.
const seedConfig = `<configuration version="%d">
    <gui enabled="true" tls="false">
        <address>127.0.0.1:0</address>
        <apikey>%s</apikey>
    </gui>
    <options>
        <listenAddress>%s</listenAddress>
        <globalAnnounceEnabled>false</globalAnnounceEnabled>
        <localAnnounceEnabled>false</localAnnounceEnabled>
        <relaysEnabled>false</relaysEnabled>
        <natEnabled>false</natEnabled>
        <urAccepted>-1</urAccepted>
        <crashReportingEnabled>false</crashReportingEnabled>
        <autoUpgradeIntervalH>0</autoUpgradeIntervalH>
        <startBrowser>false</startBrowser>
    </options>
</configuration>
`

// supervisor owns the Syncthing process: its identity, its lifecycle and the
// API client that reaches it.
type supervisor struct {
	bin        string
	home       string
	listenAddr string
	logger     *zap.Logger

	apiKey   string
	deviceID string
	version  string

	// mu guards client, which is nil while Syncthing is not answering.
	mu     sync.RWMutex
	client *Client
}

// newSupervisor prepares the Syncthing home directory: an API key, a hardened
// configuration and the certificate the device ID derives from. Nothing is
// started; the identity is created offline so the agent can advertise its
// device ID when it registers.
func newSupervisor(bin, home, listenAddr string, logger *zap.Logger) (*supervisor, error) {
	s := &supervisor{bin: bin, home: home, listenAddr: listenAddr, logger: logger}

	if err := os.MkdirAll(home, 0o700); err != nil {
		return nil, fmt.Errorf("syncthing: failed to create home %q: %w", home, err)
	}
	var err error
	if s.apiKey, err = s.loadOrCreateAPIKey(); err != nil {
		return nil, err
	}

	configFile := filepath.Join(home, "config.xml")
	if _, err := os.Stat(configFile); errors.Is(err, os.ErrNotExist) {
		seed := fmt.Sprintf(seedConfig, seedConfigVersion, s.apiKey, listenAddr)
		if err := os.WriteFile(configFile, []byte(seed), 0o600); err != nil {
			return nil, fmt.Errorf("syncthing: failed to write the initial configuration: %w", err)
		}
	}
	// generate creates the certificate when it is missing and keeps an
	// existing configuration. It also sets a password on Syncthing's web
	// interface, read from standard input: without one, any local user who
	// finds the port could open it and read the folder passwords. Nobody logs
	// in with it; the agent authenticates with the API key.
	if _, err := s.run(s.apiKey, "generate", "--no-port-probing", "--gui-user=arkeep", "--gui-password=-"); err != nil {
		return nil, err
	}
	if s.deviceID, err = s.run("", "device-id"); err != nil {
		return nil, err
	}
	// "syncthing v2.1.7 "Hafnium Hornet" (go1.27.3 linux-amd64) …"
	out, err := s.run("", "version")
	if err != nil {
		return nil, err
	}
	if fields := strings.Fields(out); len(fields) > 1 {
		s.version = strings.TrimPrefix(fields[1], "v")
	}
	return s, nil
}

// run executes a short Syncthing command against the home directory, with
// input on its standard input, and returns its trimmed standard output.
func (s *supervisor) run(input, command string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, s.bin, append([]string{command, "--home=" + s.home}, args...)...)
	cmd.Stdin = strings.NewReader(input + "\n")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("syncthing: %s failed: %w: %s", command, err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(string(out)), nil
}

func (s *supervisor) keyFile() string { return filepath.Join(s.home, "api-key") }

// loadOrCreateAPIKey returns the API key stored in the home directory,
// creating it on the first run. The key gives full control of the Syncthing
// instance, folder passwords included, so the file is readable by the agent's
// user only.
func (s *supervisor) loadOrCreateAPIKey() (string, error) {
	if data, err := os.ReadFile(s.keyFile()); err == nil {
		if key := strings.TrimSpace(string(data)); key != "" {
			return key, nil
		}
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("syncthing: failed to generate an API key: %w", err)
	}
	key := hex.EncodeToString(raw)
	if err := os.WriteFile(s.keyFile(), []byte(key), 0o600); err != nil {
		return "", fmt.Errorf("syncthing: failed to store the API key: %w", err)
	}
	return key, nil
}

// api returns the client of the running instance, or nil while Syncthing is
// starting, restarting or stopped.
func (s *supervisor) api() *Client {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.client
}

func (s *supervisor) setAPI(c *Client) {
	s.mu.Lock()
	s.client = c
	s.mu.Unlock()
}

// Run keeps Syncthing running until ctx is cancelled, restarting it with
// exponential backoff when it exits, then stops it cleanly.
func (s *supervisor) Run(ctx context.Context) {
	s.stopLeftover()

	backoff := restartInitial
	for ctx.Err() == nil {
		started := time.Now()
		err := s.runOnce(ctx)
		if ctx.Err() != nil {
			return
		}
		// A run that lasted is not part of a crash loop.
		if time.Since(started) > restartMax {
			backoff = restartInitial
		}
		s.logger.Warn("syncthing exited, restarting", zap.Error(err), zap.Duration("backoff", backoff))
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, restartMax)
	}
}

// stopLeftover asks a Syncthing left running by an agent that was killed to
// exit. It still holds the database lock: until it is gone, the new instance
// exits at once and Run retries.
func (s *supervisor) stopLeftover() {
	addr, err := os.ReadFile(s.addrFile())
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if NewClient(strings.TrimSpace(string(addr)), s.apiKey).Shutdown(ctx) == nil {
		s.logger.Info("stopped a syncthing instance left running by a previous agent process")
	}
	// Whatever listens on that port later is not ours.
	_ = os.Remove(s.addrFile())
}

func (s *supervisor) addrFile() string { return filepath.Join(s.home, "api-addr") }

// runOnce starts Syncthing and blocks until it exits or ctx is cancelled, in
// which case it is stopped first.
func (s *supervisor) runOnce(ctx context.Context) error {
	addr, err := freeLoopbackAddr()
	if err != nil {
		return err
	}

	// Not CommandContext: cancelling must stop Syncthing through its API so
	// that it closes its database, not kill it.
	cmd := exec.Command(s.bin, "serve", "--home="+s.home, "--no-browser", "--no-upgrade", "--no-restart")
	// The API key goes through the environment, never the command line, which
	// every local user can read.
	cmd.Env = append(os.Environ(), "STGUIADDRESS="+addr, "STGUIAPIKEY="+s.apiKey)
	cmd.Stdout = &lineLogger{logger: s.logger}
	cmd.Stderr = cmd.Stdout
	// Syncthing may run its work in a child process, which keeps the output
	// pipe open: do not wait for it forever once the parent is gone.
	cmd.WaitDelay = 5 * time.Second
	ownProcessTree(cmd)

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("syncthing: failed to start: %w", err)
	}
	if err := os.WriteFile(s.addrFile(), []byte(addr), 0o600); err != nil {
		s.logger.Warn("failed to record the syncthing API address", zap.Error(err))
	}
	s.logger.Info("syncthing started", zap.Int("pid", cmd.Process.Pid), zap.String("api", addr))

	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	client := NewClient(addr, s.apiKey)
	readyCtx, stopReady := context.WithCancel(ctx)
	defer stopReady()
	go s.publishWhenReady(readyCtx, client)

	select {
	case err := <-exited:
		s.setAPI(nil)
		return err
	case <-ctx.Done():
	}

	s.setAPI(nil)
	stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	if err := client.Shutdown(stopCtx); err != nil {
		s.logger.Warn("failed to ask syncthing to stop, killing it", zap.Error(err))
		killProcessTree(cmd)
	}
	cancel()

	select {
	case <-exited:
		s.logger.Info("syncthing stopped")
		_ = os.Remove(s.addrFile())
	case <-time.After(stopTimeout):
		s.logger.Warn("syncthing did not stop in time, killing it", zap.Duration("timeout", stopTimeout))
		killProcessTree(cmd)
		<-exited
	}
	return nil
}

// publishWhenReady waits for the API to answer, enforces the hardened options
// and only then hands the client to the rest of the package: nothing is
// configured on an instance that could still be looking for peers.
func (s *supervisor) publishWhenReady(ctx context.Context, client *Client) {
	for {
		err := client.Ping(ctx)
		if err == nil {
			err = client.PatchOptions(ctx, hardenedOptions(s.listenAddr))
		}
		if err == nil {
			s.setAPI(client)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// freeLoopbackAddr returns a loopback address with a port that is free now.
func freeLoopbackAddr() (string, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", fmt.Errorf("syncthing: no free loopback port for the API: %w", err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().String(), nil
}

// lineLogger forwards Syncthing's output to the agent log, one entry per
// line: warnings and errors as warnings, the rest at debug level.
type lineLogger struct {
	logger *zap.Logger
	buf    []byte
}

func (l *lineLogger) Write(p []byte) (int, error) {
	l.buf = append(l.buf, p...)
	for {
		i := bytes.IndexByte(l.buf, '\n')
		if i < 0 {
			return len(p), nil
		}
		line := strings.TrimSpace(string(l.buf[:i]))
		l.buf = l.buf[i+1:]
		switch {
		case line == "":
		case strings.Contains(line, " WRN ") || strings.Contains(line, " ERR "):
			l.logger.Warn(line)
		default:
			l.logger.Debug(line)
		}
	}
}
