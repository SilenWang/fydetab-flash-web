# P16：低 LBA 转储覆盖 LBA 64（BootROM IDB）的修复与设备恢复

对应 issue：SIL-1749（父任务 SIL-1343）。

## 1. 根因（代码 + 镜像字节 + 真机日志）

- 真机 `thoriumos-diag.json`（2027-01-01，P9 调试镜像）里设备 GPT 在 32 MiB 窗口内的最大空闲区是
  **LBA 34..16383（16,350 扇区 = 8,371,200 B）**：设备分区表由 parameter 生成，uboot 从 LBA 16384
  （`0x4000`）开始，所以 34..16383 在 GPT 里“未分配”。
- 但 **New IDB（magic `RKNS`）在 LBA 64（`RK_IDB_SECTOR`）**，它不在 GPT 里，BootROM 上电时读它。
- P9/P15 的 `cmd/lbdumpd` 用 `lbdump.SelectRegion` 选“GPT 最大空闲区”，把 dump 从 **LBA 34** 开始写：
  512 B 容器头 + gzip tar payload（P9 约 2 MB）。payload 从 LBA 35 开始，**覆盖了 LBA 64**。
  - 第一次 P9 dump 后，diag 的 `uboot-0x40`（LBA 64）读出 `af52bc92...`（payload 数据），已不是 `RKNS`。
  - 用户刷 P15 镜像时报 `ERR_DEVICE_NOT_SUPPORT（-10） / LBA 64 有非 IDB 字节（magic b709b81d）`，
    就是 `internal/uf/runner.go:1172` 的 `IDBTypeUnknown && !RewriteIDB` 分支。
- 与 PR #35（P14 自动重连/续写）无关：失败点在 IDB 检查、早于任何 `WRITE_LBA`，且 P9 dump 覆盖 IDB（1 月 1 日 17:37）早于 #35 合并（18:03）。**PR #35 保留、不回退**（用户 2027-01-02 07:2x 更新；leader 判定）；回退 PR #36 已关闭、不合并，本次只处理镜像问题与 PR #37。

## 2. 保留区（为什么是 LBA 64..639）

| 证据 | 数值 |
|---|---|
| `uf --dry-run --json` 对 P15 debug `update.img` 的 IDB 计划 | `idbBytes = 270336`（264 KiB = 528 扇区） |
| P5/P7/P9/P15 各 `chromiumos_image.bin` 的 LBA 64 起 528 扇区块 | 全部相同，sha256 `f6e27997c482e5e4831869fe86f40fae0263c1c80d06b78324e835c9ee9b39f2` |
| 同一块的原始非零范围 | LBA 64..531（之后到 591 为 0） |
| 前 32 MiB 内镜像的非零范围（除 MBR/GPT 0..4） | 只有 64..531（IDB）；532..16383 为 0；uboot 在 16384 |
| parameter 副本 | TYPE: GPT 镜像不写 parameter 副本（`gpt` 阶段只写 primary/backup GPT） |

因此保留 **LBA 64..639**（`BootloaderReservedSectors = 576`，288 KiB）：覆盖 528 扇区 IDB 主体 + 48 扇区余量。
真实设备上的落点变为 **LBA 640..16383**（15,744 扇区 = 8,060,928 B，约 7.69 MiB）；P7b 镜像形状（34..63）
不受影响。

### 预算核对（P15 审计的非阻塞项）

- P15 审计注意 `logs/chrome/user_log|user_snap` 排在 rank 10、`crash/` 是 rank 8，新容量比原来少
  310,272 B（3.7%）。
- 最坏估计：hook 的 daemon-store crash `.dmp` 上限 4 MiB；P9 实测日志集 2.0 MB；P15 额外 8 份
  `user_snap`（chrome 日志大小取决于浏览器）。`crash/`（rank 8）先于 `user_snap`（rank 10）入选，
  装不下时先丢快照/live-log。`TestP15BudgetFitsAboveIDB` 用 4 MiB crash dump + ~1.8 MB P9 日志集 +
  8×256 KiB 快照跑 `BuildPayload`，断言 payload 不超 8,060,928 B 且 4 个 crash dump 全部保留、
  被丢的只有 rank ≥ 8（实际先丢 rank 10）。
- 配置文件 `LBDUMP_MAX_BYTES=8388608` 仍大于 8,060,928，实际容量由区间决定。

## 3. 代码改动（`fydetab-flash-web`）

- `internal/lbdump/region.go`：新增 `BootloaderReservedFirstLBA=64` / `BootloaderReservedSectors=576`、
  `OverlapsBootloader`；`SelectRegion` 把每个 GPT 空闲区按保留区切分后取最大可用段（保留 640 以上空间，
  不因让位给 IDB 把整段丢掉）；Note 写明已避开 IDB。
- `internal/lbdump/write.go`：`Write` 拒绝任何与 64..639 重叠的写入（防御性兜底）。
- `cmd/lbdumpd/main.go`：显式 `-lba`/`LBDUMP_LBA` 与保留区重叠时返回 `unsafe-region` 并拒绝写入；
  默认 build tag 改为 `p16-debug`。
- `cmd/diag/main.go`：诊断报告新增 `bootloaderReserved` 字段；`suggestedRegion` 自动变成 640..16383。
- 恢复方案A（`internal/uf` + `cmd/wasm` + 页面）：
  - `uf.IDBRaw` / `uf.IDBOnly` / `uf.IDBRepairPlan`：只写 LBA 64 的原始 RKNS 块并读回校验，不写 GPT/分区、
    不复位、不做 Download Boot、不用字节模型重建；
  - `ufRepairIDB` wasm 导出 + worker `uf-repair-idb`；
  - 页面「恢复设备 IDB」按钮 + `web/app/idb-rkns-lba64.bin`（528 扇区，sha256 与镜像一致；core 先核对
    `uf.IDBRecoverySHA256` 再发送任何 `WRITE_LBA`）；
  - 恢复前会读设备 LBA 64 并把原字节前 32 字节记入报告（`run.idb.existingMagic` 等）。

## 4. 离线门禁与复跑命令

```bash
# 全量
pixi run build
pixi run test
pixi run p9-selftest
```

- `p9-selftest` 第 10/11 节（新增）：合成真机形状 GPT（`uboot:16384:8192,resource:24580:32768,...`，
  即 34..16383 全空），预置 LBA 64..639 的假 RKNS 块，断言：
  - 采集器选 `region.lba=640`、`region.sectors=15744`、`source=gpt-free-run`；
  - 写完后 LBA 64..639 的 sha256 与写前完全一致（IDB 未被触碰）；
  - 读回 dump 位于 LBA 640；
  - 显式 `-lba 34 -sectors 16350` 被拒（`status.kind=unsafe-region`），IDB 仍不变。
- `internal/lbdump/region_test.go`：避开 IDB（单元）、P7b 形状、仅保留区内空闲被拒、切分、`Write` 越界拒绝、
  显式区间校验、P15 预算。
- `internal/uf/idb_repair_test.go`：方案A 只写 LBA 64、拒绝非 RKNS、保留有效旧 IDB、MASKROM 拒绝。
- `web/app/test/uf.test.mjs`：wasm 层 mock 设备跑 `ufRepairIDB`（用真实 `idb-rkns-lba64.bin`）、
  错哈希拒绝、无 bridge 拒绝。

## 5. 设备恢复步骤（不拆机、无 MASKROM）

1. 平板关机 → 按住 **Vol+** 点一下 **电源** 进 LOADER（`0x2207:0x350b`，页面显示 mode=Loader）。
2. `pixi run dev` → 打开本地 `http://localhost:5174/app/`（**禁止 GitHub Pages**），授权 `0x2207` 设备。
3. 页面底部「恢复 BootROM IDB（LBA 64）」→ 点 **恢复设备 IDB** → 确认。
   - 页面只发 `READ_LBA 64` 读原字节、`WRITE_LBA` 写 LBA 64..591（528 扇区）、`READ_LBA` 读回比对；
   - 期望日志：`方案A（SIL-1749）：写回镜像 LBA 64 的原始 RKNS IDB，270336 字节...`、
     `270336 字节 IDB 写入 LBA 64（image-lba64-rkns，原 IDB unknown 已备份），读回一致`。
4. 恢复成功后，再选 P16 调试 `update.img` 正常刷写。

> 边界：`idb-rkns-lba64.bin` 与 P5..P15 镜像 LBA 64 的块逐字节一致（同一构建链），但方案A 的写入与
> LOADER 复测仍属离线/构建验证；是否恢复 BootROM 启动需用户真机确认。恢复只写 LBA 64..591，不会碰
> 分区/GPT/uboot 分区（LBA 16384 起）。
