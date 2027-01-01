# Unified agent interface

The private runner starts a gateway for each job:

```go
job, err := startProviderGateway(ctx, parent, model)
if err != nil {
    return err
}
defer job.Close()
// Keep ctx and job alive until the agent exits.
```

`startProviderGateway(context.Context, string, string) (*providerSocket, error)`
is in package `main`. The broker supplies a private job directory on its
staging volume. Each call creates a fresh 0700 directory
with one 0600 Unix socket at `job.Path`. Cancellation or `job.Close()` closes
connections and removes the socket and directory. The broker changes ownership
of both to 10001:10001 before launching the agent.

* Keep the existing agent restrictions and use `--network=none`. Mount the
  socket directory read-only at `/run/doov` using `volume-subpath`. Never
  share its parent or the broker control volume.
* Pass the image arguments `--unified MODEL` with the same trusted model
  string. Send only task bytes on stdin, then EOF. Stdout remains OpenCode
  JSON events. The single-argument direct mode still reads `key\n` first.
* The daemon selects `OPENAI_API_KEY` or `OPENCODE_API_KEY` by model prefix.
  Unified mode requires environment keys. The agent sets a dummy value and
  `providers.<id>.settings.baseURL` to `http://127.0.0.1:18765/v1`.

Only JSON POSTs to these exact targets are forwarded:

| Provider | Local path | HTTPS destination |
|---|---|---|
| `openai` | `/v1/responses` | `https://api.openai.com/v1/responses` |
| `opencode-go` | `/v1/chat/completions` | `https://opencode.ai/inference/go/openai/v1/chat/completions` |
| `opencode-go` | `/v1/responses` | `https://opencode.ai/inference/go/openai/v1/responses` |

The UTF-8 JSON object must contain exactly one top-level `model` string equal
to the configured model ID without the provider prefix or `#variant`. The
broker checks the full model including variant; the gateway does not validate
reasoning settings. Aliases that send a different ID, other provider protocols,
WebSocket upgrades, redirects, compressed requests and arbitrary paths are
unsupported. Successful responses stream unchanged. Each job allows 128
request attempts to supported endpoints, at most four concurrent and 8 MiB
per request. These limits do not enforce a spending quota.

For `opencode-go` only, the gateway sets `User-Agent: Doov/1.0` and
`x-opencode-session` on both endpoints. It generates a random opaque ID once
per job and reuses it for every request, including retries within that job.
The gateway builds the headers itself and ignores guest credentials and
session identifiers. OpenAI receives neither the Go session nor the Doov
user agent.

[OpenCode Go](https://opencode.ai/docs/go/) requires **Settings → Privacy →
Regions → Global** for the DeepSeek V4.1 Flash and V4 Pro models. A workspace
owner or admin can choose this if the expanded processing regions comply with
your data policy. Doov never changes privacy settings or switches providers.

On worker failure, the broker reports a fixed category for the last completed
upstream request. A successful retry clears an earlier error. Local request
rejections do not set a provider diagnosis. Without an upstream failure, the
broker reports a worker execution or output failure. Only allowlisted
`Doov-Failure` codes travel on private `/run` HTTP 500 responses; provider
429 and 503 responses do not signal broker overload or disconnection.
See [safe diagnostics](operations.md#unified-inference-diagnostics).

To exercise the pinned CLI against a synthetic HTTPS streaming fixture, set
`DOOV_TEST_OPENCODE` to its absolute binary path and run
`go test -run TestNetworklessAgent -v .` on Linux with Python 3, `unshare`,
Unix sockets and user, network and mount namespaces available.
