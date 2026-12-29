---
title: Usenet Configuration
description: Direct NNTP streaming configuration.
---

Decypharr supports direct NNTP streaming from Usenet providers - no additional download client required.

## How It Works

Decypharr connects directly to NNTP servers to:

1. Parse NZB files for segment information
2. Stream segments on-demand for playback
3. Download and assemble complete files

## Provider Configuration

### Add Provider

```json
{
  "usenet": {
    "providers": [
      {
        "host": "news.provider.com",
        "port": 563,
        "username": "your_username",
        "password": "your_password",
        "backbone": "Omicron",
        "ssl": true,
        "max_connections": 20,
        "priority": 1
      }
    ]
  }
}
```

### Multiple Providers

Decypharr can use multiple providers with priority and failover:

```json
{
  "usenet": {
    "providers": [
      {
        "host": "primary.news.com",
        "port": 563,
        "username": "user1",
        "password": "pass1",
        "backbone": "UsenetExpress",
        "ssl": true,
        "max_connections": 20,
        "priority": 1
      },
      {
        "host": "backup.news.com",
        "port": 563,
        "username": "user2",
        "password": "pass2",
        "backbone": "Omicron",
        "ssl": true,
        "max_connections": 10,
        "priority": 2,
        "backup": true
      }
    ]
  }
}
```

Lower `priority` = higher preference.

`backbone` is optional. Set it when two providers share the same article spool so Decypharr can skip same-backbone providers after `423/430 article not found` responses.

Set `backup` for a fallback or block-account provider. By default, a backup is
used only when the primary tier fails or does not have an article; a merely busy
primary does not spend block-account traffic. To trade block usage for lower
playback startup latency, opt urgent reads into delayed spillover:

```json
{
  "usenet": {
    "stream_backup_wait": "250ms"
  }
}
```

Only urgent playback demand spills over after this wait. Read-ahead, downloads,
and maintenance continue waiting for the primary tier. Leave the value unset or
use `"0"` to disable spillover.

## Performance Tuning

### Connection Limits

```json
{
  "usenet": {
    "max_connections": 15,
    "processing_max_connections": 15
  }
}
```

- `max_connections`: Per-file streaming connection limit
- `processing_max_connections`: Per-file parsing and NZB download connection limit
- Provider `max_connections`: Per-provider limit

**Example:**

- Global: `15`
- Provider A: `20`
- Provider B: `10`

→ Up to 15 connections per file, split between providers based on priority

### Read-Ahead Buffer

```json
{
  "usenet": {
    "read_ahead": "16MB",
    "body_pipeline_depth": 2
  }
}
```

Prefetch buffer for smoother playback. Higher = smoother but more memory.
Read-ahead bodies use an NNTP pipeline after enough work is queued to keep the
available prefetch workers occupied; shorter ranges retain full connection
parallelism. `body_pipeline_depth` accepts 1-4: 1 disables pipelining, 2 is the
balanced default, and 4 favors throughput on high-latency links. Direct playback
demand stays at one body per request so it can take priority at the next article
boundary.

### Connection Idle Timeout

```json
{
  "usenet": {
    "conn_idle_timeout": "5m"
  }
}
```

How long unused NNTP connections stay warm in the pool before being closed
(default: `5m`). Idle connections are kept healthy with periodic keepalive
pings and verified before reuse. Players read in bursts with quiet gaps in
between, so closing connections too early forces a TCP+TLS+AUTH reconnect
on every resume — visible as playback stutter. Lower this only if your
provider aggressively drops idle sessions.

### Processing Limits

```json
{
  "max_active_downloads": 5,
  "usenet": {"processing_timeout": "10m"}
}
```

- `max_active_downloads`: How many files are copied into the download folder at once, torrents and NZBs together.
  NZBs are read and checked two at a time, whatever this is set to
- `processing_timeout`: Mark as bad if processing exceeds this

### Bad NZBs

Decypharr reads the NZB's articles to find its files before it reports the download as complete. When every provider
answers that an article is missing, or an archive is broken, encrypted or of an unsupported kind, the NZB fails. With
`auto_fail_bad_releases` on the [client profile](../../configuration/#client-profiles), the Arr then blocklists the
release and searches again. Connection errors are retried and never fail a release.

## Disk Buffer

```json
{
  "usenet": {
    "disk_path": "/cache/usenet/streams"
  }
}
```

The default empty `disk_path` keeps the bounded streaming window in memory. Set a path to enable disk-backed rewind buffering, and ensure that location has sufficient free space.

## Health Checks and Replacement

A repair run checks that the articles of each NZB file still exist. When a file is definitively broken and its category
belongs to a client profile with an Arr, Decypharr deletes it through the Arr and starts a search for a replacement.
Connection and provider errors are inconclusive and never trigger a replacement. See the [Repair guide](../../repair/).

## Arr Integration

Arrs send NZB files to Decypharr via the Sabnzbd API endpoint:

See [Sabnzbd Integration](./sabnzbd/) for details.

## Troubleshooting

### Connection Failures

- Verify host/port/SSL settings
- Test manually: `telnet news.provider.com 563`
- Check provider status

### Slow Streaming

1. Increase `max_connections` per provider
2. Increase global `max_connections`
3. Increase `read_ahead` buffer

### Processing Timeouts

- Increase `processing_timeout` for large files
- Increase `processing_max_connections` if your providers have capacity

### Incomplete Downloads

- Check provider retention (old files may be incomplete)
- Try backup provider if available

## Example Configuration

Full Usenet config with optimal settings:

```json
{
  "max_active_downloads": 5,
  "usenet": {
    "providers": [
      {
        "host": "us.news.provider.com",
        "port": 563,
        "username": "user",
        "password": "pass",
        "ssl": true,
        "max_connections": 30,
        "priority": 1
      }
    ],
    "max_connections": 15,
    "processing_max_connections": 15,
    "read_ahead": "32MB",
    "body_pipeline_depth": 2,
    "processing_timeout": "15m",
    "disk_path": "/cache/usenet"
  }
}
```
