# Security

What the recorder protects, against whom, and what it can't do.

## What there is to protect

- **The addresses of your playlists and streams.** They often contain your user name and password with the provider. The API never shows them, and they aren't in the log.
- **Your recordings**, and what you watch.
- **Your network.** The recorder loads addresses that others wrote: in playlists, guides and streams.

## Who may do what

- Every request needs a token. There is one admin token, in the data folder, and one for each paired app. Revoking an app's token also ends what it's playing.
- Whoever pairs gives a name. Everybody has their own playlists. Recordings are for all, or, with `recording.separate = true`, only for those who booked them. The admin token sees everything.
- A name that somebody has can only be used again with a code from their own app, or from the recorder itself: its log, or `fibre-recorder pair`. So keep those to yourself if you want to keep people apart.
- Pairing codes have six digits, are valid for five minutes, and work once. After five wrong tries they're void.
- After ten failed attempts in 15 minutes, an address is refused for a while.
- The address of a video works without a token, because players can't send one. It contains a long random part and stops working some hours after the last use.

## At home (the default)

With `exposure = "lan"`, requests from addresses on the internet are refused, even if a port of your router is forwarded by accident. Your own network's IPv6 addresses count as home, although they are public. This relies on seeing the real address. A program in between hides it: Docker with `ports:` and IPv6, or rootless Docker (see [Docker](docker.md#without-the-hosts-network)), or a proxy on your network.

Requests aren't encrypted at home. Somebody who can read your network's traffic can read the tokens. If you don't trust your network, use https or a VPN.

An app sends its token only after the recorder has shown that it is the one the app paired with. So when the phone is in another network, a device there at the same address doesn't get the token.

Tailscale and similar networks count as home.

## From the internet

With `exposure = "internet"` the recorder doesn't start without https or a trusted proxy. With a proxy, it refuses everybody else. See [Access from the internet](internet.md).

## What the recorder loads

- Only `http` and `https`. Never from the computer it runs on, never from addresses that cloud servers use for their secrets. That's checked for every connection, also after a redirect.
- Your own network is allowed, because many sources are there. So a malicious playlist could make the recorder send requests to devices at home. It doesn't get to see the answers, but if you have no sources at home, turn it off with `sources.allow_private = false`.
- ffmpeg reads what comes from a stream. For HLS streams it loads the pieces itself, but only through the recorder, which checks every connection as above. It gets no shell, and no secrets but its own password for the recorder, which works only while it records.

## The container

It runs as an ordinary user, without any privileges, and can write only to its two folders. `compose.yaml` takes care of that: keep those lines.

## What it can't do

- **Somebody with access to the data folder** has everything: the tokens, the playlists, the list of recordings. The same goes for your backups.
- **Somebody with the admin token or a paired app** can delete recordings: all of them, or with `recording.separate = true` and a paired app only their own.
- **`recording.separate`** keeps recordings apart in the app. In the recordings folder everybody who has access to it sees all files. And it can't hide that the recorder is busy: if there's no room for a recording, the app says that others are in the way, but not what.
- **An HLS stream over https** could name a piece in a way that makes ffmpeg connect to that address itself, without the recorder's check. Only a web proxy at that address would answer it. Streams over http don't have this gap.
- **Updates** don't come by themselves, unless you let [`update.sh`](docker.md#updates) install them. ffmpeg is part of the image, so update it now and then even if you don't miss anything.

Found a hole? Please don't open an issue. Use *Report a vulnerability* on the repository's *Security* page.
