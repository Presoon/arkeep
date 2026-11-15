package syncthing

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Client is a client for the REST API of the supervised Syncthing instance.
// It covers only what the reconciler and the status collector need.
//
// Configuration objects are read as generic JSON and written back whole, or
// patched with the handful of fields Arkeep manages, so a field Syncthing adds
// in a later version is never reset by an agent that does not know it.
type Client struct {
	base string
	key  string
	http *http.Client
}

// NewClient returns a client for the API listening on addr ("127.0.0.1:port"),
// authenticated with apiKey.
func NewClient(addr, apiKey string) *Client {
	return &Client{
		base: "http://" + addr,
		key:  apiKey,
		// The longest call is the event long poll, bounded by its own timeout
		// parameter; every other call answers at once.
		http: &http.Client{Timeout: 2 * time.Minute},
	}
}

// do sends one request. in, when non-nil, is sent as the JSON body; out, when
// non-nil, receives the decoded JSON response.
func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("syncthing: encode %s %s: %w", method, path, err)
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return fmt.Errorf("syncthing: %s %s: %w", method, path, err)
	}
	req.Header.Set("X-API-Key", c.key)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("syncthing: %s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("syncthing: %s %s: %s: %s", method, path, resp.Status, strings.TrimSpace(string(msg)))
	}
	if out == nil {
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("syncthing: decode %s %s: %w", method, path, err)
	}
	return nil
}

// Ping reports whether the API answers.
func (c *Client) Ping(ctx context.Context) error {
	return c.do(ctx, http.MethodGet, "/rest/noauth/health", nil, nil)
}

// Shutdown asks Syncthing to exit. The process ends a few seconds after the
// API has stopped answering: wait for the process, not for the port.
func (c *Client) Shutdown(ctx context.Context) error {
	return c.do(ctx, http.MethodPost, "/rest/system/shutdown", nil, nil)
}

// ─── Configuration ───────────────────────────────────────────────────────────

// object is a configuration object read from or written to Syncthing.
type object = map[string]any

// Options returns the global options.
func (c *Client) Options(ctx context.Context) (object, error) {
	var o object
	return o, c.do(ctx, http.MethodGet, "/rest/config/options", nil, &o)
}

// PatchOptions changes the given global options and leaves the others alone.
func (c *Client) PatchOptions(ctx context.Context, patch any) error {
	return c.do(ctx, http.MethodPatch, "/rest/config/options", patch, nil)
}

// Devices returns the configured devices, the local one included.
func (c *Client) Devices(ctx context.Context) ([]object, error) {
	var d []object
	return d, c.do(ctx, http.MethodGet, "/rest/config/devices", nil, &d)
}

// DefaultDevice returns the template Syncthing applies to a new device.
func (c *Client) DefaultDevice(ctx context.Context) (object, error) {
	var d object
	return d, c.do(ctx, http.MethodGet, "/rest/config/defaults/device", nil, &d)
}

// PutDevice adds or replaces a device.
func (c *Client) PutDevice(ctx context.Context, id string, device any) error {
	return c.do(ctx, http.MethodPut, "/rest/config/devices/"+url.PathEscape(id), device, nil)
}

// PatchDevice changes the given fields of a device.
func (c *Client) PatchDevice(ctx context.Context, id string, patch any) error {
	return c.do(ctx, http.MethodPatch, "/rest/config/devices/"+url.PathEscape(id), patch, nil)
}

// DeleteDevice removes a device from the configuration.
func (c *Client) DeleteDevice(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodDelete, "/rest/config/devices/"+url.PathEscape(id), nil, nil)
}

// Folders returns the configured folders.
func (c *Client) Folders(ctx context.Context) ([]object, error) {
	var f []object
	return f, c.do(ctx, http.MethodGet, "/rest/config/folders", nil, &f)
}

// DefaultFolder returns the template Syncthing applies to a new folder.
func (c *Client) DefaultFolder(ctx context.Context) (object, error) {
	var f object
	return f, c.do(ctx, http.MethodGet, "/rest/config/defaults/folder", nil, &f)
}

// PutFolder adds or replaces a folder.
func (c *Client) PutFolder(ctx context.Context, id string, folder any) error {
	return c.do(ctx, http.MethodPut, "/rest/config/folders/"+url.PathEscape(id), folder, nil)
}

// PatchFolder changes the given fields of a folder.
func (c *Client) PatchFolder(ctx context.Context, id string, patch any) error {
	return c.do(ctx, http.MethodPatch, "/rest/config/folders/"+url.PathEscape(id), patch, nil)
}

// DeleteFolder removes a folder from the configuration. Syncthing forgets the
// folder and its index; the files on disk are not touched.
func (c *Client) DeleteFolder(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodDelete, "/rest/config/folders/"+url.PathEscape(id), nil, nil)
}

// Ignores returns the ignore patterns of a folder (its .stignore).
func (c *Client) Ignores(ctx context.Context, folder string) ([]string, error) {
	var out struct {
		Ignore []string `json:"ignore"`
	}
	err := c.do(ctx, http.MethodGet, "/rest/db/ignores?folder="+url.QueryEscape(folder), nil, &out)
	return out.Ignore, err
}

// SetIgnores replaces the ignore patterns of a folder.
func (c *Client) SetIgnores(ctx context.Context, folder string, patterns []string) error {
	if patterns == nil {
		patterns = []string{}
	}
	in := struct {
		Ignore []string `json:"ignore"`
	}{patterns}
	return c.do(ctx, http.MethodPost, "/rest/db/ignores?folder="+url.QueryEscape(folder), in, nil)
}

// ─── State ───────────────────────────────────────────────────────────────────

// DBStatus is the part of /rest/db/status Arkeep reports.
type DBStatus struct {
	// State is Syncthing's folder state: idle, scanning, scan-waiting,
	// syncing, sync-preparing, sync-waiting, cleaning, clean-waiting, error.
	State          string `json:"state"`
	Error          string `json:"error"`
	GlobalBytes    int64  `json:"globalBytes"`
	NeedTotalItems int64  `json:"needTotalItems"`
	NeedBytes      int64  `json:"needBytes"`
	PullErrors     int64  `json:"pullErrors"`
	// Sequence grows with every change of the local index.
	Sequence int64 `json:"sequence"`
}

// DBStatus returns the state of a folder.
func (c *Client) DBStatus(ctx context.Context, folder string) (DBStatus, error) {
	var s DBStatus
	return s, c.do(ctx, http.MethodGet, "/rest/db/status?folder="+url.QueryEscape(folder), nil, &s)
}

// Remote reports whether device is connected and shares folder (valid), and
// whether at least one entry of its index for the folder has been received
// (indexed).
func (c *Client) Remote(ctx context.Context, folder, device string) (valid, indexed bool, err error) {
	var out struct {
		RemoteState string `json:"remoteState"`
		// Sequence is the highest index sequence received from the device.
		Sequence int64 `json:"sequence"`
	}
	q := "/rest/db/completion?folder=" + url.QueryEscape(folder) + "&device=" + url.QueryEscape(device)
	err = c.do(ctx, http.MethodGet, q, nil, &out)
	return out.RemoteState == "valid", out.Sequence > 0, err
}

// Connected returns the IDs of the devices currently connected.
func (c *Client) Connected(ctx context.Context) (map[string]bool, error) {
	var out struct {
		Connections map[string]struct {
			Connected bool `json:"connected"`
		} `json:"connections"`
	}
	if err := c.do(ctx, http.MethodGet, "/rest/system/connections", nil, &out); err != nil {
		return nil, err
	}
	connected := make(map[string]bool, len(out.Connections))
	for id, conn := range out.Connections {
		connected[id] = conn.Connected
	}
	return connected, nil
}

// watchedEvents are the events that can change what the agent reports.
const watchedEvents = "StateChanged,FolderSummary,FolderErrors,FolderPaused,FolderResumed,DeviceConnected,DeviceDisconnected"

// Events waits up to timeout for watched events newer than since and returns
// the ID of the last one, or since when none arrived.
func (c *Client) Events(ctx context.Context, since int, timeout time.Duration) (int, error) {
	var events []struct {
		ID int `json:"id"`
	}
	q := "/rest/events?events=" + watchedEvents +
		"&since=" + strconv.Itoa(since) +
		"&timeout=" + strconv.Itoa(int(timeout.Seconds()))
	if err := c.do(ctx, http.MethodGet, q, nil, &events); err != nil {
		return since, err
	}
	if len(events) == 0 {
		return since, nil
	}
	return events[len(events)-1].ID, nil
}

// Scan asks Syncthing to rescan a folder now.
func (c *Client) Scan(ctx context.Context, folder string) error {
	return c.do(ctx, http.MethodPost, "/rest/db/scan?folder="+url.QueryEscape(folder), nil, nil)
}

// Revert undoes the local changes of a receive-only folder: files added
// locally are deleted, files changed or deleted locally are fetched again.
func (c *Client) Revert(ctx context.Context, folder string) error {
	return c.do(ctx, http.MethodPost, "/rest/db/revert?folder="+url.QueryEscape(folder), nil, nil)
}
