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

# Record every episode of a show from now on. Start and title are of any of its programmes in the guide.
api "guide?channel=ID"
api series -d '{"channel_id": "ID", "programme": {"start": "2030-01-31T18:30:00+01:00", "title": "Sitcom"}, "time_zone": "Europe/Berlin"}'

# Only the one on Saturdays around 18:30
api series -d '{"channel_id": "ID", "programme": {"start": "2030-02-02T18:30:00+01:00", "title": "Football"}, "time_zone": "Europe/Berlin", "time": {"at": "18:30", "days": ["sat"]}}'

# What a series records next, and what not and why
api series/ID

# End it. What is recorded stays.
api series/ID -X DELETE

# All recordings
api recordings
```

A finished recording is an ordinary MP4 file in the recordings folder.
