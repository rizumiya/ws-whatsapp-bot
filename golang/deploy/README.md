# Deploy versi Go

Salinan file yang dipakai di VPS (`/opt/stacks/wa-bot`). Kalau file di VPS diubah, perbarui juga di sini.

## Yang harus sudah ada di server
- Docker dengan Compose.
- Jaringan Docker `edge` dan `data`:
  `docker network create edge` dan `docker network create data`
- PostgreSQL yang bisa dijangkau dengan nama host `postgres` di jaringan `data`, dengan database dan user yang sudah dibuat. Tabel dibuat otomatis oleh aplikasi.

## Pasang dari awal
Jalankan dari folder utama repo di server:

```bash
D=/opt/stacks/wa-bot
mkdir -p $D/src
cp golang/deploy/{Dockerfile,compose.yml,deploy.sh} $D/
cp -r golang/{cmd,config,internal,go.mod,go.sum,openapi.yaml} public $D/src/
```

Buat `$D/.env`, lalu batasi aksesnya dengan `chmod 600 $D/.env`:

```
MASTER_API_KEY=
DB_USER=
DB_PASSWORD=
DB_NAME=
```

Pengaturan opsional, misalnya `DEVICE_NAME`, `PROVISIONER_KEYS`, dan `SEND_DELAY_MIN`, ada di `.env.example`. `PORT`, `DB_HOST`, dan `DB_PORT` sudah diatur di `compose.yml`.

Lalu jalankan:

```bash
$D/deploy.sh
curl -s localhost:3100/health
```

Aplikasi hanya terbuka di `127.0.0.1:3100`, jadi akses dari luar perlu reverse proxy.

## Perbarui
Simpan versi yang sedang berjalan, salin kode baru dengan perintah `cp` yang sama, lalu jalankan `deploy.sh`:

```bash
docker tag wa-bot:local wa-bot:prev
```

Kembali ke versi sebelumnya:

```bash
docker tag wa-bot:prev wa-bot:local
cd /opt/stacks/wa-bot && docker compose up -d
```

## Cadangan
Repo ini tidak menyimpan `.env` dan isi database. Sesi WhatsApp tersimpan di database, jadi tanpa cadangan database semua nomor harus dipindai ulang.
