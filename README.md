# Gode

Pure-Go AI-Native Go IDE built on [MyGo](https://github.com/egoist/mygo), uniting **Winc** floating-island craft, **GoLand** daily ergonomics, and **Passenger** MCP AI-native collaboration.

## Highlights

- **Winc Island Architecture**: OKLCH-calibrated `Winc 夜航` (Dark) & `Winc 晴昼` (Light) palettes, Compact Middle Folders, Auto-Follow explorer, Provisional preview tabs, Side-by-Side Split Editor (`⌘\`), Bezier Ribbon Git Diff, and 3-Way Merge.
- **First-Class Go (`gopls` + `dlv` + `pprof`)**:
  - `workspace/applyEdit` refactors, selection-aware Quick Fixes (`⌥Enter`), auto-import on completion accept, Signature Help, Inlay Hints, Workspace Symbols (`⌘⌥O`), Type Definition (`⇧⌘B`), Smart Interface → Implementation Jump (`⌘B`), Cross-File Rename (`⇧F6`).
  - Native interactive `▶ Run` / `Debug` / `⚡ Profile Bench` CodeLens blocks above every Go test & benchmark, streaming `go test` with `-coverprofile` editor line coverage, and `pprof` CPU/Heap/Goroutine profiling with click-to-source.
  - Shared Delve DAP debugger with Goroutine switching, expandable struct/map/slice variable tree, frame-scoped Eval REPL, `⇧F7` Smart Step Into (`stepInTargets`), and `dlv attach`.
- **Passenger AI-Native MCP Gateway (39 Tools)**:
  - Unified local Unix Socket IPC (`gode --mcp <dir>`) with transparent Late-Attach when the GUI opens later.
  - Permission Broker with 120s approval modal, red/green Diff preview for `editor_edit`, per-tool session approval, Multi-File AI Review Queue, and 1-click Claude Code / Cursor registration.

## Quick Start

```bash
# Build & run on any Go repository
go build -o bin/gode ./cmd/gode
./bin/gode /path/to/your/go-repo

# Jump directly into an already-open Gode window
./bin/gode /path/to/your/go-repo/main.go:42:10

# Run as MCP server (attaches to live GUI or falls back to headless with Late-Attach)
./bin/gode --mcp /path/to/your/go-repo

# Package macOS Gode.app
./scripts/package-macos.sh
```

After changing `fileAssociations` in `mygo.json`, run `python3 scripts/sync-macos-document-types.py` to refresh the macOS file and folder declarations.
