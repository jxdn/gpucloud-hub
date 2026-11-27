# gpucloud-hub

[![ci](https://github.com/jxdn/gpucloud-hub/actions/workflows/ci.yaml/badge.svg)](https://github.com/jxdn/gpucloud-hub/actions/workflows/ci.yaml)
[![License](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)

Control plane for NUS-IT GPU Cloud: REST API, auth, state store, workload rendering, cluster and inference proxies, web terminal.

> **Status: pre-alpha.** Under construction, not for production use.

Part of **NUS-IT GPU Cloud**: a self-hosted control plane that connects Kubernetes clusters, deploys and exposes LLM inference endpoints (OpenAI-compatible), and gives you kubectl from a web portal or CLI.
Start at [gpucloud-platform](https://github.com/jxdn/gpucloud-platform).

## Development

```bash
make lint    # golangci-lint
make test    # go test -race ./...
make build   # binaries into ./bin
```

For work across repos, clone [gpucloud-platform](https://github.com/jxdn/gpucloud-platform) and run
`make workspace`: it clones the sibling repos into one folder and writes a `go.work`.


## License

Apache License 2.0. See [LICENSE](LICENSE).
