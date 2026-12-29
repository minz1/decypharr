---
title: API Reference
description: REST API endpoints.
---

Decypharr provides a REST API for programmatic access.

## Authentication

Include API token in Authorization header:

```bash
curl -H "Authorization: Bearer YOUR_API_TOKEN" \
  http://localhost:8282/api/torrents
```

Get API token from **Settings** → **Auth** after login.

A browser that is logged in sends its session cookie along by itself. So that another web site cannot use it, a request
that changes something is refused with `403 Forbidden` when the browser says it comes from another site. This also holds
for the qBittorrent endpoints. Scripts, Sonarr and Radarr send no such headers and are not affected, and neither are
requests with a `Bearer` or `Token` authorization.

## Endpoints

### GET /version

Get Decypharr version.

```bash
curl http://localhost:8282/version
```

**Response:**

```json
{
  "version": "1.0.0"
}
```

### GET /api/config

Get current configuration.

```bash
curl -H "Authorization: Bearer TOKEN" \
  http://localhost:8282/api/config
```

### POST /api/config

Update configuration.

```bash
curl -X POST \
  -H "Authorization: Bearer TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"log_level": "debug"}' \
  http://localhost:8282/api/config
```

### GET /api/torrents

List all torrents.

```bash
curl -H "Authorization: Bearer TOKEN" \
  http://localhost:8282/api/torrents
```

**Query Parameters:**

- `search`: Text to look for in the name and the info hash
- `category`: Filter by category
- `state`: Filter by grab phase: `queued`, `throttled`, `submitting`, `provider`, `awaiting_links`, `acting`, `complete`, `failed` or `deleting`
- `page` and `limit`: Page to return and its size
- `sort_by`: `name`, `size`, `progress`, `category`, `state` or `added_on` (default)
- `sort_order`: `asc` or `desc` (default)

Each item carries `phase` (one of those names) and `label` (the text the dashboard shows) beside the torrent fields.

### POST /api/add

Add torrents and NZBs. The request is a multipart form.

```bash
curl -X POST \
  -H "Authorization: Bearer TOKEN" \
  -F "files=@file.torrent" \
  -F "category=sonarr" \
  http://localhost:8282/api/add
```

Or with a link:

```bash
curl -X POST \
  -H "Authorization: Bearer TOKEN" \
  -F "urls=magnet:?xt=..." \
  http://localhost:8282/api/add
```

| Form field         | Description                                                                       |
|--------------------|-----------------------------------------------------------------------------------|
| `files`            | Torrent files. Can be repeated                                                    |
| `urls`             | Magnet links and torrent URLs, one per line                                       |
| `nzbFiles`         | NZB files. Can be repeated                                                        |
| `nzbURLs`          | NZB URLs, one per line                                                            |
| `category`         | Category, which picks the client profile                                          |
| `action`           | `symlink`, `download`, `strm` or `none`. Defaults to the action of the profile    |
| `debrid`           | Name of the debrid provider to use                                                |
| `downloadUncached` | `true` or `false`. Defaults to the setting of the profile                         |
| `rmTrackerUrls`    | `true` removes the trackers from the torrent                                      |

URLs that point to a private or local address are refused.

The response lists one result per item: `[{"name", "id", "phase", "error"}]`. `phase` is the grab phase once the item is queued. `error` is set, and `phase` omitted, when the item was refused. `id` is the info hash for a torrent (before, a per-request id) and the NZB id for an NZB.

### DELETE /api/torrents/{id}

Delete one grab from the queue. The library item stays unless you add `?removeFromLibrary=true`.

### DELETE /api/torrents

Delete several grabs. `ids` is a comma-separated list.

```bash
curl -X DELETE \
  -H "Authorization: Bearer TOKEN" \
  'http://localhost:8282/api/torrents?ids=id1,id2&removeFromLibrary=true'
```

### GET /api/repair/status

Active run, last run, and the number of healthy and broken items.

### POST /api/repair/run

Start a [repair](../../guides/repair/) run. Returns its `run_id`. Optional JSON body fields:

| Field             | Type    | Description                                                                             |
|-------------------|---------|-----------------------------------------------------------------------------------------|
| `protocol`        | string  | `all`, `torrent`, or `nzb`. Selects which items are checked                             |
| `names`           | array   | Check only the library items with these names                                           |
| `auto_repair`     | boolean | Accepted for older clients. `false` is refused, because a run always repairs            |
| `unrestrict_link` | boolean | Accepted for older clients and ignored                                                  |

```bash
curl -X POST \
  -H "Authorization: Bearer TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"protocol":"torrent"}' \
  http://localhost:8282/api/repair/run
```

Returns `409 Conflict` when a run is already active.

### POST /api/repair/stop

Stop the active run. Returns `409 Conflict` when there is none.

### GET /api/repair/runs

The last 50 runs since Decypharr started.

### GET /api/repair/health

Health of every library item. Optional `?status=broken` filter.

```bash
curl -H "Authorization: Bearer TOKEN" \
  'http://localhost:8282/api/repair/health?status=broken'
```

### GET /api/repair/health/{name}

Health of one item, with its broken files.

### POST /api/repair/health/{name}/check

Check one item now and repair it if it is broken.

```bash
curl -X POST \
  -H "Authorization: Bearer TOKEN" \
  'http://localhost:8282/api/repair/health/My.Show.S01/check'
```

### GET /api/prune/status

Result of the last [prune](../../guides/configuration/#prune) scan and the items that nothing links to.

### POST /api/prune/run

Scan now. Returns `409 Conflict` when prune is off. A scan that finds far fewer links than the one before it stops
without removing anything. Add `?accept_baseline=true` once you have checked that the drop is real.

### GET /api/profiles

List the [client profiles](../../guides/configuration/#client-profiles). The response never holds an Arr API key.

```bash
curl -H "Authorization: Bearer TOKEN" \
  http://localhost:8282/api/profiles
```

### GET /debug/outbox

List the requests Decypharr owes to Arrs and providers. Filter with `grab_id`, `item_id` and `state`.

### POST /webhooks/arr/{name}

Receive the import events of the Arr in the client profile `name`. See
[Import webhook](../../guides/arrs/#import-webhook).

### POST /webhooks/tautulli

Start a repair run. See [Tautulli webhook](../../guides/repair/#tautulli-webhook).

### POST /api/refresh-token

Regenerate API token.

```bash
curl -X POST \
  -H "Authorization: Bearer OLD_TOKEN" \
  http://localhost:8282/api/refresh-token
```

**Response:**

```json
{
  "api_token": "NEW_TOKEN"
}
```

## QBitTorrent API

Decypharr implements QBitTorrent Web API for Arr compatibility.

### POST /api/v2/auth/login

Login (compatibility endpoint).

```bash
curl -X POST \
  -d "username=admin&password=pass" \
  http://localhost:8282/api/v2/auth/login
```

### GET /api/v2/torrents/info

List torrents (QBit format).

```bash
curl -H "Authorization: Bearer TOKEN" \
  http://localhost:8282/api/v2/torrents/info
```

### POST /api/v2/torrents/add

Add torrent (QBit format).

```bash
curl -X POST \
  -H "Authorization: Bearer TOKEN" \
  -F "urls=magnet:?xt=..." \
  -F "category=sonarr" \
  http://localhost:8282/api/v2/torrents/add
```

### POST /api/v2/torrents/delete

Delete torrents (QBit format).

```bash
curl -X POST \
  -H "Authorization: Bearer TOKEN" \
  -d "hashes=hash1|hash2" \
  http://localhost:8282/api/v2/torrents/delete
```

### POST /api/v2/torrents/pause and /api/v2/torrents/resume

Answer with `200 OK` and do nothing. Decypharr has no paused state. The SABnzbd modes `pause` and `resume` behave the
same way.

## Browse API

Hierarchical file browsing (WebDAV-style).

### GET /api/browse/

List root groups (`__all__`, `__bad__`, categories).

### GET /api/browse/{group}

List torrents in group.

### GET /api/browse/{group}/{torrent}

List files in torrent.

### GET /api/browse/download/{torrent}/{file}

Download specific file.

## Error Responses

```json
{
  "error": "Error message",
  "code": 400
}
```

**Status Codes:**

- `200`: Success
- `400`: Bad Request
- `401`: Unauthorized (invalid token)
- `404`: Not Found
- `500`: Internal Server Error

## Rate Limiting

API respects Debrid provider rate limits configured in `config.json`. No additional API rate limiting.

## Examples

### Python

```python
import requests

TOKEN = "your_api_token"
BASE_URL = "http://localhost:8282"

headers = {"Authorization": f"Bearer {TOKEN}"}

# List torrents
r = requests.get(f"{BASE_URL}/api/torrents", headers=headers)
torrents = r.json()

# Add torrent
r = requests.post(
    f"{BASE_URL}/api/add",
    headers=headers,
    data={"category": "sonarr"},
    files={"urls": (None, "magnet:?xt=...")}
)
```

### JavaScript

```javascript
const TOKEN = 'your_api_token';
const BASE_URL = 'http://localhost:8282';

const headers = { 'Authorization': `Bearer ${TOKEN}` };

// List torrents
fetch(`${BASE_URL}/api/torrents`, { headers })
  .then(r => r.json())
  .then(data => console.log(data));

// Add torrent
const form = new FormData();
form.set('urls', 'magnet:?xt=...');
form.set('category', 'sonarr');
fetch(`${BASE_URL}/api/add`, { method: 'POST', headers, body: form });
```
