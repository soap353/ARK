<p align="center">
  <img src="internal/web/static/ark-logo.png" alt="Ark Logo" width="140">
</p>

<h1 align="center">Ark — Offline Internet Archive</h1>

<p align="center">
  <strong>Self-hosted, offline-first knowledge hub for local networks and grid-down independence.</strong>
</p>

Ark is basically your own pocket-sized offline internet that runs from one tiny file on Windows, Linux, or macOS without needing Docker or any extra setup. Once you fire it up, anyone on your local Wi-Fi can open it in a browser to read offline Wikipedia and books, check street-level maps, look up home remedies or emergency triage flowcharts, chat with a local AI backed by your own files, use graphing/solar/radio/Morse calculators, share files on a local bulletin board, or even message over LoRa radios; and you can download standalone copies of the tools straight to your phone or laptop so they keep working even if the main computer isn't around.

---

## Disk Footprint (No Content Installed)

- **Total:** **~23–25 MB** before adding content.
- **Binary:** **22.6 MB** (`ark.exe` on Windows) / **22.3 MB** (`ark-linux` on Linux) — all web UI templates, JS/CSS, and offline viewer assets are embedded.
- **Empty `data/` directory:** **< 1 MB** (`ark.db`, `ark.log`, and empty content folders).

*Content packs (ZIM archives, PMTiles maps, drug labels, AI models, and optional Docker/Podman images) only use disk space when you download them.*

---

## System Requirements

| Tier | CPU | RAM | Disk | Notes |
|---|---|---|---|---|
| **Minimum** | 1–2 cores | 512 MB–1 GB (Linux)<br>2 GB (Windows/macOS) | ~25 MB + content | Runs native Core, ZIM reader, Maps, Calculators, LAN Drop, and LoRa Radio with no Docker/Podman. |
| **Recommended** | 4+ cores | 4 GB (with optional containers)<br>8+ GB (with local AI models) | SSD + content | Smooth FTS5 search, optional Docker/Podman apps (`/apps`), and local LLM inference. |

See [docs/SYSTEM_REQUIREMENTS.md](docs/SYSTEM_REQUIREMENTS.md) for per-app RAM limits and memory tuning.

---

## Quick Start (< 1 minute)

### Option A: Prebuilt Binary

1. Download the binary for your OS from [GitHub Releases](https://github.com/soap353/ARK/releases) (`ark-windows-amd64.exe`, `ark-linux-amd64`, `ark-linux-arm64`, or `ark-darwin-arm64`).
2. Start Ark:
   - **Linux / macOS:** `./ark run -data-dir ./data -port 8080`
   - **Windows:** `.\ark.exe run -data-dir .\data -port 8080`
3. Open [http://localhost:8080](http://localhost:8080).

### Option B: Build from Source (Go 1.27+)

```bash
git clone https://github.com/soap353/ARK.git
cd ARK
go build -o ark ./cmd/ark
./ark run -data-dir ./data -port 8080
```

---

## CLI Commands & Flags

```text
ark [command] [options]
```

| Command | Purpose |
|---|---|
| `run` | Start the Ark Command Center natively on the host (default; no Docker required) |
| `setup-runtime` | Download & configure rootless Podman on Intel Linux (optional, for containerized apps) |
| `update` | Verify an Ed25519-signed offline bundle (`--from <path>`) and stage a binary/DB update |
| `rollback` | Roll back to the previous Ark binary and SQLite database snapshot |
| `usb` | Export selected content categories, sanitized config, and optional images (`--to <path>`) |
| `move-data` | Relocate `ArkData` to a new path (`--to <path>`) with SHA-256 verification |
| `uninstall` | Remove Ark containers, images, volumes, and optionally data (`--all`, `--keep-data`) |

Common `run` flags: `-port` (default `8080`), `-data-dir` (auto-detects `./data` or `./ArkData`), `-no-browser`, `-foreground`, `-container`, `-no-container` (default).

---

## Architecture

```text
Browser / Phone / E-Reader / LoRa Radio (LAN)
                     │
                     ▼
      Ark Command Center (:8080 / TLS)
     Native Go 1.27 · SQLite WAL · FTS5
                     │
     ┌───────────────┼───────────────┐
     ▼               ▼               ▼
Native Engines   /a/<id>/        Job Queue
(ZIM Reader,     App Proxy       (Downloads,
 PMTiles Maps,   (Optional       AI Indexing,
 Ask AI, Mesh)   Docker/Podman)  USB Export)
```

For detailed documentation, see:

- [Architecture & Per-File Reference](docs/ARCHITECTURE.md)
- [System Requirements & Memory Profile](docs/SYSTEM_REQUIREMENTS.md)

---

## Testing

```bash
go test -count=1 ./...
```

---

## License

MIT License — see [LICENSE](LICENSE).
