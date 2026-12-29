---
title: Real Debrid Setup
description: Configure Real Debrid provider.
---

Real Debrid is one of the supported Debrid providers.

## Get API Key

1. Go to [https://real-debrid.com/apitoken](https://real-debrid.com/apitoken)
2. Copy your API key

## Configuration

### Via Setup Wizard

During first run:

1. Select **Real Debrid** as provider type
2. Paste your API key
3. Continue setup

### Via config.json

```json
{
  "debrids": [
    {
      "provider": "realdebrid",
      "name": "Real Debrid",
      "api_key": "YOUR_API_KEY_HERE"
    }
  ]
}
```

## Advanced Options

### Multiple API Keys

Rotate between multiple keys for higher throughput:

```json
{
  "debrids": [
    {
      "provider": "realdebrid",
      "download_api_keys": [
        "KEY_1",
        "KEY_2",
        "KEY_3"
      ]
    }
  ]
}
```

### Rate Limiting

Respect Real Debrid's rate limits:

```json
{
  "debrids": [
    {
      "provider": "realdebrid",
      "rate_limit": "200/minute"
    }
  ]
}
```

### Proxy Support

Route requests through a proxy:

```json
{
  "debrids": [
    {
      "provider": "realdebrid",
      "proxy": "http://proxy.example.com:8080"
    }
  ]
}
```

## Multiple Providers

You can add multiple Real Debrid accounts:

```json
{
  "debrids": [
    {
      "provider": "realdebrid",
      "name": "RD Primary",
      "api_key": "KEY_1"
    },
    {
      "provider": "realdebrid",
      "name": "RD Secondary",
      "api_key": "KEY_2",
      "priority": 1
    }
  ]
}
```

Decypharr tries the providers in order of `priority`, lowest first, and moves on when one cannot take the torrent.

## Troubleshooting

### API Key Invalid

- Verify key at [https://real-debrid.com/apitoken](https://real-debrid.com/apitoken)
- Ensure no extra spaces when copying

### Rate Limit Errors

Reduce `rate_limit` or add more `download_api_keys`.

### No Free Slots

- Remove old torrents from [https://real-debrid.com/torrents](https://real-debrid.com/torrents)
- Or add a second provider, which Decypharr uses when the first is full

See [Configuration Reference](../configuration/#debrid-providers) for all Debrid options.
