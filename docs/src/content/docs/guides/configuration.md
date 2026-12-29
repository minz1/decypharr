---
title: Configuration Reference
description: Complete config.json reference.
---

Configuration is stored in `config.json`. Most settings can be managed via the Web UI under Settings.

## Server

```json
{
  "bind_address": "0.0.0.0",
  "port": "8282",
  "url_base": "",
  "app_url": "http://localhost:8282",
  "log_level": "info"
}
```

| Field          | Type   | Description                                      | Default       |
|----------------|--------|--------------------------------------------------|---------------|
| `bind_address` | string | IP to bind to                                    | `0.0.0.0`     |
| `port`         | string | Port to listen on                                | `8282`        |
| `url_base`     | string | Base path for reverse proxy                      | `""`          |
| `app_url`      | string | External URL for callbacks                       | Auto-detected |
| `log_level`    | string | Logging level (`debug`, `info`, `warn`, `error`) | `info`        |

## Authentication

```json
{
  "use_auth": true,
  "username": "admin",
  "password": "$2a$10$...",
  "api_token": "..."
}
```

Password is bcrypt-hashed. API token is auto-generated.

The qBittorrent API (`/api/v2`) and the SABnzbd API (`/sabnzbd/api`) accept the
API token, or the host and API key of the Arr in a [client profile](#client-profiles).
An Arr's credentials only reach the category of its own profile.

### Token-only authentication

Set `token_only` in `auth.json` to use the API token as the only credential:

```json
{
  "api_token": "...",
  "token_only": true
}
```

In this mode there is no username and no password. Use these rules:

- Send the token in the `Authorization` header for API requests.
- Type the token in the password box to log in to the web interface.
- Give the token to Sonarr or Radarr as the download client password.
- Keep WebDAV authentication off. WebDAV accepts only a username and a
  password. It always rejects the API token.

Registration stays closed in this mode. If you lose the token, edit
`auth.json` to set a new one.

To start in this mode without the web interface, set these environment
variables:

| Variable          | Description                       |
|-------------------|-----------------------------------|
| `USE_AUTH`        | Set to `true` to enable auth.     |
| `AUTH_TOKEN_ONLY` | Set to `true` for token-only auth.|
| `API_TOKEN`       | Set the token to a known value.   |

## Downloads

```json
{
  "max_active_downloads": 5
}
```

`max_active_downloads` is how many files Decypharr copies into the download folder at the same time, torrents and
NZBs together. It applies to profiles with the `download` action, and to the subtitle and `.nfo` files that the `strm`
action copies. Further files wait until one is done. It does not hold back anything else: grabs are sent to the
debrid provider and followed there without a limit, symlinks and `.strm` files are written at once, and NZBs are read
two at a time. The default is 5.

## Debrid Providers

Array of Debrid services:

```json
{
  "debrids": [
    {
      "provider": "realdebrid",
      "name": "RD Primary",
      "api_key": "YOUR_API_KEY",
      "rate_limit": "200/minute",
      "priority": 0,
      "auto_expire_links_after": "24h",
      "proxy": ""
    }
  ]
}
```

### Provider Fields

| Field                             | Type   | Description                                                                    | Default                         |
|-----------------------------------|--------|--------------------------------------------------------------------------------|---------------------------------|
| `provider`                        | string | Provider type: `realdebrid`, `alldebrid`, `debridlink`, `torbox`, `premiumize` | **Required**                    |
| `name`                            | string | Name of the account. Must be unique. The library remembers it, so keep it once you have downloads | Provider type |
| `api_key`                         | string | API key from provider dashboard                                                | **Required**                    |
| `download_api_keys`               | array  | Additional keys for download rotation                                          | `[api_key]`                     |
| `rate_limit`                      | string | API rate limit (`200/minute`, `10/second`)                                     | `200/minute`                    |
| `download_rate_limit`             | string | Separate limit for downloads                                                   | Same as `rate_limit`            |
| `proxy`                           | string | HTTP(S) proxy URL                                                              | `""`                            |
| `priority`                        | int    | Provider priority (lower values are tried first)                               | `0`                             |
| `auto_expire_links_after`         | string | Auto-remove links after duration                                               | `24h`                           |
| `user_agent`                      | string | Custom User-Agent header                                                       | Default                         |

## Usenet

```json
{
  "usenet": {
    "providers": [
      {
        "host": "news.provider.com",
        "port": 563,
        "username": "user",
        "password": "pass",
        "backbone": "Omicron",
        "ssl": true,
        "max_connections": 20,
        "priority": 1
      }
    ],
    "max_connections": 15,
    "processing_max_connections": 15,
    "read_ahead": "16MB",
    "body_pipeline_depth": 2,
    "stream_backup_wait": "0",
    "processing_timeout": "10m",
    "disk_path": ""
  }
}
```

### Usenet Fields

| Field                         | Type   | Description                     | Default                      |
|-------------------------------|--------|---------------------------------|------------------------------|
| `providers`                   | array  | NNTP server configurations      | `[]`                         |
| `max_connections`             | int    | Global streaming fetch-worker limit | `15`                      |
| `processing_max_connections`  | int    | Max connections per file for parsing and NZB downloads | Same as `max_connections` |
| `read_ahead`                  | string | Prefetch buffer size            | `16MB`                       |
| `body_pipeline_depth`         | int    | Ordered read-ahead `BODY` commands per connection (`1` disables pipelining, range 1-4) | `2` |
| `stream_backup_wait`          | string | Wait before urgent playback may use a busy-tier backup provider; `0` disables spillover | `0` |
| `processing_timeout`          | string | Max time for NZB processing     | `10m`                        |
| `disk_path`                   | string | Disk-backed rewind location; empty buffers in memory | `""` (memory) |

### NNTP workload priority

Connection scheduling is automatic and work-conserving. The four admission
classes, from highest to lowest, are urgent playback demand, bounded stream
read-ahead, full downloads/import parsing, and background repair, availability,
or speed-test work. Lower-priority work may use every connection while no
higher-priority request is waiting, so the policy does not reserve idle
connections or reduce background throughput.

An in-progress article is allowed to finish. Priority takes effect at the next
article boundary, avoiding discarded data and unnecessary reconnects. Stream
read-ahead pipelines up to `body_pipeline_depth` ordered `BODY` commands once
enough work is queued to keep the available prefetch workers occupied; shorter
ranges stay single-body to preserve connection parallelism. The default depth
of 2 balances RTT savings with a short preemption window. Set it to 1 to disable
BODY pipelining, or up to 4 for higher throughput on high-latency links. Urgent
playback remains one article per request, and single-worker setups also behave
as depth one. Repair checks pipeline up to 16 `STAT` commands per connection and
return the connection after each window.

Providers marked `backup` stay in a fallback tier. They are normally used only
after primary providers fail or do not carry an article. Setting
`stream_backup_wait` to a duration such as `250ms` additionally allows only an
urgent playback read to use a backup after waiting that long for a primary
slot. Leave it unset or set it to `0` to prevent busy primaries from consuming
block-account traffic.

This workload priority is separate from a provider's `priority` field. Provider
priority controls which server is preferred; workload priority controls which
kind of local operation receives the next available connection.

### Provider Fields

| Field             | Type   | Description                        | Default             |
|-------------------|--------|------------------------------------|---------------------|
| `host`            | string | NNTP server hostname               | **Required**        |
| `port`            | int    | NNTP port                          | `119` (563 for SSL) |
| `username`        | string | NNTP username                      | **Required**        |
| `password`        | string | NNTP password                      | **Required**        |
| `backbone`        | string | Optional shared article backbone for article-not-found failover. One labelled backbone's 430 excludes every provider sharing the label. A dead release is reported to the SAB client as missing only when every configured provider answered 430, or shares a label with a provider that did | `""` |
| `ssl`             | bool   | Use SSL/TLS                        | `false`             |
| `max_connections` | int    | Max connections to this server     | `20`                |
| `priority`        | int    | Provider priority (lower = higher) | Index + 1           |
| `backup`          | bool   | Put provider in the fallback/block-account tier | `false`       |

## Mounting

Mount configuration determines how files are exposed on the filesystem. Every library item is a folder named after
its release, `<mount_path>/__all__/<release>/<file>`. Without a `mount_path`, Decypharr uses the `mount` folder next to
`config.json`.

### Mount Type Selection

```json
{
  "mount": {
    "type": "dfs",
    "mount_path": "/mnt/decypharr"
  }
}
```

| Type              | Description                            |
|-------------------|----------------------------------------|
| `dfs`             | Custom VFS optimized for streaming     |
| `rclone`          | Embedded Rclone with full VFS features |
| `external_rclone` | Connect to existing Rclone RC instance |
| `none`            | No filesystem mounting                 |

### DFS Configuration

```json
{
  "mount": {
    "type": "dfs",
    "mount_path": "/mnt/decypharr",
    "dfs": {
      "cache_dir": "/cache/dfs",
      "chunk_size": "10MB",
      "disk_cache_size": "50GB",
      "cache_expiry": "24h",
      "cache_cleanup_interval": "1h",
      "daemon_timeout": "30m",
      "uid": 1000,
      "gid": 1000,
      "umask": "022",
    }
  }
}
```

| Field                    | Description                  | Default         |
|--------------------------|------------------------------|-----------------|
| `cache_dir`              | Local cache storage          | Required        |
| `chunk_size`             | Initial chunk size for reads | `10MB`          |
| `disk_cache_size`        | Max disk cache size          | `0` (unlimited) |
| `cache_expiry`           | Chunk expiry time            | `1h`            |
| `cache_cleanup_interval` | Cache cleanup frequency      | `10m`           |
| `daemon_timeout`         | Idle timeout before unmount  | `""` (never)    |
| `uid`                    | File owner UID               | Current user    |
| `gid`                    | File owner GID               | Current group   |
| `umask`                  | Permission mask              | `022`           |
| `allow_other`            | Allow other users to access  | `false`         |
| `default_permissions`    | Enable permission checks     | `false`         |

### Rclone Configuration

```json
{
  "mount": {
    "type": "rclone",
    "mount_path": "/mnt/decypharr",
    "rclone": {
      "cache_dir": "/cache/rclone",
      "vfs_cache_mode": "writes",
      "vfs_cache_max_size": "10GB",
      "vfs_read_chunk_size": "128MB",
      "vfs_read_ahead": "256MB",
      "buffer_size": "16MB",
      "transfers": 4,
      "uid": 1000,
      "gid": 1000
    }
  }
}
```

| Field                 | Description                        | Default         |
|-----------------------|------------------------------------|-----------------|
| `cache_dir`           | VFS cache directory                | Required        |
| `vfs_cache_mode`      | `off`, `minimal`, `writes`, `full` | `writes`        |
| `vfs_cache_max_size`  | Max VFS cache size                 | `0` (unlimited) |
| `vfs_read_chunk_size` | Read chunk size                    | `128MB`         |
| `vfs_read_ahead`      | Read-ahead buffer                  | `0`             |
| `buffer_size`         | I/O buffer size                    | `16MB`          |
| `bw_limit`            | Bandwidth limit                    | `0` (unlimited) |
| `transfers`           | Concurrent transfers               | `4`             |
| `uid` / `gid`         | File ownership                     | Current user    |

### External Rclone

```json
{
  "mount": {
    "type": "external_rclone",
    "external_rclone": {
      "rc_url": "http://localhost:5572",
      "rc_username": "user",
      "rc_password": "pass"
    }
  }
}
```

Connect to an existing Rclone instance's RC API.

## NFS Server

NFS is independent of the local mount type. It exposes the same built-in and custom libraries as a read-only NFSv4
filesystem. See the [NFS guide](./shares/nfs/) for mount commands.

~~~json
{
  "nfs": {
    "enabled": true,
    "bind_address": "0.0.0.0",
    "port": 20490,
    "allowed_networks": [
      "192.168.1.0/24"
    ]
  }
}
~~~

| Field            | Description                                             | Default               |
|------------------|---------------------------------------------------------|-----------------------|
| enabled          | Start the NFSv4 server                                  | false                 |
| bind_address     | Listen address; inherits the main server's when unset   | 0.0.0.0               |
| port             | TCP listen port (clients pass it with `port=`)          | 20490                 |
| allowed_networks | Client CIDRs or IPs allowed to mount and browse exports | Private networks only |

NFSv4 is a single listener: there is no mount service, portmapper, or advertised-port mapping. Reads stream
directly from the source unless you enable the [share cache](#share-cache).

## SMB Server (experimental)

SMB exposes the same libraries as one read-only share. Sessions are signed but not encrypted, so serve trusted
networks only. See the [SMB guide](./shares/smb/) for connection commands.

~~~json
{
  "smb": {
    "enabled": true,
    "bind_address": "0.0.0.0",
    "port": 1445,
    "share_name": "decypharr",
    "username": "media",
    "password": "change-me",
    "allowed_networks": [
      "192.168.1.0/24"
    ]
  }
}
~~~

| Field            | Description                                              | Default               |
|------------------|----------------------------------------------------------|-----------------------|
| enabled          | Start the SMB server                                     | false                 |
| bind_address     | Listen address; inherits the main server's when unset    | 0.0.0.0               |
| port             | TCP listen port (Windows needs the host's 445 mapped)    | 1445                  |
| share_name       | Name of the single exported share                        | decypharr             |
| username         | Account for every session; no anonymous access           | —                     |
| password         | Password for the account (required)                      | —                     |
| require_signing  | Refuse clients that will not sign                        | false                 |
| allowed_networks | Client CIDRs or IPs allowed to connect                   | Private networks only |

## Share Cache

The NFS and SMB servers can read through one on-disk cache. It is **off by default**. When on, it keeps the parts
clients read more than once — file headers, and the recently played part of a stream — so seeks and library scans do
not open a new debrid session for bytes that were already fetched. It does not cache whole files, and it does not
apply to WebDAV or the local mount.

~~~json
{
  "share_cache": {
    "enabled": true,
    "dir": "/app/share-cache",
    "max_size": "10GB",
    "max_age": "24h",
    "chunk_size": "4MB",
    "read_ahead": "16MB"
  }
}
~~~

| Field      | Description                                                       | Default                    |
|------------|-------------------------------------------------------------------|----------------------------|
| enabled    | Cache reads on disk; off streams straight from the source          | false                      |
| dir        | Directory the cache owns                                           | `<config dir>/share-cache` |
| max_size   | Disk budget for cached content                                     | 10GB                       |
| max_age    | Content nothing reads for this long is dropped                     | 24h                        |
| chunk_size | Base fetch size; doubles up to 16x while a stream stays sequential | 4MB                        |
| read_ahead | Fetched beyond each read so a sequential stream does not stall     | 16MB                       |

Put the cache directory on ext4, XFS, or APFS. To stay inside the budget while a client holds a large file open, the
cache releases blocks behind the read head. ZFS and some overlay filesystems refuse this, so the size limit becomes
advisory and the directory can grow past it. Decypharr logs a warning when that happens. Set a smaller `max_size`, or
move the cache to another filesystem.

## Repair

```json
{
  "repair": {
    "enabled": true,
    "interval": "24h",
    "breaker_window": "1h",
    "breaker_threshold": 10
  }
}
```

| Field               | Description                                                                         | Default |
|---------------------|-------------------------------------------------------------------------------------|---------|
| `enabled`           | Check the whole library on a schedule                                               | `false` |
| `interval`          | Time between two scheduled checks. At least `10m`                                   | `24h`   |
| `breaker_window`    | Time over which the breaker counts broken items                                     | `1h`    |
| `breaker_threshold` | Broken items of one provider within the window after which replacements stop        | `10`    |

You can start a check by hand whether or not `enabled` is set. See the [Repair guide](../repair/).

## Prune

Prune finds library items that nothing under your media folders links to any more.

```json
{
  "prune": {
    "enabled": true,
    "mode": "report",
    "interval": "1h",
    "grace": "168h",
    "roots": ["/mnt/media/tv", "/mnt/media/movies"]
  }
}
```

| Field      | Description                                                                               | Default  |
|------------|-------------------------------------------------------------------------------------------|----------|
| `enabled`  | Scan the roots on a schedule                                                              | `false`  |
| `mode`     | `report` lists the unused items, `delete` removes them once the grace period is over      | `report` |
| `interval` | Time between two scans. At most `24h`                                                     | `1h`     |
| `grace`    | How long an item must stay unused. At least `1h`, and at least twice the interval         | `168h`   |
| `roots`    | Absolute folders that hold your media library's links. At least one is required           | `[]`     |

Prune cannot be enabled together with STRM, because `.strm` files are not links.

## Client Profiles

A client profile describes one download client user: usually one Sonarr or Radarr instance. It decides what
happens to the grabs that arrive with its category, and it can hold the connection back to the Arr.

```json
{
  "profiles": [
    {
      "name": "sonarr",
      "category": "sonarr",
      "download_action": "symlink",
      "download_uncached": false,
      "arr": {
        "type": "sonarr",
        "host": "http://sonarr:8989",
        "api_key_env": "SONARR_API_KEY",
        "auto_fail_bad_releases": true,
        "import_webhook": true
      }
    },
    {
      "name": "books",
      "category": "books",
      "download_action": "download"
    }
  ]
}
```

| Field               | Description                                                                  | Default          |
|---------------------|------------------------------------------------------------------------------|------------------|
| `name`              | Name of the profile. Must be unique                                          | Required         |
| `category`          | Category the Arr sends in its download client settings. Must be unique       | Same as `name`   |
| `download_action`   | `symlink`, `download`, `strm` or `none`. See [Download actions](../arrs/#download-actions) | `symlink` |
| `download_uncached` | Let debrid providers download torrents they have not cached                  | `false`          |
| `arr`               | Connection to the Arr. Leave it out for a client that is not an Arr          | None             |

| `arr` field              | Description                                                                | Default  |
|--------------------------|----------------------------------------------------------------------------|----------|
| `type`                   | `sonarr`, `radarr`, `lidarr` or `readarr`                                  | Required |
| `host`                   | Absolute `http` or `https` URL of the Arr                                  | Required |
| `api_key_env`            | Name of the environment variable that holds the Arr API key. It wins over `api_key` when the variable is set | — |
| `api_key`                | The Arr API key itself                                                     | —        |
| `auto_fail_bad_releases` | Mark a grab failed in the Arr when its release is proven bad, so the Arr blocklists it | `false` |
| `import_webhook`         | Accept import webhooks from this Arr. See [Import webhook](../arrs/#import-webhook) | `false` |

One of `api_key_env` and `api_key` is required for an Arr. To keep the key out of `config.json` you can also set
`DECYPHARR_PROFILES__<NAME>__API_KEY`, where `<NAME>` is the profile name in upper case with every character other
than a letter or a digit replaced by `_`. The profile `sonarr-4k` reads `DECYPHARR_PROFILES__SONARR_4K__API_KEY`.
That variable replaces `api_key`, and is not read for a profile that sets `api_key_env`.

Two profiles whose names give the same variable, such as `sonarr-4k` and `sonarr_4k`, do not load while both have an
`arr` without `api_key_env`: one key would go to both Arrs. Rename one of them, or give it an `api_key_env`.

When `profiles` is missing, Decypharr starts with two profiles, `sonarr` and `radarr`, that use symlinks and have no
Arr connection.

### Settings that profiles replaced

These keys of older versions are ignored, and Decypharr logs a notice when it finds one: `arrs`, `categories`,
`category_download_actions`, `default_download_action`, `qbittorrent`, `queue_cleanup` and `hearsay`. Describe each
Arr as a profile instead.

## Storage

Decypharr keeps its state next to `config.json`:

| Path             | Content                                                  |
|------------------|----------------------------------------------------------|
| `decypharr.db`   | SQLite database with the grabs and the library           |
| `usenet/meta/`   | One manifest per NZB, which says how to stream its files |
| `staging/`       | Uploaded torrents and NZBs that are still being added    |

Back up `decypharr.db` together with its `-wal` and `-shm` files, or stop Decypharr first.

### Migrating from an older version

Older versions kept the library in a `db` folder. Decypharr refuses to start while that folder holds a library that
was not migrated. Stop Decypharr, make a backup and run:

```bash
decypharr migrate --config /path/to/data --dry-run
decypharr migrate --config /path/to/data
decypharr migrate --config /path/to/data --verify
```

The first command only reports, the second writes `decypharr.db`, and the third compares the result with the old
library. The old library is never changed, and neither are `config.json` and the files with secrets.

| Flag         | Description                                                                     | Default                    |
|--------------|---------------------------------------------------------------------------------|----------------------------|
| `--config`   | Folder that holds `config.json`                                                 | The server's data folder   |
| `--from`     | Folder of the old library                                                       | `<config>/db`              |
| `--to`       | Database to write. It must not exist                                            | `<config>/decypharr.db`    |
| `--nzb-meta` | Folder to read the NZB manifests from                                           | `<config>/usenet/meta`     |
| `--unproven` | `migrate` or `skip` the items whose completion the old library does not prove   | Refuse to migrate          |
| `--dry-run`  | Report without writing anything                                                 | `false`                    |
| `--verify`   | Compare a migrated database with the old library                                | `false`                    |

The command always prints its report. When it exits with an error because items are blocked, it wrote nothing: read
the report, then choose a value for `--unproven` or fix the items it names.

The server only reads NZB manifests from `<config>/usenet/meta`. With `--nzb-meta` you can migrate from a copy, but
`--verify` fails until the manifests are in that folder too.

Two items that would show up under the same folder name on the mount also block the migration, because only one of
them could be opened. Delete or rename one of them with the old version, then migrate again.

The migration reads the mount path, the
debrid names and `folder_naming` from `config.json`, so keep those as they were until it is done. Replace the retired
settings with [client profiles](#client-profiles).

## Environment Variables

Most options can be set with an environment variable. Its name is `DECYPHARR_`, then the path of the option in upper
case with double underscores between the parts:

```bash
# Server
DECYPHARR_PORT=8282
DECYPHARR_LOG_LEVEL=debug

# Debrid
DECYPHARR_DEBRIDS__0__PROVIDER=realdebrid
DECYPHARR_DEBRIDS__0__API_KEY=your_key

# Usenet
DECYPHARR_USENET__MAX_CONNECTIONS=20
DECYPHARR_USENET__BODY_PIPELINE_DEPTH=2
DECYPHARR_USENET__STREAM_BACKUP_WAIT=250ms
DECYPHARR_USENET__PROVIDERS__0__HOST=news.provider.com
DECYPHARR_USENET__PROVIDERS__0__PORT=563
DECYPHARR_USENET__PROVIDERS__0__BACKBONE=Omicron

# Mount - DFS
DECYPHARR_MOUNT__DFS__CACHE_DIR=/cache
DECYPHARR_MOUNT__DFS__CHUNK_SIZE=10MB

# Repair
DECYPHARR_REPAIR__ENABLED=true
DECYPHARR_REPAIR__INTERVAL=12h

# Client profiles: the API key of the profile named "sonarr"
DECYPHARR_PROFILES__SONARR__API_KEY=your_arr_key
```

See [defaults.go](https://github.com/sirrobot01/decypharr/blob/main/internal/config/defaults.go) for all defaults.
