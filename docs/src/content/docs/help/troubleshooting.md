---
title: Troubleshooting
description: Solutions to common issues.
---

## Installation Issues

### Docker container won't start

**Check logs:**

```bash
docker logs decypharr
```

**Common causes:**

- Port 8282 already in use
- Invalid volume paths
- Permission issues on mounted directories

**Fix:**

```yaml
# docker-compose.yml
services:
  decypharr:
    ports:
      - "8283:8282"  # Use different external port
    volumes:
      - ./config:/config
    user: "1000:1000"  # Match your user ID
```

### Binary: "permission denied"

Make executable:

```bash
chmod +x decypharr
./decypharr
```

### Going back to an older version

Older versions keep their library in the `db` folder and do not read `decypharr.db`. `decypharr migrate` never changes
the `db` folder, so an older version starts with the library as it was before the migration. Anything added since is
missing there. Keep a backup of the whole data directory until you no longer plan to go back.

## Authentication Issues

### API token not working

1. Regenerate token:
   ```bash
   curl -X POST -H "Authorization: Bearer OLD_TOKEN" \
     http://localhost:8282/api/refresh-token
   ```
2. Check token in `/config/config.json` (`api_token` field)
3. Ensure Authorization header format: `Bearer YOUR_TOKEN`

### "The request comes from another site"

Decypharr compares the address in the browser with the `Host` header it receives. A reverse proxy without HTTPS that
replaces that header makes them differ. Let the proxy pass the original one, for example in nginx:

```nginx
proxy_set_header Host $http_host;
```

## Mount Issues

### Mount point empty

**Check mount status:**

```bash
ls -la /mnt/decypharr
mount | grep decypharr
```

**Common causes:**

- FUSE not available
- Permission issues
- Mount path doesn't exist

**Fix (Docker):**

```yaml
services:
  decypharr:
    devices:
      - /dev/fuse
    cap_add:
      - SYS_ADMIN
    security_opt:
      - apparmor:unconfined
```

**Fix (Binary):**

```bash
# Install FUSE
sudo apt install fuse  # Debian/Ubuntu
sudo yum install fuse  # CentOS/RedHat

# Add user to fuse group
sudo usermod -a -G fuse $USER
```

### "Transport endpoint is not connected"

Mount crashed. Unmount and restart:

```bash
# Force unmount
sudo fusermount -u /mnt/decypharr
# or
sudo umount -l /mnt/decypharr

# Restart Decypharr
docker restart decypharr
```

### "Permission denied" accessing files

Set correct UID/GID:

```json
{
  "mount": {
    "dfs": {
      "uid": 1001,
      "gid": 1001
    }
  }
}
```

Find your user ID:

```bash
id your_username
```

## Debrid Provider Issues

### "API key invalid"

1. Verify key at provider dashboard
2. Check for typos/extra spaces
3. Regenerate API key
4. Update config and restart

### "No free slots"

**Check slots:**

- Real Debrid: https://real-debrid.com/torrents
- All Debrid: Dashboard

**Solutions:**

1. Remove old torrents manually
2. Add a second provider. Decypharr uses it when the first is full

### Rate limit errors

Reduce request rate:

```json
{
  "debrids": [
    {
      "rate_limit": "100/minute"
    }
  ]
}
```

Or add more API keys:

```json
{
  "download_api_keys": ["KEY1", "KEY2", "KEY3"]
}
```

### "Link unavailable" or "Download failed"

Links expire after `auto_expire_links_after` (default 24h). Repair worker should fix automatically.

**Manual fix:**

1. Go to Repair page
2. Click "Scan Now"
3. Process detected jobs

## Usenet Issues

### Connection failed to NNTP server

**Check connectivity:**

```bash
telnet news.provider.com 563
```

**Verify config:**

- Correct host/port
- Valid username/password
- SSL enabled if provider requires
- Provider account active

### NZB processing timeout

Increase timeout:

```json
{
  "usenet": {
    "processing_timeout": "20m"
  }
}
```

### Incomplete downloads

1. Enable scheduled repair, or start a repair run by hand.
2. Check provider retention (old content may be incomplete)
3. Try different provider

### "Too many connections"

Provider limit exceeded. Reduce:

```json
{
  "usenet": {
    "max_connections": 10
  }
}
```

And per-provider:

```json
{
  "usenet": {
    "providers": [
      {"max_connections": 15}
    ]
  }
}
```

## Arr Integration Issues

### Test connection fails

1. **Check accessibility:**
   ```bash
   curl http://decypharr:8282/version
   ```
2. **Verify the credentials in the Arr match its client profile**
3. **Check firewall rules**
4. **Try IP instead of hostname**

### Downloads stuck "Queued" in Arr

1. Check Decypharr logs for errors
2. Verify Debrid provider has free slots
3. Check `download_uncached` in the client profile
4. Manually test adding torrent via Decypharr UI

### Files not importing

**Path mapping issue:**

Arr and Decypharr must see files at identical paths:

```yaml
# Both services
volumes:
  - /mnt/media:/mnt/media
```

**Check download action:**

```json
{
  "profiles": [
    {
      "name": "sonarr",
      "download_action": "symlink"
    }
  ]
}
```

### Torrent shows completed but Arr shows downloading

Arr sync delay. Wait 1-2 minutes or trigger manual import in Arr.

## Performance Issues

### High CPU usage

**Check:**

```bash
docker stats decypharr
```

**Causes:**

- Too many concurrent workers
- Repair loop
- Usenet processing

**Solutions:**

1. Raise the repair `interval` so runs are less frequent
2. Temporarily disable repair
3. Check logs for errors/loops

### High memory usage

Usenet streams buffer in memory by default. To use disk-backed rewind buffering instead, set:

```json
{
  "usenet": {
    "disk_path": "/cache/usenet"
  }
}
```

Ensure sufficient disk space.

For Rclone:

```json
{
  "mount": {
    "rclone": {
      "vfs_cache_max_size": "5GB"
    }
  }
}
```

### Slow streaming/buffering

**DFS:**

```json
{
  "mount": {
    "dfs": {
      "chunk_size": "20MB",
      "disk_cache_size": "100GB"
    }
  }
}
```

**Usenet:**

```json
{
  "usenet": {
    "read_ahead": "32MB",
    "max_connections": 20
  }
}
```

**Check provider performance:**

- Test speed from Debrid website
- Try different Usenet provider
- Check network bandwidth

### Data directory growing large

`decypharr.db` holds the library and stays small. The folders that grow are the caches (`mount.dfs.cache_dir`,
`usenet.disk_path`, `share_cache.dir`) and `usenet/meta`, which holds one manifest per NZB. Set a size limit on the
caches, and delete items you no longer need.

If logs are large:

```json
{"log_level": "warn"}
```

## WebDAV Issues

### Can't connect to WebDAV

1. **Test URL:**
   ```bash
   curl http://localhost:8282/webdav/
   ```
2. **Check auth:**
   ```json
   {
     "use_auth": true,
     "enable_webdav_auth": true
   }
   ```
3. **Verify credentials match config**

### Authentication keeps prompting

Clear browser cache or saved credentials.

For apps, provide full URL with auth:

```
http://username:password@decypharr:8282/webdav/
```

### Files won't play in WebDAV client

WebDAV has no local cache - streaming depends on Debrid/Usenet speed. For better performance, use DFS mount instead of
WebDAV.

## Repair Issues

### Broken files are not replaced

1. The item's category must belong to a [client profile](../../guides/configuration/#client-profiles) with an `arr` block.
2. Look for a tripped breaker in the last run. When many items of one provider break at once, Decypharr stops asking
   for replacements. Fix the provider, or raise `breaker_threshold`.
3. `GET /debug/outbox` lists the requests Decypharr still owes the Arr and why the last attempt failed.

### An item shows as broken but plays

Check it again from the Browse page, or with the API:

```bash
curl -X POST -H "Authorization: Bearer TOKEN" \
  'http://localhost:8282/api/repair/health/My.Show.S01/check'
```

The mark goes away once every file of the item passes.

### Repair never runs

Scheduled runs are off by default:

```json
{"repair": {"enabled": true, "interval": "24h"}}
```

Start a run now:

```bash
curl -X POST -H "Authorization: Bearer TOKEN" \
  http://localhost:8282/api/repair/run
```

## Startup Issues

### "the library of the previous version was not migrated"

Run [`decypharr migrate`](../../guides/configuration/#migrating-from-an-older-version) before you start this version.

## Debugging

### Enable debug logging

```json
{"log_level": "debug"}
```

**Docker:**

```bash
docker logs -f decypharr
```

**Binary:**

```bash
./decypharr 2>&1 | tee decypharr.log
```

### Check configuration

**View current config:**

```bash
curl -H "Authorization: Bearer TOKEN" \
  http://localhost:8282/api/config | jq
```

**Validate JSON:**

```bash
cat /config/config.json | jq
```

### Health check

```bash
# Version
curl http://localhost:8282/version

# Torrents (requires auth)
curl -H "Authorization: Bearer TOKEN" \
  http://localhost:8282/api/torrents
```

### Reset to defaults

**Backup current config:**

```bash
cp /config/config.json /config/config.json.backup
```

**Delete config:**

```bash
rm /config/config.json
```

**Restart - setup wizard will run**

## Getting Help

If you can't resolve the issue:

1. **Check GitHub Issues:** https://github.com/sirrobot01/decypharr/issues
2. **Provide:**
    - Decypharr version (`/version`)
    - Relevant logs (with `log_level: debug`)
    - Config (sensitive values redacted)
    - Steps to reproduce
3. **Include system info:**
    - OS/Docker version
    - Mount type
    - Providers used

**Sanitize config before sharing:**

```bash
cat config.json | sed 's/"api_key": ".*"/"api_key": "REDACTED"/g'
```
