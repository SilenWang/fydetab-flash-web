#!/bin/bash
# P9 offline self-test: the device collector and the page reader, end to end,
# without a board.
#
# It builds the collector for the host, writes a synthetic disk with a GPT whose
# only free run inside the 32 MiB window is LBA 34..63 (the P7b shape), packs a
# small log tree, writes the container raw into that run, verifies the read-back
# and then reads the dump the same way the page and `pixi run lbdump` do.
#
# Run: pixi run p9-selftest
set -uo pipefail
cd "$(dirname "$0")/.."

WORK="${P9_SELFTEST_DIR:-dist/p9/selftest}"
rm -rf "$WORK"
mkdir -p "$WORK/logs/logs/chrome" "$WORK/logs/logs/ui" "$WORK/logs/logs/system"
FAILS=0
CHECKS=0

check() {
  local name="$1" want="$2" got="$3"
  CHECKS=$((CHECKS + 1))
  if [ "$want" = "$got" ]; then
    echo "ok   $name = $got"
  else
    echo "FAIL $name = $got (want $want)"
    FAILS=$((FAILS + 1))
  fi
}

echo "== 1. build the collector for the host =="
if ! CGO_ENABLED=0 go build -trimpath -o "$WORK/collector" ./cmd/lbdumpd; then
  echo "P9_SELFTEST_FAIL (collector build)"
  exit 1
fi
echo "ok   collector $(stat -c %s "$WORK/collector" 2>/dev/null || stat -f %z "$WORK/collector") bytes"

echo "== 2. synthetic GPT disk with the P7b free run =="
go run ./cmd/lbdump -make-gpt "$WORK/disk.img" -disk-sectors 0x20000 \
  -partitions 'RWFW:64:65536,KERN-A:69632:300,STATE:73728:57311' >"$WORK/make-gpt.json" 2>"$WORK/make-gpt.err" || {
  echo "P9_SELFTEST_FAIL (make-gpt)"; cat "$WORK/make-gpt.err"; exit 1
}
echo "ok   disk.img $(stat -c %s "$WORK/disk.img" 2>/dev/null || stat -f %z "$WORK/disk.img") bytes"

echo "== 3. synthetic stateful log tree =="
# chrome is the highest-priority file but far too large for the 15 KiB region;
# ui.LATEST and messages are small and must survive the truncation.
node -e 'process.stdout.write("chrome log line\n".repeat(4096))' >"$WORK/logs/logs/chrome/chrome"
printf 'ui.LATEST line\n' >"$WORK/logs/logs/ui/ui.LATEST"
printf 'kernel message\n' >"$WORK/logs/logs/system/messages"
printf 'snapshot\n' >"$WORK/logs/logs/system/status.txt"

echo "== 4. collector: derive the region and write the container =="
"$WORK/collector" -device "$WORK/disk.img" -state-dir "$WORK/logs" \
  -status "$WORK/status.json" -max-bytes 15360 -tag p9-selftest 2>"$WORK/collector.err"
COLLECT_RC=$?
check "collector exit code" "0" "$COLLECT_RC"
node - "$WORK/status.json" <<'EOF'
const fs = require('fs');
const status = JSON.parse(fs.readFileSync(process.argv[2], 'utf8'));
const assert = (name, want, got) => {
  if (String(want) !== String(got)) {
    console.log(`FAIL ${name} = ${JSON.stringify(got)} (want ${JSON.stringify(want)})`);
    process.exitCode = 1;
  } else {
    console.log(`ok   ${name} = ${JSON.stringify(got)}`);
  }
};
assert('status.ok', true, status.ok);
assert('status.kind', 'ok', status.kind);
assert('status.written', true, status.written);
assert('status.verified (read-back sha256)', true, status.verified);
assert('region.lba', 34, status.region?.lba);
assert('region.sectors', 30, status.region?.sectors);
assert('region.source', 'gpt-free-run', status.region?.source);
assert('payload.truncated', true, status.payload?.truncated);
assert('payload kept ui.LATEST', true, (status.payload?.files ?? []).some((f) => f.path === 'logs/ui/ui.LATEST'));
assert('payload dropped chrome', true, (status.payload?.dropped ?? []).some((f) => f.path === 'logs/chrome/chrome'));
EOF
[ $? -eq 0 ] || FAILS=$((FAILS + 1))

echo "== 5. second cycle is skipped when nothing changed =="
"$WORK/collector" -device "$WORK/disk.img" -state-dir "$WORK/logs" \
  -status "$WORK/status.json" -max-bytes 15360 -tag p9-selftest 2>>"$WORK/collector.err"
node -e '
const fs = require("fs");
const status = JSON.parse(fs.readFileSync(process.argv[1], "utf8"));
if (status.kind !== "unchanged") { console.log("FAIL second cycle kind = " + status.kind); process.exit(1); }
console.log("ok   second cycle kind = unchanged");
' "$WORK/status.json" || FAILS=$((FAILS + 1))

echo "== 6. read the dump back the way the page does =="
go run ./cmd/lbdump -image "$WORK/disk.img" -lba 34 -out "$WORK/logs.tar.gz" >"$WORK/read.json" 2>"$WORK/read.err"
READ_RC=$?
check "lbdump exit code" "0" "$READ_RC"
node - "$WORK/read.json" <<'EOF'
const fs = require('fs');
const report = JSON.parse(fs.readFileSync(process.argv[2], 'utf8'));
const assert = (name, want, got) => {
  if (String(want) !== String(got)) {
    console.log(`FAIL ${name} = ${JSON.stringify(got)} (want ${JSON.stringify(want)})`);
    process.exitCode = 1;
  } else {
    console.log(`ok   ${name} = ${JSON.stringify(got)}`);
  }
};
assert('read.ok', true, report.ok);
assert('read.location.lba', 34, report.location?.lba);
assert('read.report.payloadBytes', report.location?.header?.payloadLen, report.report?.payloadBytes);
assert('read sha256 matches header', report.location?.header?.payloadSha256, report.report?.payloadSha256);
EOF
[ $? -eq 0 ] || FAILS=$((FAILS + 1))

echo "== 7. payload contents (manifest + kept files) =="
mkdir -p "$WORK/extract"
tar -xzf "$WORK/logs.tar.gz" -C "$WORK/extract" || { echo "FAIL tar extract"; FAILS=$((FAILS + 1)); }
test -f "$WORK/extract/LBDUMP-INFO.txt" && echo "ok   LBDUMP-INFO.txt present" || { echo "FAIL manifest missing"; FAILS=$((FAILS + 1)); }
grep -q 'logs/chrome/chrome' "$WORK/extract/LBDUMP-INFO.txt" && echo "ok   manifest lists the dropped chrome log" || { echo "FAIL manifest does not list the drop"; FAILS=$((FAILS + 1)); }
test "$(cat "$WORK/extract/thoriumos-debug-logs/logs/ui/ui.LATEST")" = "ui.LATEST line" && echo "ok   ui.LATEST content intact" || { echo "FAIL ui.LATEST content"; FAILS=$((FAILS + 1)); }
test -f "$WORK/extract/thoriumos-debug-logs/logs/chrome/chrome" && { echo "FAIL chrome log should have been dropped"; FAILS=$((FAILS + 1)); } || echo "ok   oversized chrome log was dropped"

echo "== 8. no logs means a quiet no-op =="
mkdir -p "$WORK/emptylogs"
"$WORK/collector" -device "$WORK/disk.img" -state-dir "$WORK/emptylogs" \
  -status "$WORK/status-empty.json" -max-bytes 15360 2>>"$WORK/collector.err"
node -e '
const fs = require("fs");
const status = JSON.parse(fs.readFileSync(process.argv[1], "utf8"));
if (status.ok !== false || status.kind !== "no-dump") {
  console.log("FAIL empty dir status = " + JSON.stringify({ ok: status.ok, kind: status.kind }));
  process.exit(1);
}
console.log("ok   empty log dir -> no-dump, nothing written");
' "$WORK/status-empty.json" || FAILS=$((FAILS + 1))

echo "== 9. the boot hook only invokes the collector when logs exist =="
HOOK="${P9_OVERLAY_DIR:-/mnt/openfyde/patches/thoriumos-p9}/overlay/chromeos-base/thoriumos-lbdump/files/thoriumos-lbdump.sh"
if [ ! -f "$HOOK" ]; then
  echo "skip hook test: $HOOK is not present (set P9_OVERLAY_DIR to the P9 patch dir)"
else
mkdir -p "$WORK/fakebin"
cat >"$WORK/fakebin/fake-collector" <<'EOF'
#!/bin/sh
echo "invoked $*" >>"$FAKE_CALLS"
EOF
chmod +x "$WORK/fakebin/fake-collector"
: >"$WORK/calls-empty"
THORIUMOS_DEBUG_STATE_DIR="$WORK/emptylogs" THORIUMOS_LBDUMP_BIN="$WORK/fakebin/fake-collector" \
  THORIUMOS_LBDUMP_ONCE=1 THORIUMOS_LBDUMP_LOG="$WORK/hook.log" \
  FAKE_CALLS="$WORK/calls-empty" bash "$HOOK"
test ! -s "$WORK/calls-empty" && echo "ok   no logs -> collector not invoked" || { echo "FAIL collector invoked without logs"; FAILS=$((FAILS + 1)); }
: >"$WORK/calls-logs"
THORIUMOS_DEBUG_STATE_DIR="$WORK/logs" THORIUMOS_LBDUMP_BIN="$WORK/fakebin/fake-collector" \
  THORIUMOS_LBDUMP_ONCE=1 THORIUMOS_LBDUMP_LOG="$WORK/hook.log" \
  FAKE_CALLS="$WORK/calls-logs" bash "$HOOK"
grep -q 'invoked' "$WORK/calls-logs" && echo "ok   logs present -> collector invoked" || { echo "FAIL collector not invoked with logs"; FAILS=$((FAILS + 1)); }
fi

echo
if [ "$FAILS" -eq 0 ]; then
  echo "P9_SELFTEST_OK (checks=$CHECKS node_asserts=2 failures=0) work=$WORK"
  exit 0
fi
echo "P9_SELFTEST_FAIL failures=$FAILS work=$WORK"
exit 1
