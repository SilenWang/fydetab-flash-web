# P14：LOADER 直接写在 ~519 MiB 瞬断一次（SIL-1473）

## 结论（基于用户 NDJSON + 官方 `upgrade_tool` 反汇编）

- **断因证据支持设备侧瞬时掉线/USB 复位，而不是主机变慢或 CSW 失败**：失败前所有保留的
  `RKU_WriteLBA/csw` 都是 `ok`（216/216），没有 STALL、没有 CSW failed；失败的是一次
  `transferOut` 数据阶段（`A transfer error has occurred`，63.7 ms），随后设备从总线消失。
- **采样间隔变长是采样假象，不是真实降速**：trace 采样器每保留 16 个交换就把步长翻倍
  （`TraceSampler`：head 32、growEvery 16），两次写入的每 1 MiB 数据阶段耗时中位数都约
  30–32 ms、总吞吐都约 31.7 MB/s，失败前最后 10 个 1 MiB 块仍是 26.9–31.9 ms。
- **不降级 1 MiB chunk**：官方 `upgrade_tool` 对 `TestDeviceReady` 的 CSW residue `0x06000000`
  同样算出 1 MiB（2048 扇区）；历史 SIL-1389 在 128 / 1024 扇区设置下同样在 ~20–25% 掉线，
  说明块大小不是充分触发条件。保留官方口径。
- **Pr #28 的 parameter 副本修复没有被改坏**：`TYPE: GPT` 路径仍不写 8 份 parameter 副本；
  本次日志明确打印了这一点，`uboot` 写入（LBA `0x4000`，在 32 MiB 读窗口内）也读回校验通过；
  掉线后设备以**同一 LOADER 描述符**（`0x2207:0x350b · bcdUSB 0x0201 · serial 87a72dac1d78fc10`）
  在约 71 ms 后重新出现，而不是落 MASKROM。
- **与 SIL-1389 的关系**：症状同类（LOADER 直接写过程中设备侧 USB 掉线），但无法证明同一根因；
  SIL-1389 的「掉完落 MASKROM」已由 PR #28 修复解释，本次「回同一 LOADER」是修复生效的直接证据。
  本次断在整镜像 6.5%、只掉一次且第二次完整刷完，与 SIL-1389 ~20–25% 必现的特征不同；设备端
  usbplug 日志拿不到，具体复位触发只能标「待设备侧证据」。

## 1. NDJSON 量化（`fydetab-flash-2027-01-01T17-34-11-118Z.ndjson`）

设备描述符：`0x2207:0x350b · Loader · bcdUSB 0x0201 · productName "USB download gadget" ·
serial 87a72dac1d78fc10` → 官方 `emUsbType = 2`（LOADER）→ `official-loader-direct-write`。
`TestDeviceReady` CSW residue `0x06000000` → `16 KiB << 6 = 1 MiB = 2048 扇区`。

### 1.1 吞吐与采样

| 区间 | 样本数 | 首/末样本 LBA | 时间跨度 | 按 LBA 差算吞吐 | 数据阶段耗时 |
|---|---:|---|---:|---:|---|
| 第一次写 STATE（失败前，17:29:04.828–17:29:21.577） | 75 | `0xb02040` → `0xbff040`（506 MiB） | 16.749 s | **31.68 MB/s** | 26.7–38.4 ms，中位 29.6 ms |
| 重刷整项 STATE（17:29:32.591–17:32:21.984） | 126 | `0xb02040` → `0x14ef040` | 168.142 s | **31.69 MB/s** | 26.95–40.75 ms，中位 31.9 ms |

第一次 trace 保留 82 / 528 个交换。最后保留样本的 `seq` 差为
`{3:24, 6:1, 12:16, 24:16, 48:16, 96:1}`：步长按 3→6→12→24→48→96（每次翻倍）增长，
这是 `internal/uf/trace.go` 的 `TraceSampler`（`DefaultTraceHeadExchanges=32`、
`DefaultTraceGrowEvery=16`）故意做的几何抽样。96 个 seq ≈ 32 个 1 MiB 交换，在 31.7 MB/s 下
正好约 1.0 s，对应日志末尾看到的 0.5–1 s 样本间隔；但每个交换自己的数据阶段仍只有 ~30 ms，
所以**没有真实降速**。重刷阶段后段样本间隔到 4–8.5 s，同样是步长继续翻倍的结果（该段
`seq` 差 384/768 等，每秒交换数仍约 90 seq/s ≈ 30 个 1 MiB 块/s）。

### 1.2 失败点

- 最后一次成功保留样本：17:29:21.577，LBA `0xbff040`。
- 失败数据阶段：17:29:21.949，持续 63.7 ms（约 2 倍正常块传输时间），报
  `Failed to execute 'transferOut' on 'USBDevice': A transfer error has occurred.`
- 内建 attempt 2：CBW 成功、数据阶段 24.1 ms 后报 `The device was disconnected.`。
- 失败交换起点：`RKU_WriteLBA lba=0xc05840 sectors=2048`。距最后保留样本 13 个 1 MiB 块
  （`seq 1540 → 1578` 差 38 ≈ 13 个交换），距 STATE 起始 `0xb02040` 为
  `0x103800` 扇区 = **1,062,912 扇区 ≈ 519.0 MiB**（整镜像 7.77 GiB 的 6.5%）。
- 掉线重建：17:29:22.008 `设备已断开` → 17:29:22.020 同一描述符重新出现（约 71 ms）→
  17:29:23.653 core `DevNo=1 Vid=0x2207,Pid=0x350b,Mode=Loader`（约 1.6 s），无需重新授权。
- 第二次重刷：17:29:32.44 从 STATE 整项重写，17:33:56.54 完成（写入 7.77 GiB，264.0 s），
  reset 后 17:34:03.89 出现 `2207:0006` 系统 ADB。

## 2. 官方 `upgrade_tool` v2.1 反汇编核对

二进制：`/mnt/openfyde/rk3588-image-maker/Linux_Upgrade_Tool/upgrade_tool`（带 `.symtab`）。

- **1 MiB 是官方口径**：
  - `CRKUsbComm::RKU_TestDeviceReady`（`0x439b10`）：从 CSW `dwResidue`（`0x1b(%rsp)`）取
    `residue>>16` 再按 16-bit 字节序翻转，作为第二个输出参数返回（`0x439c0a–0x439c2c`）。
    `0x06000000 >> 16 = 0x0600`，翻转后为 `0x0006`。
  - `CRKAndroidDevice::DownloadImage`（`0x434c44–0x434ce9`）：先设 `m_uiLBATimes = 1`，
    调 `RKU_TestDeviceReady(..., &out1, &out2)`；若 `out2 != 0` 则 `m_uiLBATimes <<= out2`，
    即 `1 << 6 = 64`。
  - `CRKAndroidDevice::RKA_File_Download`（`0x42f5be` 读 `device+0xac0`，`0x42f8bf` `shl $14`，
    `0x42f926` `shr $9`）：块字节数 = `m_uiLBATimes << 14`，扇区数 = 字节数 `>> 9`。
    `64 << 14 = 1,048,576 B` → `>> 9 = 2048 扇区`。与本工具完全一致。
- **官方失败后不降级 chunk、不重发 TEST_UNIT_READY**：`RKA_File_Download` 在
  `0x42f9e0` 调 `RKU_WriteLBA`，失败（`0x42f9f3` 非 0）直接跳到 `0x42f760` 记日志并返回 false；
  循环内没有重试、没有降低 `m_uiLBATimes`、也没有回退调用 `RKU_TestDeviceReady`。
  `DownloadImage` 收到 item 失败（`0x434ddf`）同样直接返回失败。
- 官方只在 `CRKDevice::TestDevice`（`0x424f98–0x424ff0`）对 `TestDeviceReady` 做最多 3 次、
  每次 `sleep_s(1)` 的重试；这不是写失败后的降级/重签流程，也不改变 chunk。
- 因此没有「1 MiB 是触发条件」的证据；保持官方 1 MiB，不做凭感觉的降级。

## 3. PR #28 parameter 副本修复复核

- 修复提交 `4aef860` 已随 PR #28 merge `bab7f77` 进入当前基线 `b50529a`。
- 当前代码 `internal/uf/gpt.go` 的 `writeParameter`：`if pp.GPT || pp.Copies == 0` 时返回
  `ParameterReport{Copies:0, Written:0, Bytes:0}` 并打印「parameter：TYPE: GPT 镜像只写主/备 GPT，不写 parameter 副本」。
- 本次 NDJSON 17:29:04.794 同样打印了这句；随后 `gpt` 阶段只写主/备 GPT，`parameter` 未写副本。
- 17:33:54.256 写 `uboot`（LBA `0x4000`，8 MiB，在 32 MiB 读窗口内），17:33:54.398
  「读回校验 ok（首/尾 4096 B）」，说明 uboot 头/内容在写后仍一致；设备掉线后回到同一 LOADER
  而不是 MASKROM，也与 uboot/parameter 未被破坏一致。

## 4. 自动重连 / 续刷（本轮实现）

- 触发：仅 `WRITE_LBA` 在既有 transfer 重试后仍报 USB 掉线（`device disconnected` /
  `transfer error` / `babble`）；STALL、CSW failed、超时等仍按原逻辑直接失败，不吞错。
- 匹配：掉线前的 `Link` 必须与重新 `Open` 回来的设备满足同一 `LOADER` 模式 +
  相同 `VID/PID/bcdUSB/serial`。窗口 `DefaultWriteReconnectTimeout = 5 s`，轮询 100 ms，
  每次运行最多自动重连 3 次。
- 续写点：重连成功后只重发**失败的那一个 `WRITE_LBA` 交换，从它的起始 LBA 开始**；此前交换都由
  `RKU_WriteLBA` 的 CSW 成功确认，绝不重写。报告 `Report.WriteRecovery` 记录失败 LBA、已确认字节数、
  等待时间与结果。
- 失败提示：
  - 窗口内设备回来但不是同一描述符/模式（如 MASKROM、ADB、不同 serial/BCDUSB）→ 立即停止，
    `category = write-device-changed`，提示已避免误刷并给出重新进 LOADER 的步骤；
  - 窗口内没等到同一 LOADER（或反复掉线达到上限）→ `category = write-device-lost`，明确是
    「设备瞬断，不是镜像校验/写入逻辑错误」，已确认块保持有效；
  - 其他错误保持原 category/提示，不伪装成瞬断。
- 页面：写失败步骤按 `write-device-lost` / `write-device-changed` 切换为对应文案；日志与 NDJSON
  仍可导出完整恢复事件。

## 5. 证据边界

- 没有屏/串口/eMMC 上的设备端 usbplug 日志，无法证明设备内部为何复位（供电、线材、固件看门狗
  或 USB 控制器复位无法区分）；主机侧证据只到「传输错误 → 设备摘除 → 71 ms 后同描述符回来」。
- 自动重连路径由 Go 模拟器与 `uf-trace/1` 回放覆盖；尚未在真机上再次触发断线验证（待下一次刷写
  真机确认）。
