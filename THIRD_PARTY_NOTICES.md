# Third-party notices

This project's own source code is licensed under the MIT License (see [LICENSE](LICENSE)).

A compiled `telegram-mcp` executable also contains the Go modules listed below, each under its own license. All of them are permissive licenses (MIT, MIT-0, BSD-3-Clause, ISC, Apache-2.0); none is a copyleft license. Release archives include `THIRD_PARTY_LICENSES.txt` with the full license text of every module, as these licenses require. This file is an inventory, not legal advice.

Modules compiled into the bridge (from `go list -deps`, with each license identified from the module's own license file):

| Module | Version | License |
|---|---|---|
| github.com/andybalholm/brotli | v1.2.1 | MIT |
| github.com/cenkalti/backoff/v4 | v4.3.0 | MIT |
| github.com/cespare/xxhash/v2 | v2.3.0 | MIT |
| github.com/coder/websocket | v1.8.15 | ISC |
| github.com/dustin/go-humanize | v1.0.1 | MIT |
| github.com/go-faster/errors | v0.8.0 | BSD-3-Clause |
| github.com/go-faster/jx | v1.2.0 | MIT |
| github.com/go-faster/xor | v1.0.0 | BSD-3-Clause |
| github.com/google/jsonschema-go | v0.4.3 | MIT |
| github.com/google/uuid | v1.6.0 | BSD-3-Clause |
| github.com/gotd/ige | v0.3.0 | MIT |
| github.com/gotd/log | v0.1.0 | Apache-2.0 |
| github.com/gotd/neo | v0.1.5 | BSD-3-Clause |
| github.com/gotd/td | v0.162.0 | MIT |
| github.com/klauspost/compress | v1.19.1 | BSD-3-Clause, with Apache-2.0 and MIT parts (see its LICENSE) |
| github.com/mattn/go-isatty | v0.0.24 | MIT |
| github.com/modelcontextprotocol/go-sdk | v1.8.0 | Apache-2.0 for new contributions, MIT for earlier ones (see its LICENSE) |
| github.com/ncruces/go-strftime | v1.0.0 | MIT |
| github.com/refraction-networking/utls | v1.8.2 | BSD-3-Clause |
| github.com/remyoudompheng/bigfft | v0.0.0-20230129092748-24d4a6f8daec | BSD-3-Clause |
| github.com/segmentio/asm | v1.2.1 | MIT-0 |
| github.com/segmentio/encoding | v0.5.4 | MIT |
| github.com/yosida95/uritemplate/v3 | v3.0.2 | BSD-3-Clause |
| go.opentelemetry.io/otel | v1.44.0 | Apache-2.0 |
| go.opentelemetry.io/otel/trace | v1.44.0 | Apache-2.0 |
| go.uber.org/atomic | v1.11.0 | MIT |
| go.uber.org/multierr | v1.11.0 | MIT |
| golang.org/x/crypto | v0.57.0 | BSD-3-Clause |
| golang.org/x/net | v0.60.0 | BSD-3-Clause |
| golang.org/x/oauth2 | v0.35.0 | BSD-3-Clause |
| golang.org/x/sync | v0.23.0 | BSD-3-Clause |
| golang.org/x/sys | v0.49.0 | BSD-3-Clause |
| golang.org/x/term | v0.46.0 | BSD-3-Clause |
| golang.org/x/time | v0.15.0 | BSD-3-Clause |
| modernc.org/libc | v1.77.1 | BSD-3-Clause |
| modernc.org/mathutil | v1.7.1 | BSD-3-Clause |
| modernc.org/memory | v1.12.1 | BSD-3-Clause |
| modernc.org/sqlite | v1.60.1 | BSD-3-Clause (contains a transpiled copy of SQLite, which is in the public domain) |
| rsc.io/qr | v0.2.0 | BSD-3-Clause |

The Go standard library and runtime are licensed under the BSD-3-Clause license.

Update this table whenever `telegram-bridge/go.mod` changes.
