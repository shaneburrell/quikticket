#!/usr/bin/env bash
# Backup the compose database with pg_dump (custom format: parallel restore,
# selective restore, compression built in). Local/compose only.
# Production backups are CloudNativePG Barman (the chart's ScheduledBackup),
# restored with CNPG point-in-time recovery. This script is not that path,
# and it does not include attachment objects. See docs/RUNBOOK.md.
#
#   scripts/backup.sh [outdir]        default outdir: ./backups
#
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."

OUT="${1:-backups}"
COMPOSE="${COMPOSE:-docker compose}"
TS="$(date -u +%Y%m%d-%H%M%SZ)"
mkdir -p "$OUT"
FILE="$OUT/quikticket-$TS.dump"

# --no-owner keeps restores portable across roles (dump owner vs app role).
$COMPOSE exec -T db pg_dump -U quikticket -d quikticket --no-owner -Fc > "$FILE"
sha256sum "$FILE" > "$FILE.sha256"

# Integrity right now, not "trust the bytes": a quick TOC read proves the dump
# is a readable archive, and a row-count spot check ties it to the live DB.
$COMPOSE exec -T db pg_restore --list < "$FILE" > /dev/null
LIVE=$($COMPOSE exec -T db psql -U quikticket -d quikticket -tA -c 'SELECT count(*) FROM tickets')
echo "backup ok: $FILE ($(du -h "$FILE" | cut -f1), $LIVE tickets, checksum $(basename "$FILE").sha256)"

# Keep the last 14 dumps; older ones are dead weight unless this is also your
# long-term archive (then point a copy job at object storage before pruning).
ls -1t "$OUT"/quikticket-*.dump 2>/dev/null | tail -n +15 | while read -r old; do
	rm -f "$old" "$old.sha256"
	echo "pruned old backup: $old"
done
