# Arkeep — File Sync

Keep a directory in sync between machines, from the same panel and the same
agents as backups. Arkeep runs [Syncthing](https://syncthing.net/) for you: it
installs it, pairs the devices and configures the folders. The design and its
security model are in [ADR 0018](../adr/0018-file-sync-with-syncthing-hub-and-spoke.md).

**Sync is not backup.** A file deleted or overwritten on one machine is deleted
or overwritten on the others. Keep backing up what matters.

---

## 1. How it works

A **sync group** is one directory shared by several agents:

- the **spokes** are the machines that use the files (a PC, a laptop). Each
  one has the directory at a path of its own;
- the **hub** is one always-on machine (a server, a NAS). It stores an
  **encrypted** copy of the group and passes changes on, so a laptop that was
  off receives what changed in the meantime, even when the machine that made
  the change is off by then.

Spokes open one outbound TCP connection to the hub and accept none. The hub is
the only machine with an open port, **22000/tcp** by default. Nothing goes
through public discovery or relay servers. The hub cannot read file names or
contents: the password that encrypts the folder is only given to the spokes.

## 2. Enable it on the agents

File sync is off by default. Set these on each agent that should take part
(flags have the same names: `--sync-enabled`, …):

| Variable | Where | Description |
|---|---|---|
| `ARKEEP_SYNC_ENABLED=true` | hub and spokes | Run the embedded Syncthing. |
| `ARKEEP_SYNC_HUB_ADDR=host:22000` | hub only | The address the other agents reach this machine at. Setting it is what makes the agent a hub. Several addresses can be given, comma-separated (a LAN name and a VPN name, for example). |
| `ARKEEP_SYNC_LISTEN_ADDR=:22000` | hub only | Address the hub listens on, if not the default. |

Syncthing's files (identity, configuration, database, and on a hub the
encrypted folders) live in the `syncthing` directory of the agent's state
directory. Persist it like the rest of the state directory.

### Hub with Docker

Publish the port, and give the encrypted folders room: they hold a full copy
of every group.

```yaml
services:
  agent:
    environment:
      ARKEEP_SYNC_ENABLED: "true"
      ARKEEP_SYNC_HUB_ADDR: "nas.example.com:22000"
    ports:
      - "22000:22000"
    volumes:
      - arkeep-agent-data:/var/lib/arkeep-agent
      # Optional: keep the encrypted folders on a dedicated disk or dataset.
      # - /mnt/tank/sync-hub:/var/lib/arkeep-agent/syncthing/hub
```

Open port 22000/tcp only to the networks your spokes connect from.

### Spoke with Docker

A spoke writes to the synced directory. The default `/:/hostfs:ro` mount of
`docker-compose.agent.yml` is read-only: mount the directory read-write.
Paths are entered as host paths, as for backups.

```yaml
    volumes:
      - /home/me/projects:/hostfs/home/me/projects:rw
```

### Binary (Linux, macOS, Windows)

```bash
ARKEEP_SYNC_ENABLED=true arkeep-agent --server-addr arkeep.example.com:9090
```

The agent's own Syncthing is separate from one you may already run on the
machine: it has its own identity and directory, and uses neither port 8384 nor,
on a spoke, port 22000.

## 3. Create a sync group

In the GUI, **File Sync → New Sync Group** (admins only):

1. Name the group and pick its **hub** among the agents started with
   `ARKEEP_SYNC_HUB_ADDR`. The hub of a group cannot be changed later.
2. Optionally set **ignore patterns** ([Syncthing syntax](https://docs.syncthing.net/users/ignoring.html),
   one per line, e.g. `node_modules`) and how many days replaced and deleted
   files are kept on each machine (Syncthing's trash can, in `.stversions`).
3. **Add members**: an agent, the path of the directory on that machine and a
   mode:
   - **Send & receive** — the usual choice;
   - **Send only** — changes made elsewhere are not applied here;
   - **Receive only** — changes made here are not sent; *Revert* discards them.

### What happens to existing files

- A member whose directory is **empty** (or does not exist yet) first only
  receives. It switches to its mode once it holds everything the group has.
- A member whose directory **already holds files** is not touched until you
  confirm, when adding it or later with **Merge existing files**. Its files
  are then uploaded to the group. A file that differs from the group's version
  is kept twice, the older one as a `.sync-conflict` copy.

The first member of a new group is usually the one that already has the files:
tick *This folder already contains files to sync* when you add it.

On one agent, two groups cannot share a directory, nor can one sync a directory
inside another group's: their changes and deletions would cross over.

## 4. What Arkeep never does

- **It never deletes your files.** Removing a member or a group, pausing, or
  changing a path only stops Syncthing from using a directory. The files stay
  on every machine, and the encrypted copy stays on the hub until you remove
  it by hand (`syncthing/hub/<folder id>` in the hub's state directory).
- Changing a member's path starts a fresh initial sync in the new directory
  and leaves the old one as it is.
- An agent that loses its server keeps syncing as it was last configured.

## 5. Status and notifications

Each member shows its state: *Up to date*, *Syncing*, *Initial sync*,
*Needs confirmation*, *Hub unreachable*, *Paused*, *Error* or *Offline*.
Conflict files are counted and the first ones listed, so you can open them and
keep the version you want. Deleting the `.sync-conflict` copy clears it.

Settings → Notifications → **File Sync → Sync problem** turns on email and webhook
notifications for three events:

| Event | When |
|---|---|
| `sync_error` | A member's folder enters the error state. |
| `sync_conflict` | New conflict files appear on a member. |
| `sync_hub_unreachable` | A connected spoke has not reached its hub for 15 minutes. |

A machine that is simply off raises the usual *agent offline* notification
and nothing else.

## 6. Troubleshooting

- **Hub unreachable** — check from the spoke that the hub's address and port
  answer (`nc -vz nas.example.com 22000`), and that `ARKEEP_SYNC_HUB_ADDR` is
  the address *spokes* use, not the hub's own view of itself.
- **The agent is not offered as a hub or a member** — it runs without
  `ARKEEP_SYNC_ENABLED` (or, for a hub, without `ARKEEP_SYNC_HUB_ADDR`). The
  agent page shows what it advertises.
- **Needs confirmation again after reinstalling an agent** — a new Syncthing
  identity cannot vouch for what the directory holds, so the member starts
  over. Confirm the merge, or point it at an empty directory.
- **Logs** — Syncthing's output is in the agent log at `debug` level
  (`ARKEEP_LOG_LEVEL=debug`), its warnings at `warn`.
