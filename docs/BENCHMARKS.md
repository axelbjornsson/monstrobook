# Performance & Resource Benchmarks

Monstrobook is built to be fast and lightweight enough to run comfortably on modest hardware (Raspberry Pi, mini-PCs, low-RAM pods) while handling large libraries without OOM kills.

## 1. Large-Library Endpoint Latency & Container Resources

Measured side by side in identical `linux/arm64` containers (**4 CPUs / 2 GB RAM** each, Apple Silicon host) against fresh copies of the same **8,000-book (~162.5 MB)** stock Audiobookshelf SQLite database (`1,230` authors, `662` series, `2,000` progress records, `3,000` listening sessions).

All requests are live end-to-end HTTP calls with cache-busting query parameters so Express's `ApiCacheManager` cannot mask database latency; numbers are medians across repeated runs after warm-up.

### Endpoint Latency (median ms)

| Action | Upstream TS (`v2.38.0`) | `audiobookshelf-plus` | **Monstrobook (Go)** | vs. Upstream | vs. Plus |
|---|---:|---:|---:|---:|---:|
| **Authors (Sort by # Books)** | 204.7 ms | 7.3 ms | **4.1 ms** | **49.7×** | **1.8×** |
| **Authors (Sort by Name)** | 50.6 ms | 6.6 ms | **2.4 ms** | **20.8×** | **2.7×** |
| **Library Grid (Collapse Series)** | 974.8 ms | 43.5 ms | **58.7 ms** | **16.6×** | 0.74× |
| **Narrators Page** | 130.6 ms | 19.4 ms | **16.9 ms** | **7.7×** | **1.2×** |
| **User Yearly Listening Stats** | 170.7 ms | 169.2 ms | **30.5 ms** | **5.6×** | **5.5×** |
| **Series (Sort Last Book Added)** | 160.8 ms | 92.0 ms | **41.6 ms** | **3.9×** | **2.2×** |
| **Series (Sort by # Books)** | 158.4 ms | 110.0 ms | **42.5 ms** | **3.7×** | **2.6×** |
| **Series (Sort by Name)** | 151.9 ms | 100.0 ms | **41.9 ms** | **3.6×** | **2.4×** |
| **Filter Menu Data (Cold Load)** | 389.6 ms | 67.8 ms | **108.6 ms** | **3.6×** | 0.62× |
| **Library Grid (Offset 5,000)** | 24.9 ms | 21.1 ms | **9.1 ms** | **2.7×** | **2.3×** |
| **Full Home Page (`/personalized`)** | 139.8 ms | 69.4 ms | **51.0 ms** | **2.7×** | **1.4×** |
| **Library Grid (Sort by Duration)** | 41.4 ms | 25.4 ms | **27.1 ms** | **1.5×** | 0.94× |
| **Live Library Search** | 116.0 ms | 84.3 ms | **76.1 ms** | **1.5×** | **1.1×** |
| **Concurrent (15 Writes + 3 Reads)** | 163.2 ms | 129.7 ms | **116.2 ms** | **1.4×** | **1.1×** |
| **Library Stats Page** | 180.6 ms | 157.9 ms | **173.6 ms** | **1.04×** | 0.91× |
| **Library Grid (Filter by Genre)** | 44.8 ms | 31.2 ms | **60.1 ms** | 0.75× | 0.52× |

### Container Resource Usage (cgroup v2, same 8,000-book workload)

| Metric | Upstream TS (`v2.38.0`) | `audiobookshelf-plus` | **Monstrobook (Go)** |
|---|---:|---:|---:|
| **Steady-State RAM (`memory.current`, post-workload)** | 613.6 MB | 490.8 MB | **78.1 MB** *(7.9× less than Upstream, 6.3× less than Plus)* |
| **Peak RAM (`memory.peak`, incl. page cache)** | 668.5 MB | 501.5 MB | **400.0 MB** |
| **Idle RAM (post-startup, incl. page cache)** | 280.0 MB | 415.3 MB | **322.4 MB** |
| **Workload CPU Time (`cpu.stat`)** | 19,433 ms | 7,569 ms | **6,610 ms** *(2.9× less than Upstream)* |
| **Total CPU Time (incl. startup)** | 20,406 ms | 8,583 ms | **6,919 ms** *(2.95× less than Upstream)* |
| **Config Disk (`/config`, DB + indexes)** | 162.6 MB | 166.5 MB | **166.8 MB** |
| **Container Image (`linux/arm64`)** | 128.0 MB | 131.5 MB | **12.1 MB** *(server-only; ~80 MB full image w/ ffmpeg + UI)* |

> **SQLite tuning & rollback note:** Monstrobook enables `WAL` mode with a 4-connection read pool + 1-connection write pool and creates 25 non-breaking `idx_monstro_*` indexes on startup. On clean shutdown it checkpoints (`wal_checkpoint(TRUNCATE)`) and restores `DELETE` journal mode so upstream v2.37.2 / v2.38.0 / v2.39.0 / v3.0.0 / v3.0.1 can reopen `/config/absdatabase.sqlite` directly. Set `SQLITE_JOURNAL_MODE=DELETE` if `/config` resides on an NFSv3 share without WAL locking.

---

## 2. Library Scanning (Native Go vs. `ffprobe` / `ffmpeg`, SMB over Wi-Fi)

Measured on 12 real audiobook author folders (`16` books, `50` M4B/MP3 tracks, `777` chapters, ~300 hours of audio) over an SMB/Wi-Fi mount:

| Operation | `ffprobe` / `ffmpeg` | **Native Go** | Speedup | Parity |
|---|---:|---:|---:|---|
| **Full Library Scan** | 9.61 s | **0.64 s** | **14.9× faster** | 16/16 books, 50/50 tracks, 777/777 chapters, 0.00 s duration diff |
| **Cover Resize (`16` covers, `width=400`, JPEG)** | 1.38 s | **1.10 s** | **1.26× faster** | Zero `ffmpeg` spawns |

> **Native media handling:** Monstrobook uses seek-based pure-Go parsers for MP4/M4B/M4A, MP3, FLAC, and Ogg (Opus & Vorbis) audio probing and embedded cover extraction, plus a pure-Go JPEG/PNG image resizer — avoiding `ffprobe`/`ffmpeg` process spawns while falling back to `ffprobe`/`ffmpeg` automatically for unsupported/exotic formats or WebP encoding. Set `MONSTRO_FORCE_FFMPEG=1` to force external `ffprobe`/`ffmpeg` for A/B testing.
