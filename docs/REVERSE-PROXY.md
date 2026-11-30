# Reverse proxy

The dashboard keeps job state live over `/api/ws`; a proxy can pass normal
requests and still break the socket.

## What the UI shows

After three consecutive failed socket attempts the connection status shows
`Live updates unavailable — reverse-proxy setup`, or `Offline` when the health
check fails — no answer or a non-2xx response. The check runs once, at that
third failure, so the status can stay `Offline` until a socket connects; the
socket retries every three seconds. The in-app link points at the README's
reverse-proxy section.

## The rule

The `/api/ws` handshake is accepted with no `Origin` header (native clients) or
when the `Origin` host and port exactly match the request's `Host`. Anything
else is `403`. There is no origin allowlist: `AllowedOrigins` is set by no
config-file key, environment variable, or Settings API field.

The proxy must speak HTTP/1.1 to HFDesk, forward the hop-by-hop `Upgrade` and
`Connection` headers, and pass the browser's `Host` unchanged. `$host` drops a
non-standard port and turns a valid origin into `403`; `$http_host` keeps it.

The HTTP API uses a separate CORS policy: with an empty `AllowedOrigins`, the CORS
middleware reflects any `Origin`, and the API has no authentication. Where the
browser allows the request, a cross-origin page can therefore read API responses
even though the WebSocket handshake is rejected.

Browsers do not enforce CORS on a WebSocket, so without the handshake check any
page the user visits could open a socket to a localhost-bound HFDesk and read
job state — cross-site WebSocket hijacking.

## nginx

The copy-paste example is in the README's
[Reverse proxy](../README.md#reverse-proxy) section. The `map` belongs in
`http`; the `location` belongs in `server`.

## Verify

Run this through the proxy, not against localhost. Use the public scheme, host
and port the browser uses, replacing both `hfdesk.example.com` occurrences:

```bash
curl -i --http1.1 --max-time 3 \
  -H 'Connection: Upgrade' \
  -H 'Upgrade: websocket' \
  -H 'Sec-WebSocket-Version: 13' \
  -H 'Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==' \
  -H 'Origin: https://hfdesk.example.com' \
  https://hfdesk.example.com/api/ws
```

| Result | Meaning |
|---|---|
| `101` | Upgrade forwarded. curl keeps the socket open and ends with the expected `curl: (28)` timeout. |
| `400` | Upgrade headers were not forwarded, or `Sec-WebSocket-*` was stripped. |
| `403` | `Origin` and `Host` disagree, usually because `Host` was rewritten. |

## Common causes

| Symptom | Cause | Fix |
|---|---|---|
| The connection status says `Live updates unavailable — reverse-proxy setup` while the API works | The WebSocket upgrade is not reaching HFDesk. | Use HTTP/1.1 and forward `Upgrade` and `Connection`. |
| `403` on a standard port | The proxy rewrote `Host`, or `$host` replaced the browser's value. | Pass the browser's `Host`, for example with `$http_host`. |
| `403` on a non-standard port | `$host` dropped the port. | Pass `Host` unchanged, for example with `$http_host`. |
| `400` during the handshake | The proxy stripped the WebSocket headers. | Forward `Sec-WebSocket-*` unchanged. |
| The connection status says `Offline` | The health check failed: no answer or a non-2xx response. | Fix the proxy path or upstream address, not only the socket. |
