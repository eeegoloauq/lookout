# lookout

Single-binary uptime monitor for HTTP, TCP, DNS, domain expiry, and push heartbeats. Serves a status board/API, stores state in files, and sends Telegram alerts.

## Commands

```sh
CGO_ENABLED=0 go build -o lookout ./cmd/lookout
./lookout validate config.yaml
./lookout run config.yaml
go run ./cmd/lookout demo
go vet ./...
go test -race ./...
go run honnef.co/go/tools/cmd/staticcheck@v0.7.0 ./...
gofmt -l .
```

CI validates `config.example.yaml` with placeholder secrets — re-run after config changes. Use `testing/synctest` for clock-sensitive tests where applicable (some existing tests still use real sleeps).

## Deploy and rollback

Version tags publish release binaries, checksums, and a container image. Systemd setup: [README.md](README.md). `contrib/lookout-update` checks SHA256SUMS, validates config, restarts the unit, probes `/healthz`, and rolls back on failure. Manual rollback: reinstall a prior binary from `/var/backups/lookout`, restart, check `/healthz`.

## Decisions and gotchas

- Alerting defaults on. State changes enter a durable outbox before Telegram delivery and leave only after confirmation; never bypass or drop events.
- `validate` rejects invalid config before `run` starts, with actionable errors per setting.
- HTTP probes disable keep-alives (re-observing DNS, TCP, TLS each run) and ignore proxy env vars.
- Keep push tokens out of logs, API responses, and status pages. Mute endpoints are loopback-only.
- Status board is server-rendered with a small inline script to defer refresh while a row is open (meta refresh fallback).
- File storage, full connection probes, and board scope are deliberate ([docs/design.md](docs/design.md)). No database, cache, or external queue.
- Probes never return errors: failures are `check.Result` with a reason.
- Tests use reserved example domains/addresses only, never real hosts.

Roadmap: `ROADMAP.md`.
