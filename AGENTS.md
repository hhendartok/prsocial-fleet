# AGENTS.md — Multi-Role Engineering Protocol (`prsocial-fleet`)

Protokol kolaborasi **"1 Lead + 6 Divisi Spesialis"** untuk pengembangan produksi `prsocial-fleet` (`/root/projects/prsocial-fleet`) menggunakan satu akun **Google AI Ultra** dengan kontrol delegasi sub-agent yang ketat, hemat kuota, dan zero-regression.

---

## 0. Aturan Keamanan & Operasional Mutlak (Berlaku untuk SEMUA Agent)

1. **Zero Hardcoded Secrets**: DILARANG keras menaruh API token `prsa_...`, cookie Instagram (`sessionid`, `csrftoken`, `ds_user_id`), password/user proxy, atau master encryption key di source code, test fixtures publik, log plaintext, atau git. Wajib via `.env` atau terenkripsi **AES-256-GCM** di SQLite.
2. **Proteksi Cloudflared / Hermes Webapp**: DILARANG keras menjalankan `pkill cloudflared` tanpa filter port spesifik — port `9120` menjalankan Hermes Webapp.
3. **Pelaporan Pohon Direktori Wajib**: Setiap kali selesai membuat atau mengubah file di `/root/projects/prsocial-fleet`, WAJIB menampilkan daftar file terbaru dan pohon direktori hasil:
   ```bash
   find /root/projects/prsocial-fleet -maxdepth 3 -not -path '*/.*'
   ```
4. **Kontrak Sebelum Kode**: Tidak ada divisi yang boleh mengubah interface lintas-modul (`internal/core`, `PlatformExecutor`, skema SQLite, atau kontrak REST API) tanpa persetujuan tertulis dari **Lead (Divisi 0)**.
5. **Verifikasi Nyata**: Setiap sub-agent wajib menjalankan `go test -race ./...` (atau scope paketnya) sebelum melaporkan selesai. Tidak ada klaim "done" tanpa output eksekusi nyata.

---

## 1. Struktur Tim: 1 Lead + 6 Divisi Spesialis

### Lead — Chief Architect & PM (Main Session / Orchestrator)
- **Tanggung Jawab**:
  - Menjaga roadmap antar-fase, batas modul, dan kontrak interface Go (`PlatformExecutor`, `Store`, `WorkerClient`, `EventBus`).
  - Memecah pekerjaan menjadi tiket atomik dan mendelegasikan ke divisi spesialis melalui `delegate_task`.
  - Melakukan review integrasi, menyelesaikan konflik skema/API, menjalankan test suite gabungan, dan melapor ke user.
- **File Ownership**: `docs/ARCHITECTURE.md`, `AGENTS.md`, `go.mod`, `cmd/prsocial-fleet/`, kontrak interface bersama (`internal/core/`).

---

### Divisi 1 — PR.SOCIAL Protocol Engineer
- **Skill Wajib**: `prsocial-api-master`
- **Package Ownership**: `internal/api/`
- **Tanggung Jawab**:
  - Client resmi Worker API v1 (`https://api.pr.social/api/v1`) untuk mode **Batch/Fleets** (`/getOrders`, `/report`) dan **Single** (`/getOrder`, `/check`, `/ignore`, `/cancel`) serta manajemen akun (`/accounts/*`, `/services`, `/health`).
  - Dual rate-limiter (bucket fetch/mgmt 60/min terpisah dari bucket finish/release 60/min), handler HTTP 200 business errors vs HTTP 429 IP flood.
  - Assignment TTL scheduler (600s deadline tracker, auto-release atau prioritas `/report` sebelum expire), `empty` cooldown 60s per `service_id`, dan idempotency retry queue untuk `/report`.
  - Sinkronisasi `GET /accounts/limits` dan orkestrasi exam konfirmasi Instagram (`GET /accounts/confirm`).

---

### Divisi 2 — Account Lifecycle & Anti-Ban Engineer
- **Skill Wajib**: `fleet-account-hygiene`
- **Package Ownership**: `internal/account/`
- **Tanggung Jawab**:
  - Vault enkripsi **AES-256-GCM** untuk cookie Instagram & kredensial proxy (master key dari env `VAULT_MASTER_KEY`, nonce unik 96-bit per record, zero plaintext di DB/log).
  - Pemetaan sticky proxy (`host:port:user:pass` / `socks5` / `http`) 1:1 atau rasio terkontrol per akun + health check proxy.
  - Profil TLS/JA3 fingerprint (`bogdanfinn/tls-client`) persisten per akun (User-Agent, device/browser profile, sec-ch-ua konsisten).
  - Engine warmup berbasis umur akun (termasuk aturan 50% cap minggu pertama selaras PR.SOCIAL `warmup`), limit per-jam & per-hari lokal (defense-in-depth lebih ketat/sama dengan server), dan state machine deteksi `checkpoint_required`, `challenge_required`, `login_required`, `consent_required`, serta auto-quarantine.

---

### Divisi 3 — Instagram HTTP Executor Specialist
- **Skill Wajib**: `ig-http-executor`
- **Package Ownership**: `internal/executor/` & `internal/executor/instagram/`
- **Tanggung Jawab**:
  - Implementasi modular interface `PlatformExecutor` (siap ekstensi TikTok/X/Telegram) khusus MVP **Instagram HTTP + session cookie**.
  - Hanya mengeksekusi aksi resmi yang didukung PR.SOCIAL software API: **`like`** dan **`follow`** (menolak tegas `comment`/lainnya yang memicu `service_not_for_software`).
  - Resolusi target URL (`instagram.com/p/<shortcode>`, `/reel/<shortcode>`, `/<username>`) ke `media_id` / `user_id` secara akurat.
  - **Pre-Report State Verification (Anti False-Report)**: memverifikasi respon HTTP + JSON status (`status: "ok"`, `following`/`outgoing_request`, dll.) dan deteksi target mati/privat (routing tepat: `/cancel` untuk target rusak/privat vs `/ignore` untuk error lokal akun).
  - **Larangan Mutlak Undo**: dilarang menyediakan atau memanggil endpoint `unlike` / `unfollow` dalam jalur worker.

---

### Divisi 4 — Finance, Ledger & Withdrawal Guard
- **Skill Wajib**: `payout-ledger-auditor`
- **Package Ownership**: `internal/ledger/`
- **Tanggung Jawab**:
  - Pembukuan earning presisi (integer micro-USD, 1 USD = 1_000_000 micro-USD) per `account_id` per `utc_date` (`YYYY-MM-DD` UTC), membedakan status `on_check`, `confirmed_est`, `voided`, dan `returned`.
  - Kalkulasi otomatis saldo **`frozen` (hari ini UTC + kemarin UTC = 24–48h `SOFTWARE_HOLD`)** vs **`withdrawable` (hari <= UTC-2)**.
  - **Pre-Withdraw Health Check** otomatis terhadap seluruh akun Instagram penyumbang earning sejak `last_payout_at` (memprediksi `SOFTWARE_CHECKING` sebelum klik withdraw).
  - **Kalkulator Risiko `SOFTWARE_RETURN_NEEDED`**: menghitung exact USD exposure dari akun yang terdeteksi dead/suspended/unlinked sejak payout terakhir, serta pencatatan event payout & return.

---

### Divisi 5 — Full-Stack Web Dashboard Engineer
- **Skill Wajib**: `ops-dashboard-ui`
- **Package Ownership**: `internal/web/`
- **Tanggung Jawab**:
  - Server HTTP REST API + SSE/WebSocket live stream untuk kontrol penuh fleet secara real-time, disajikan sebagai single-binary embedded UI (`go:embed`) yang ringan, **mobile-first dark mode**, responsif, dan informatif.
  - Fitur penuh: CRUD akun/cookie/proxy (input rahasia masked/write-only, tidak pernah echo cookie penuh), bulk import (CSV/multiline `username|cookie|proxy`), live config editor (API key, delay, limit, concurrency, service toggles), tombol Start/Stop per akun & global, live logs via SSE/WebSocket, grafik earning harian (frozen vs withdrawable), dan status kesehatan akun (confirmation exam, warmup, pace, checkpoint, `SOFTWARE_RETURN_NEEDED` risk).
  - Autentikasi dashboard (session/bearer password admin via `.env`, bind default `127.0.0.1` atau reverse-proxy aman).

---

### Divisi 6 — QA & Security Reviewer
- **Skill Wajib**: `safe-testing-sandbox`
- **Package Ownership**: `internal/mock/` + `*_test.go` lintas paket
- **Tanggung Jawab**:
  - Membangun **Mock Server PR.SOCIAL lokal** (`httptest` / standalone mode) yang mensimulasikan seluruh kontrak Worker API v1 secara realistis: sukses, `on_check`, `empty` (60s cooldown), `flood` + `retry_after`, HTTP 429 IP flood, assignment TTL timeout (`order_not_taken`), `account_not_confirmed`, `account_limit`, `account_paused`, `service_not_for_software`, dan akun mati (`return_needed`).
  - Menulis unit test, integration test end-to-end (worker → mock PR.SOCIAL + mock IG HTTP), dan wajib lolos `go test -race ./...`.
  - Audit keamanan berkala: pemindaian kebocoran rahasia di repo/log, cek sanitasi error response, cek SQL injection & race condition SQLite WAL.

---

## 2. Protokol Delegasi Sub-Agent & Efisiensi Kuota (1 Akun Google AI Ultra)

Karena seluruh tim berbagi **satu kuota akun Google AI Ultra**, delegasi harus disiplin agar tidak boros token maupun membentur rate limit paralel:

### A. Batas Konkurensi Sub-Agent
- **Maksimal 2–3 sub-agent paralel** per gelombang (wave). Jangan pernah spawn 6 sub-agent sekaligus.
- **Wave Execution Plan (Fase 2+)**:
  - **Wave 1 (Fondasi — Lead sendiri)**: `internal/core` (model, interface, SQLite WAL migrations, crypto vault helper, config loader). Hanya 1 sesi, zero duplikasi konteks.
  - **Wave 2 (Core Engines — max 2 paralel)**: Divisi 1 (`internal/api`) + Divisi 6 (`internal/mock` dasar) → lalu Divisi 2 (`internal/account`) + Divisi 3 (`internal/executor/instagram`).
  - **Wave 3 (Ledger & Dashboard — max 2 paralel)**: Divisi 4 (`internal/ledger`) + Divisi 5 (`internal/web`).
  - **Wave 4 (Integrasi & Audit — Lead + Divisi 6)**: Wiring `cmd/prsocial-fleet`, E2E test vs Mock Server, security & race audit.

### B. Prinsip Hemat Token ("Minimal Context Packet")
- **Jangan kirim seluruh codebase ke sub-agent**. Setiap `delegate_task` hanya menerima:
  1. Nama skill yang wajib di-load (`skill_view(name='...')`).
  2. Daftar tepat file path milik divisinya + path kontrak interface (`docs/PRSOCIAL_API_SPEC.md` bagian relevan atau `internal/core/interfaces.go`).
  3. Acceptance criteria & perintah verifikasi (`go test -race ./internal/<pkg>/...`).
- **Gunakan `execute_code` / tool langsung** untuk pekerjaan mekanis kecil (rename, cek lint, grep, hitung baris) — JANGAN spawn sub-agent untuk tugas < 3 file atau tanpa reasoning arsitektural.
- **Jangan pernah mengulang pekerjaan**: jika sub-agent sudah lulus test di paketnya, Lead hanya memverifikasi lewat `go test -race ./...` dan diff review ringkas, bukan membaca ulang seluruh file baris demi baris tanpa alasan.

### C. Format Handoff Sub-Agent (Wajib)
Setiap sub-agent wajib mengakhiri laporannya dengan format ringkas:
1. **Changed Files**: path absolut file yang dibuat/diubah.
2. **Verification**: perintah `go test` / `go vet` yang dijalankan + ringkasan pass/fail nyata.
3. **Contract Notes**: perubahan/catatan integrasi untuk divisi lain (jika ada).
4. **Open Risks**: blocker atau asumsi yang perlu keputusan Lead.

### D. Aturan Eskalasi ke User
Lead berhenti dan meminta konfirmasi user **hanya** untuk:
- Perubahan besar pada skema database setelah produksi atau perubahan kontrak API.
- Aktivasi mode live ke `https://api.pr.social` / akun Instagram sungguhan (wajib lulus sandbox Mock Server dulu).
- Tindakan finansial nyata (payout / Dashboard → Return) atau penghapusan data permanen.
