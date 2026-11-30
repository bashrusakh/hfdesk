# Reverse proxy

The README has the two rules and the nginx block; this page has the details
behind them.

## What the UI does when the socket fails

After three consecutive failed socket attempts, the connection status shows
`Live updates unavailable — reverse-proxy setup`, or `Offline` when the health
check fails — no answer, or any non-2xx response. The check runs once, at that
third failure; the socket keeps retrying every three seconds, so the status can
stay `Offline` until a socket connects. The in-app link points at the README's
reverse-proxy section.

## The origin check

This rule applies to the `/api/ws` handshake. A request with no `Origin` header
is allowed; this covers native clients such as curl and websocat. Same-origin
means the `Origin` host and port exactly match the request's `Host`. Anything
else is rejected with `403 Forbidden`.

The HTTP API uses a separate CORS policy: with an empty `AllowedOrigins`,
`corsMiddleware` reflects any `Origin` in `Access-Control-Allow-Origin` and does
not return `403`.

`AllowedOrigins` exists inside the server and is consulted by both policies, but
no config-file key, environment variable, or Settings API field sets it. There is
no allowlist to add a domain to.

The WebSocket check is necessary because browsers do not enforce CORS on a WebSocket.
Without it, any page the user visits could open a socket to a localhost-bound
HFDesk and read job state — cross-site WebSocket hijacking.

## nginx

The copy-paste `map` and `location` are in the README's
[Reverse proxy](../README.md#reverse-proxy) section.

`proxy_http_version 1.1` is required because the default HTTP/1.0 connection
cannot carry an upgrade. `proxy_set_header Upgrade $http_upgrade` forwards the
browser's upgrade request, and
`proxy_set_header Connection $connection_upgrade` supplies the matching
hop-by-hop value from the `map`. A proxy that drops either header leaves the UI
retrying even when the rest of the API works.

`$http_host` is the raw `Host` header, including the browser's port. `$host` is
the normalized host name and drops the port. HFDesk compares `Origin` with the
received `Host`, so on a non-standard port `$host` turns a valid same-origin
request into `403`.

## Nginx Proxy Manager

Enable **Websockets Support** on the proxy host and save. NPM 2.17.1 and later
forward the browser's `Host`, including a non-standard port, by default. NPM
2.17.0 works with its shipped `nginx.conf`.

A carried-over 2.16 `nginx.conf` has no `$forward_host` map, so nginx fails to
start for every proxy host on any port because the variable is unknown. Replace
it with the shipped file or add the map. NPM 2.17.1 keeps the map in
`conf.d/include/proxy-variables.conf`, but a carried-over old `nginx.conf` still
needs updating.

A custom map that falls back to `$host` starts but drops the port, so only a
non-standard port returns `403`. NPM 2.16 and earlier forward `$host`; upgrade to
2.17.1 or later when the public URL uses a non-standard port. An Advanced-tab
`proxy_set_header Host` override does not help: NPM renders Advanced at server
level, and its generated `location /` sets `Host` itself.

## Verifying by hand

Run this through the proxy, not against localhost. Replace the scheme and both
`hfdesk.example.com` occurrences with the public URL the browser uses —
`http://` for an HTTP-only proxy, `https://` behind TLS:

```bash
curl -i --http1.1 --max-time 3 \
  -H 'Connection: Upgrade' \
  -H 'Upgrade: websocket' \
  -H 'Sec-WebSocket-Version: 13' \
  -H 'Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==' \
  -H 'Origin: https://hfdesk.example.com' \
  https://hfdesk.example.com/api/ws
```

- `101 Switching Protocols` means success. curl keeps the upgraded socket open,
  so the final `curl: (28)` timeout after `101` is expected.
- `400 Bad Request` means HFDesk did not receive a valid upgrade: the proxy did
  not forward `Connection`/`Upgrade` or stripped the `Sec-WebSocket-*` headers.
- `403 Forbidden` means the request's `Origin` host and port did not match the
  `Host` HFDesk received, usually because the proxy rewrote `Host`.

## Common causes

| Symptom | Cause | Fix |
|---|---|---|
| The connection status says `Live updates unavailable — reverse-proxy setup` while the API works | The WebSocket upgrade is not reaching HFDesk. | Use HTTP/1.1 and forward `Upgrade` and `Connection`. |
| `403` on a standard port | The proxy rewrote `Host`, or `$host` replaced the browser's value. | Pass the browser's `Host`, for example with `$http_host`. |
| `403` only on a non-standard port | NPM 2.16, or a custom map, drops the port. | Use NPM 2.17.1 or later with its shipped `nginx.conf`. |
| `400` during the handshake | The proxy stripped the WebSocket headers. | Forward `Sec-WebSocket-*` unchanged. |
| The connection status says `Offline` | The health check failed: no answer or a non-2xx response. | Fix the proxy path or upstream address, not only the socket. |
| nginx will not start after an NPM upgrade | A carried-over 2.16 `nginx.conf` lacks the `$forward_host` map. | Replace it with the shipped file or add the map. |
