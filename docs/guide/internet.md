# Access from the internet

You don't need this to watch at home. For the way from outside there are two:

- **A VPN**, e.g. Tailscale or the one of your router. Nothing about the recorder changes, and nobody else can reach it. Do this if you can.
- **A reverse proxy with https**, described here. Anybody on the internet can then try to talk to the recorder. Please read [Security](security.md) first.

Never forward a port of your router to the recorder itself. By default it refuses everything that comes from the internet.

## The recorder

In `compose.yaml`:

```yaml
    environment:
      FIBRE_RECORDER_EXPOSURE: internet
      FIBRE_RECORDER_LISTEN: "127.0.0.1:8080"          # only the proxy on this computer gets in
      FIBRE_RECORDER_TRUSTED_PROXIES: "127.0.0.1/32"
      FIBRE_RECORDER_PUBLIC_URL: "https://tv.example.com"
```

From now on the recorder only talks to the proxy, at home as well, and only about requests that came by https. It doesn't announce itself on the local network any more, and there is no pairing code in the log: run `docker exec fibre-recorder fibre-recorder pair`.

This needs `network_mode: host`, as in `compose.yaml`. If the proxy runs on another computer, use `":8080"` and that computer's address, e.g. `"192.168.1.2/32"`.

## Synology

1. **A name and a certificate.** Control Panel, *External Access*, *DDNS*: add a Synology name and let it get a certificate from Let's Encrypt.
2. **The proxy.** Control Panel, *Login Portal*, *Advanced*, *Reverse Proxy*, *Create*:
   - Source: HTTPS, the name, port 443.
   - Destination: HTTP, `localhost`, 8080.
   - *Custom Header*: add `X-Forwarded-Proto` with the value `https`, and `X-Forwarded-For` with the value `$proxy_add_x_forwarded_for`.
3. **The certificate for it.** Control Panel, *Security*, *Certificate*, *Settings*: choose the name's certificate for the new entry.
4. **The router.** Forward port 443 to the NAS, and only that one.

## nginx

```nginx
server {
    listen 443 ssl;
    server_name tv.example.com;
    # ssl_certificate, ssl_certificate_key

    proxy_set_header Host $host;
    proxy_set_header X-Forwarded-For $remote_addr;
    proxy_set_header X-Forwarded-Proto $scheme;

    location / {
        proxy_pass http://127.0.0.1:8080;
    }
    # The address of a video is enough to watch it for some hours, so it
    # shouldn't be in a log.
    location /media/ {
        proxy_pass http://127.0.0.1:8080;
        proxy_buffering off;
        access_log off;
        error_log /dev/null;
    }
}
```

Other proxies need the same: the two `X-Forwarded` headers, and no log of addresses below `/media/`, not even for errors. DSM has no setting for that. So if you send somebody the logs of its proxy, remove those lines.

## Check it

From outside your network, e.g. with a phone without Wi-Fi:

- `https://tv.example.com/healthz` shows `{"status":"ok"}`.
- `http://` and your IP address with port 8080 shows nothing.

## Without a proxy

With `tls.cert_file` and `tls.key_file` the recorder speaks https itself. You have to renew the certificate and restart the recorder yourself.

## fail2ban

After ten failed attempts in 15 minutes, the recorder refuses an address for a while. If you want to block it for everything, the log has a line for each failure. This is a filter for fail2ban:

```ini
[Definition]
failregex = msg="authentication failed" client=<ADDR>(?:\s|$)
```
