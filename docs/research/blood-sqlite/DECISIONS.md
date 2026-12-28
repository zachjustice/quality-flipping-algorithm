# Integration decisions

- Use the MIT bloody-sqlite wrapper and official SQLite C engine. Keep the fork local to the QFA branch so driver and application changes can be tested and rolled back together. Preserve license and source provenance.
- Target the existing Go application. Blood owns the driver operations. Go retains database/sql, business logic, journal ownership checks and the existing market scorer integration. Avoid duplicate pools and caches.
- Start with a native ABI. The current CGO-disabled Linux release stays available as the fallback. Keep the candidate opt-in until the maintainer selects it for deployment.
- The research catalogue used schema v58. The implementation branch starts at dd34fecc with v59 and ADR 0023. Follow the code at the branch tip for current requirements.

Append evidence, rejected alternatives and implications when a task changes an assumption.

## S1 starting evidence

The serial smoke passed on macOS arm64 with Blood 0.0.25. The generated C header exposes thread enter/leave. The C shim keeps both calls and the Blood operation on one OS thread. The smoke uses an in-memory database with a new connection per call, so it says nothing about file durability, concurrency or realistic request latency.

On Linux, the pinned x86_64 **compiler binary** requires x86-64-v3 (readelf -n). BLOOD_CPU=generic controls generated code. The default Docker emulation on this Mac exposes only v2. For compatibility testing use an amd64 Debian bookworm container with Go 1.26.12, clang-16 and lld-16 on PATH. When emulating on arm64, set BLOOD_EMULATOR inside the container to the path of the arm64 Debian qemu-user-static package's qemu-x86_64-static executable. The spike passes -cpu max to this emulator for the compiler. Use native Linux for release measurements. Check the release artifact's own CPU requirements separately.

The Linux amd64 serial round trip also passed under emulation. On this Mac, running the amd64 Go 1.26.12 compiler under Docker emulation crashed in its package parser twice, including with GOMAXPROCS=1. For a repeat run on arm64, keep the intermediate outputs from spike.sh after the Blood build. Copy smoke.h, libsmoke.so, main.go and go.mod into /work in a native arm64 golang:1.26.12-bookworm container with gcc-x86-64-linux-gnu and libc6-dev-amd64-cross. Run the following in /work.

```sh
CGO_ENABLED=1 CC=x86_64-linux-gnu-gcc GOOS=linux GOARCH=amd64 go build -o smoke .
```

Copy smoke and libsmoke.so to /work in an amd64 bookworm container, make smoke executable and run ./smoke there. This exercises the actual amd64 application under emulation. Native Linux performance and thread behavior remain open. The v59 DDL also passed probe.c with FKs enabled, while probe.py reported unsupported on v59 with the pure-Blood engine.
