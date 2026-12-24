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

## Web search

Without configuration this gateway has no web access. `CW_SEARCH_CONFIG` names
a JSON file that describes one or more search services. Any HTTP API that
answers in JSON fits, with no code for a particular service:

```json
{
  "providers": {
    "example": {
      "label": "Example Search",
      "url": "https://api.example.com/v1/search",
      "headers": {"Authorization": "Bearer ${EXAMPLE_SEARCH_KEY}"},
      "body": {"query": "{query}", "count": 8},
      "results": "data.items",
      "fields": {"title": "title", "url": "link", "snippet": "summary"}
    },
    "example-get": {
      "url": "https://search.example.org/search",
      "method": "GET",
      "params": {"q": "{query}", "format": "json"},
      "results": "results",
      "fields": {"snippet": "content"}
    }
  }
}
```

| Key | Meaning |
| --- | --- |
| provider name | Lower-case ASCII, used in `/设置 搜索 <name>`. `default` is reserved for "no search". |
| `label` | Name shown to the owner. |
| `url`, `method` | Endpoint; `POST` (default) or `GET`. Redirects are refused. |
| `headers`, `params`, `body` | Request headers, URL query and JSON body. `{query}` in `params` or any string of `body` becomes the search text. `${NAME}` is read from the environment at start, so keys stay in `.env`. |
| `results` | Dotted path to the result list, for example `data.items` or `answer.0.hits`. Leave it out when the answer itself is the list. |
| `error` | Dotted path that is set (not `false`, `0`, `""` or empty) when the service reports an error with HTTP 200. Use it if the service does that; otherwise an error text could pass for a result. |
| `fields` | Dotted paths of `title`, `url` and `snippet` inside one result (default: the same names). |

An MCP server that accepts `tools/call` without a session works the same way:

```json
{
  "providers": {
    "example-mcp": {
      "url": "https://mcp.example.com/mcp",
      "headers": {"X-API-Key": "${EXAMPLE_MCP_KEY}", "Accept": "application/json, text/event-stream"},
      "body": {"jsonrpc": "2.0", "id": 1, "method": "tools/call",
               "params": {"name": "search", "arguments": {"query": "{query}"}}},
      "error": "result.isError",
      "results": "result.content",
      "fields": {"snippet": "text"}
    }
  }
}
```

The server has to answer with a plain JSON body, not an event stream.

`formal`, `private`, `search` and `research` tasks then offer the model a
`web_search` function (OpenAI tool calling, which the model must support). A
failed search is reported to the model and the reply continues without it. The
model sees at most 8 results per search: title, URL and snippet are cut at
1000 characters each and the whole at 12,000. One reply searches at most 4
times (`research`: 12) and stops when a third of its time is left. Queries and
results are not logged.

`CW_SEARCH_PROVIDER` is the service in use until the owner chooses one with
`/设置 搜索` (`CW_V3224_SEARCH_PROVIDER=1` in the bot). The choice is kept in
`CW_SEARCH_STATE_FILE`, by default the file `search-provider` next to the
gateway key, and wins after a restart. With Compose, mount the config into the
gateway from an extra override file:

```yaml
services:
  gateway:
    environment:
      CW_SEARCH_CONFIG: /etc/chatwarden/search.json
    volumes:
      - ./search.json:/etc/chatwarden/search.json:ro
```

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
