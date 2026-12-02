# Go gateway

The Go binary implements the public Gateway API. It uses the same `CW_LLM_*`,
`CW_GATEWAY_HOST`, `CW_GATEWAY_PORT`, `CW_GATEWAY_KEY_FILE` and
`CW_SESSION_TURNS` settings as the Python gateway. The bot uses the same
`/v1/execute` endpoint and bearer key with either implementation. The Go
gateway times out each model task within its profile budget and rejects
redirects from the configured model endpoint.

## Run with Compose

With the usual `.env` and volumes in place:

```sh
docker compose -f docker-compose.yml -f docker-compose.go.yml up --build -d --force-recreate gateway bot
```

The bot shares the gateway's network namespace. Let Compose update both
services when switching implementations. Run the same command with only the
base Compose file to switch back to Python, keeping the volumes. Reusable model sessions and
request IDs are held in process memory and reset when the gateway restarts.

For the offline demo, add `-f docker-compose.demo.yml` after the Go override
and omit the service names so Compose also starts the fake model.

## Build and check

```sh
(cd gateway/go && go test -race ./... && go build -trimpath -o /tmp/chatwarden-gateway .)
CW_TEST_GATEWAY_BIN=/tmp/chatwarden-gateway python3 -m unittest tests.test_go_gateway_contract
```

Run the resulting binary with the same environment as the Python gateway. The
Compose override sets `CW_GATEWAY_INIT_KEY=1` so a fresh secret volume gets a
new key automatically. Existing nonempty keys are read from the shared volume.

## Relay to a deployment-specific gateway

A deployment with its own gateway contract can run the Go listener in relay
mode. Set `CW_GATEWAY_RELAY_URL` to an explicit loopback HTTP origin such as
`http://127.0.0.1:9643`. Set `CW_GATEWAY_RELAY_ROUTES` to a comma-separated
list of exact method and path pairs such as
`GET /health,POST /v1/execute`. Bind the listener to a literal private or
loopback address with `CW_GATEWAY_HOST`. Use a distinct socket for the
upstream listener, on the same host or network namespace as the relay.

The relay forwards request bodies, query strings, bearer headers and upstream
responses. The upstream is responsible for authenticating each endpoint and
executing all tasks. The relay uses a direct connection to the configured
origin and has no alternate destination or retry policy for POST requests.
Keep the original listener's network access controls on the relay address.
The public Compose override selects the native Go implementation.

For a backend that is available only over a filesystem-protected Unix socket,
set `CW_GATEWAY_RELAY_SOCKET` to its absolute path instead of
`CW_GATEWAY_RELAY_URL`. Set `CW_GATEWAY_RELAY_PEERS` to the comma-separated
literal IP addresses allowed to reach the relay. This address check uses the
direct TCP peer, before forwarding, and ignores client-supplied forwarding
headers. The backend must continue to authenticate each endpoint. Its Unix
socket should grant access only to the relay and the service administrator.
