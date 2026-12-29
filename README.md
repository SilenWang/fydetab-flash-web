# fydetab-flash-web

**English** · [简体中文](README.zh-CN.md)

A browser-based ROM flasher built specifically for the **Fydetab Duo (RK3588)**. It runs on any machine with
Chrome / Chromium — macOS, Linux, Windows, ARM boxes — so the vendor's `upgrade_tool`, which only ships for
x86 Linux and Windows, is no longer in the way.

No backend, no upload, nothing to install: the rockusb protocol and the write state machine are Go compiled to
WebAssembly, USB goes through WebUSB, and images never leave your machine.

## Screenshots

<table width="100%">
  <tr>
    <td width="33%" align="center"><img src="docs/images/web-ui/e1-empty.png" width="283" alt="Idle"><br><sub>Idle — pick a system, pick a device, flash</sub></td>
    <td width="33%" align="center"><img src="docs/images/web-ui/e2-image-dialog.png" width="283" alt="Version picker"><br><sub>Download an image: brand first, then release</sub></td>
    <td width="33%" align="center"><img src="docs/images/web-ui/e7-writing.png" width="283" alt="Writing"><br><sub>Writing — the third tile turns brand red</sub></td>
  </tr>
  <tr>
    <td width="33%" align="center"><img src="docs/images/web-ui/e8-done.png" width="283" alt="Done"><br><sub>Done — the device reboots by itself</sub></td>
    <td width="33%" align="center"><img src="docs/images/web-ui/e9-dark.png" width="283" alt="Dark theme"><br><sub>Dark theme follows the system</sub></td>
    <td width="33%" align="center"><img src="docs/images/web-ui/e10-mobile.png" width="122" alt="390px layout"><br><sub>390px — one column, no overflow</sub></td>
  </tr>
</table>

## Flash a device

1. **Enter flash mode.** Power the tablet off, connect USB, hold **Vol+**, tap **Power**, then release Power
   and Vol+. A write always starts with Download Boot using the loader inside the image, but the path differs:
   - **MASKROM** (hold the board's MASKROM key while powering on): Download Boot is the first command, the most
     reliable path, and needs one re-authorisation.
   - **LOADER** (Vol+ + Power): the page first sends `DEVICE_RESET(subcode=3)` to reboot into MASKROM and runs
     Download Boot there; it never sends `0x0471/0x0472` to the running LOADER (on real hardware that rebooted
     the tablet). Two re-authorisations are needed (MASKROM, then LOADER), 60 s each.
   In MASKROM click no read button before Download Boot — it must be the first command.
2. **Authorise the download folder.** Click *Authorise path* and choose your download folder. Until then
   *Download an image* and *Choose from the download folder* stay disabled; a reload needs another click.
3. **Download an image (optional).** Click *Download an image*, choose FydeOS or openFyde and a release. The
   browser starts its own download; the page keeps no progress and never asks you to come back. Skip this
   tile entirely if you already have the file.
4. **Choose an image.** Click *Choose from the download folder* to list images in the authorised folder, or
   *Choose an image manually* (or drop a file on the page) for an `.img` / official `.zip` anywhere.
5. **Connect the device.** Click *Choose a device* and select the `0x2207` device in the browser prompt.
6. **Verify.** Parsing, PARM CRC, RKAF CRC and whole-image MD5 run by themselves; one line shows the verdict.
7. **Flash.** If the image leaves storage uncovered, say what to do with the tail, then click *Start flash*.
   Progress, speed and ETA sit under the last tile; you can cancel at any point.
8. **Watch the log.** Collapsed by default, opens on errors, exports NDJSON. Keep it when something fails.

Needs Chrome / Edge / Chromium ≥ 89 and a USB-C cable that actually carries data. Linux wants a
[udev rule](docs/99-rockchip-webusb.rules), Windows wants WinUSB, macOS wants nothing.

## Export debug logs (read-only, Loader mode)

With a P7 / P7b debug image the logs live in `/mnt/stateful_partition/thoriumos-debug-logs/` on the device.
When ADB, USB sticks and Wi-Fi all fail, the page can read them out over the **Loader** connection:

1. Power the tablet off and connect it with the flashing USB-C cable.
2. Hold **Vol+** and tap **Power** to enter LOADER.
3. Run `pixi run dev` and open `http://localhost:5174/app/`, then authorise the `0x2207` device.
4. Click **Export debug logs**.
5. The browser saves `thoriumos-logs.zip` — send that file back.

Nothing is written to the eMMC, no image has to be selected first, and nothing is uploaded. Read-only boundary,
failure messages and offline checks: [docs/usage-web.md](docs/usage-web.md) (Chinese).

## Loader read-window diagnostics and the low-LBA dump (read-only)

This loader cannot read the whole eMMC: `READ_LBA` answers **`0xCC` (erase fill) above 32 MiB**, while writes
work everywhere (SIL-515). The stateful logs live at `/mnt/stateful_partition/thoriumos-debug-logs/`, far outside
that window, so a later P7b run failed to read STATE with "device returned the erase fill 0xCC".

P9 adds two read-only entries to the page, next to the P8 export:

- **Run diagnostics** — probes `READ_LBA` at the window edge and inside/outside it, binary-searches the exact
  boundary, tests whether the transfer length matters, reads `READ_CAPABILITY` (DirectLBA / First-4M / ReadLBA),
  and dumps the **device's full GPT** (the factory table differs from the built image: its STATE is 232 GiB, not
  5 GiB). The report downloads as `thoriumos-diag.json`.
- **Read low-LBA dump** — a P9 debug image packs the most useful logs into a small container and writes it raw
  into a **GPT-free run inside the first 32 MiB**; the page scans that window (or reads a given LBA), verifies
  magic + sha256, and downloads `thoriumos-lbdump.tar.gz`.

### What to do (≤6 steps)

1. Power the tablet off and connect it with the flashing USB-C cable.
2. Hold **Vol+** and tap **Power** to enter LOADER.
3. Run `pixi run dev` and open `http://localhost:5174/app/`, then authorise the `0x2207` device.
4. Click **Run diagnostics** and keep `thoriumos-diag.json` — it carries the real read boundary and the board's
   full partition table.
5. On a tablet booted with the **P9 debug image**, click **Read low-LBA dump** (LBA/sector fields empty = scan).
6. The browser saves `thoriumos-lbdump.tar.gz` — send that file back.

> **The first capture may only hold small files.** The preliminary region (LBA 34..63) is 15,360 bytes, so the
> payload cap is 14,848 bytes and the large `logs/chrome/chrome` is dropped by priority; the first dump usually
> carries only `logs/ui/ui.LATEST`, `logs/system/messages`, `logs/system/status.txt` (the drop list is in
> `LBDUMP-INFO.txt` inside the archive). That is expected and does not mean P9 failed: use `thoriumos-diag.json`
> to finalise the placement from the board's real GPT, then take one more capture.

Read-only by construction: the page only issues `READ_LBA` and read-only info commands; it never writes the eMMC,
never touches GitHub Pages (local `pixi run dev` only) and uploads nothing.

The dump placement is **preliminary** until the board's own GPT dump is in: on the P7b image's GPT the only free
run inside 32 MiB is LBA 34..63 (15360 bytes), which is tiny. The P9 collector re-derives the region from the
device's GPT at boot (largest unallocated run inside the window, LBA 0..33 never a candidate) and the image config
(`/etc/thoriumos-lbdump.conf`) accepts an explicit `LBDUMP_LBA`/`LBDUMP_SECTORS` once the real dump confirms the
final location. Details and the offline audit commands: [docs/usage-web.md](docs/usage-web.md) (Chinese).

## Docs

Detailed docs are currently in Chinese: **[docs/README.md](docs/README.md)**.

- First flash, step by step: [docs/quickstart.md](docs/quickstart.md)
- Page walkthrough — the long version of the six steps above: [docs/usage-web.md](docs/usage-web.md)
- Drivers, permissions, offline PWA: [docs/webusb-drivers.md](docs/webusb-drivers.md), [docs/pwa-offline.md](docs/pwa-offline.md)
- Build it yourself: [docs/development.md](docs/development.md)

## License

GPL-2.0, see [LICENSE](LICENSE). No `upgrade_tool` binary and no Rockchip loader blob is distributed here; the
loader is sliced out of the image you provide.
