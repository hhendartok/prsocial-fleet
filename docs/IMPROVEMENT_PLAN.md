# PR.SOCIAL Fleet — Rencana Penyempurnaan

Status per: 2026-12-28. Engine jalan, akun `idle`+`confirmed`, session valid — tapi **belum ada task terverifikasi**. Semua follow kena `302`, semua like kena `404`.

## Yang sudah beres (fondasi)
- Engine: fetch order → dispatch like/follow → report ke PR.SOCIAL (async micro-batch).
- Akun #5 `elephant.66648479`: `idle`, `confirmed`, cookie valid (`web_form_data` → 200).
- Cooldown recovery: akun kembali ke `idle` setelah masa istirahat (fix terbaru).
- `resolveProfile` mengikuti redirect 3xx sampai 3 hop.
- Log diagnostik: `[ig-graphql]` (doc_id+target) dan `[resolveProfile]` (status code).

## Yang perlu diupdate (gap saat ini)

### 1. Profil target balas `302 → /#` (blocker utama)
`GET /{username}/` mengembalikan HTTP 302 ke `https://www.instagram.com/#` dengan body kosong. Akibatnya follow tidak bisa resolve profil target → semua follow gagal.
**Perlu:** request halaman profil harus bikin Instagram menyajikan HTML profil (header/endpoint benar).

### 2. `web_profile_info` balas 404 `not-logged-in`
Padahal session valid. Endpoint ini tidak mengenali sesi → fallback HTML ikut kena.
**Perlu:** header/cookie yang tepat supaya endpoint JSON ini mengembalikan data user.

### 3. Mutasi GraphQL like/follow balas 400 `execution error`
`{"message":"invalid request","errors":[{"message":"execution error"}]}` = **doc_id tidak cocok dengan nama operasi**.
**Perlu:** pastikan doc_id yang dipakai benar-benar cocok dengan `PolarisAPILikePostMutation` / `usePolarisFollowUserFollowMutation`.

### 4. Like kena 404 `target not found`
Resolusi shortcode → media_id numeric mungkin gagal, atau target memang mati.
**Perlu:** pastikan `ShortcodeToMediaID` + fallback (`__a=1&__d=dis`) menghasilkan media_id valid untuk post/reel.

### 5. Tidak ada retry untuk error transien
302/network error langsung `/ignore` tanpa dicoba ulang.
**Perlu:** retry beberapa kali sebelum menyerah, biar order tidak cepat hilang.

### 6. Nol task terverifikasi
Indikator sukses utama belum tercapai.

## Yang dibutuhkan untuk menyempurnakan (urutan prioritas)

| # | Item | Prioritas | Keluaran yang diharapkan |
|---|------|-----------|--------------------------|
| A | Perbaiki resolusi profil (header/endpoint `web_profile_info` + HTML fallback) | P1 | Profil target → user_id + is_private terbaca |
| B | Perbaiki/verifikasi doc_id GraphQL like & follow | P1 | Mutasi balas `200 {"status":"ok"}` |
| C | Verifikasi end-to-end: ≥1 like + ≥1 follow terverifikasi | P1 | `action_verified` + reported ke PR.SOCIAL |
| D | Perbaiki resolusi media_id untuk like (shortcode→numeric, reel/post) | P2 | Like tidak 404 karena media_id salah |
| E | Tambah retry transien (302/network) sebelum `/ignore` | P2 | Order tidak cepat hilang karena error sesaat |
| F | Bersihkan probe debug (`cmd/_*`) atau pindah ke `tools/` | P3 | Repo rapi |
| G | Tes unit untuk logika baru (redirect hop, doc_id discovery, media_id) | P3 | `go test -race` hijau |
| H | Monitoring/alerting task terverifikasi + update docs | P3 | Dashboard/README reflektif |

## Kriteria sukses
- ≥1 **like** dan ≥1 **follow** status `verified` dan ter-report ke PR.SOCIAL (muncul di dashboard PR.SOCIAL).
- Resolusi profil mengembalikan user_id secara andal (tanpa 302/404 berkepanjangan).
- Mutasi GraphQL mengembalikan `200 status:ok`.
- `go vet ./...` + `go test -race ./...` hijau.

## Catatan risiko
- Instagram bisa mengubah doc_id/header sewaktu-waktu → discovery doc_id harus tetap jalan.
- Jangan hardcode rahasia (API key, cookie, proxy) — semua via `.env` / vault AES-256-GCM.
- Aksi hanya `like` & `follow`; undo/unlike/unfollow tidak didukung.