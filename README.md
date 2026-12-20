<p align="center">
  <img src="internal/web/static/ark-logo.png" alt="Ark Logo" width="140">
</p>

<h1 align="center">Ark — Offline Internet Archive</h1>

<p align="center">
  <strong>Self-hosted, offline-first knowledge hub for local networks and grid-down independence.</strong>
</p>

Ark is basically your own pocket-sized offline internet that runs from one tiny file on Windows, Linux, or macOS without needing Docker or any extra setup. Once you fire it up, anyone on your local Wi-Fi can open it in a browser to read offline Wikipedia and books, check street-level maps, look up home remedies or emergency triage and survival flowcharts, chat with a local AI backed by your own files, use graphing/solar/radio/Morse calculators, share files on a local bulletin board, scan your local network, host your own static websites, or message over LoRa radios—and you can save standalone copies of the tools straight to your phone or laptop so they keep working even if the main computer isn't around.

---

## What's Inside

- **Home & Global Search (`/`)** — Unified search across your offline library, Wikipedia/ZIM archives, maps, remedies, bulletin posts, and AI chat history.
- **Library & Native ZIM Reader (`/library`)** — Read `.zim` archives (Wikipedia, Wikibooks with images, WikiMed, Stack Exchange, and more) directly in Ark with fast title search, table of contents, theme switching, inline Ask AI links, and OPDS 1.2 (`/opds`) for e-readers like KOReader, ReadEra, and Calibre.
- **Get Content & Kiwix Catalog (`/kiwix`, `/get-content`)** — Browse and download curated bundles or individual ZIM archives and regional maps. Automatically hides when Ark detects it is offline (or when **Force Offline Mode** is enabled in Settings).
- **Remedy, Triage & Survival Flow Maps (`/field-guide`)** — Searchable home and natural remedies plus sourced interactive **Triage & Trauma** and **Survival** decision trees with inline technique tutorials, risk disclaimers, a tourniquet timer, a 110 BPM CPR metronome, Morse SOS tone & flash (with epilepsy warning), and ultra-compact 2-column printable decision sheets.
- **Offline Maps (`/maps`)** — Vector `.pmtiles` viewer with multi-format coordinate Fly To (DD, DDM, DMS, `geo:`, `@lat,lng`, UTM), compact expandable Saved Pins drawer with color/icon drop-pin mini menu, GPX/KML/GeoJSON import/export, draggable **Measure** tool (distance, bearing, area), and native offline A* road/trail **Routing** with draggable `A`/`B` markers, turn-by-turn steps, and SRTM `.hgt` elevation / 915 MHz LoRa line-of-sight profiles.
- **ARK Chat (`/ask`)** — Local RAG assistant connected to Ollama/LM Studio/OpenAI-compatible servers, with **Quick** and **Thinking** modes, configurable `topK`, stop generation, inline citations with destination titles, code-block copy buttons, and per-device AI settings.
- **Calculators & Unit Converters (`/tools`)** — Graphing calculator, everyday math, solar/battery runtime, radio/antenna, Morse code translator (with bidirectional letter ↔ Morse highlighting), and dozens of unit converters—plus standalone offline HTML downloads (automatically serving the right format for desktop/Android or iPhone/iPad).
- **Feed & LAN Drop (`/lan-drop`)** — Local bulletin board and file drop (up to 256 MB) with inline previews, message pinning, `#hashtag` filtering, and a collapsible live list of connected devices/users (host can rename, allow one-time renames, or ban IPs).
- **Built-in & Custom Apps** — Native **Network Scanner** (`/network`) with host sweep and port range slider, **LoRa Mesh** (`/mesh`) bridge, optional Docker/Podman apps from `catalog/`, and custom hosted websites with a built-in **Ace** code editor (`/sites/`).
- **System & Settings (`/system`, `/settings`)** — Live CPU/RAM/disk/battery telemetry, **Storage Analyzer & Cleanup Advisor** (finds duplicate ZIM versions and large files), restart/shutdown controls with in-place update support, LAN passcode & per-client feature restrictions, peer discovery for nearby Ark instances, and 8 themes (light, dark, OLED, CRT, red-light night vision). Remote devices get their own isolated client-side Settings page.

---

## Disk Footprint (No Content Installed)

- **Binary:** **20.65 MB** (`ark.exe` on Windows built with `-trimpath -ldflags="-s -w"`) — down from 25.07 MB after pre-gzipping embedded vendor assets (MapLibre, Ace, KaTeX, `.pbf` fonts, `htmx.min.js`), optimizing `ark-logo.png`, compressing `fieldguide` data, and replacing heavy SDK dependencies (`github.com/docker/docker`, `go.opentelemetry.io/*`, `gopkg.in/yaml.v3`) with lean stdlib implementations.
- **Empty `data/` directory:** **< 1 MB** (`ark.db`, `ark.log`, and empty content folders).

*Content packs (ZIM archives, `.pmtiles` maps, SRTM `.hgt` elevation tiles, drug labels, AI models, and optional Docker/Podman images) only use disk space when you download them.*

---

## System Requirements

| Tier | CPU | RAM | Disk | Notes |
|---|---|---|---|---|
| **Minimum** | 1–2 cores | 512 MB–1 GB (Linux)<br>2 GB (Windows/macOS) | ~25 MB + content | Runs native Core, ZIM reader, Maps, Remedy/Flowcharts, Calculators, Feed, Network Scanner, and LoRa Radio with no Docker/Podman. |
| **Recommended** | 4+ cores | 4 GB (with optional containers)<br>8+ GB (with local AI models) | SSD + content | Smooth FTS5 search, optional Docker/Podman apps, and local LLM inference. |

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
go build -trimpath -ldflags="-s -w" -o ark ./cmd/ark
./ark run -data-dir ./data -port 8080
```

> **Note on LAN Encryption:** Ark serves plain HTTP on your local network so phones and laptops never need to install certificates or click through browser warnings. Your Wi-Fi router's WPA2/WPA3 already encrypts traffic over the air.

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
         Ark Command Center (:8080)
     Native Go 1.27 · SQLite WAL · FTS5
      Pre-gzipped Embedded Assets · Plain HTTP
                     │
     ┌───────────────┼───────────────┐
     ▼               ▼               ▼
Native Engines   /a/<id>/        Job Queue
(ZIM Reader,     App Proxy       (Downloads,
 PMTiles Maps,   (Optional       AI Indexing,
 ARK Chat, Mesh, Docker/Podman   USB Export)
 Network Scan)   REST Client)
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
