# Without an app

Everything Fibre Tuner does, you can do with `curl`. The whole API is described in [`openapi.yaml`](../../api/openapi.yaml).

```bash
SERVER=http://192.168.1.5:8080
TOKEN=$(cat config/admin-token)
api() { curl -sS -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" "$SERVER/api/v1/$1" "${@:2}"; }

# Add a playlist. "guide_url" is only needed if the playlist doesn't name its guide.
api playlists -d '{"name": "TV", "url": "https://example.com/tv.m3u", "guide_url": "https://example.com/guide.xml.gz"}'

# Its channels
api "channels?limit=20"

# Record a channel now, until the programme is over
api recordings -d '{"channel_id": "ID", "now": true}'

# Record by time
api recordings -d '{"channel_id": "ID", "title": "News", "start_at": "2030-01-31T20:00:00+01:00", "end_at": "2030-01-31T20:15:00+01:00"}'

# All recordings
api recordings
```

A finished recording is an ordinary MP4 file in the recordings folder.
