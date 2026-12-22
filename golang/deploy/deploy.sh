#!/usr/bin/env bash
# Bangun ulang & jalankan bot WA (versi Go). Kode di ./src.
set -euo pipefail
cd "$(dirname "$0")"
docker compose build
docker compose up -d
docker compose ps
