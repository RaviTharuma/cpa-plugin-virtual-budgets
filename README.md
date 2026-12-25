# Virtual Budgets (`virtual-budgets`)

Virtual API token auth provider (body opt-out enabled) with USD total/daily/monthly budgets, concurrency/RPM caps, and model/channel ACLs.

Built on CLIProxyAPI Plugin ABI v2 (`cliproxy_plugin_init_v2`, schema v16).

## Build

```bash
CGO_ENABLED=1 go build -trimpath -buildmode=c-shared -o dist/virtual-budgets.$(go env GOOS | sed 's/darwin/dylib/;s/linux/so/;s/windows/dll/') .
```

## Test

```bash
go test -race ./...
go vet ./...
```

## License

MIT
