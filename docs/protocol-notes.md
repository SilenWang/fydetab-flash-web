# rockusb 协议笔记（M0 只读部分）

本文件记录探针所依赖的报文细节，全部来自 Rockchip 的 GPL-2.0
[rkdeveloptool](https://github.com/rockchip-linux/rkdeveloptool)（master `304f073`）源码，不包含对
`upgrade_tool` 二进制的反编译内容。写在这里是为了让 M1/M2 的实现不必重新翻 C++。

## 1. 传输形态

rockusb **不是** control-transfer 协议。每条命令是一个 UFI 风格的 CBW/CSW 往返：

```
host ──bulk OUT──> 31 B CBW
host <─bulk IN ─── data stage（部分命令没有）
host <─bulk IN ─── 13 B CSW
```

`RKU_DeviceRequest`（`RKComm.cpp:811`）是唯一用 control transfer 的入口，且只在 **MASKROM** 下可用，
用途是给 maskrom loader 传数据（`wIndex` = `0x0471` / `0x0472`），属于后续阶段的事情，M0 不涉及。

## 2. CBW（31 字节，little-endian）

对应 `RKComm.h` 的 `CBW` 结构（`#pragma pack(1)`）：

| 偏移 | 长度 | 字段 | 只读命令的取值 |
|---|---|---|---|
| 0 | 4 | `dwCBWSignature` | `0x43425355`（"USBC"） |
| 4 | 4 | `dwCBWTag` | 随机 u32，CSW 必须回同一个值 |
| 8 | 4 | `dwCBWTransferLength` | 数据阶段期望字节数（见下表） |
| 12 | 1 | `ucCBWFlags` | `0x80`（device-to-host） |
| 13 | 1 | `ucCBWLUN` | 0 |
| 14 | 1 | `ucCBWCBLength` | `0x06`（读信息类命令都是 6 字节 CDB） |
| 15 | 1 | `cbwcb.ucOperCode` | opcode |
| 16 | 1 | `cbwcb.ucReserved` | 0 |
| 17 | 4 | `cbwcb.dwAddress` | 0（只读信息命令不用） |
| 21 | 1 | `cbwcb.ucReserved2` | 0 |
| 22 | 2 | `cbwcb.usLength` | 0 |
| 24 | 7 | `cbwcb.ucReserved3` | 0 |

`InitializeCBW()`（`RKComm.cpp:183`）里 `TEST_UNIT_READY` / `READ_FLASH_INFO` / `READ_CHIP_INFO` /
`READ_CAPABILITY` / `READ_STORAGE` 全部走 `DIRECTION_IN` + `ucCBWCBLength = 0x06` 这一支。

## 3. CSW（13 字节）

| 偏移 | 长度 | 字段 |
|---|---|---|
| 0 | 4 | `dwCSWSignature` = `0x53425355`（"USBS"） |
| 4 | 4 | `dwCSWTag`（必须等于 CBW 的 tag） |
| 8 | 4 | `dwCBWDataResidue`（`TEST_UNIT_READY` 用它回传进度：高 16 位当前、低 16 位总量） |
| 12 | 1 | `ucCSWStatus`：0 = passed，1 = failed |

`UFI_CHECK_SIGN(cbw, csw)` 同时校验 signature 与 tag，任何一项不匹配就是 `ERR_CMD_NOTMATCH (-5)`。

## 4. 只读命令表

| rkdeveloptool / upgrade_tool 名字 | opcode | `dwCBWTransferLength` | 数据阶段 | 备注 |
|---|---|---|---|---|
| `RKU_TestDeviceReady`（`TestUnitReady`） | `0x00` | 0 | 无 | 失败返回 `ERR_DEVICE_UNREADY (-6)` |
| `RKU_ReadChipInfo` | `0x1B` | 16 | 16 B | ASCII 型号串，NUL 补齐 |
| `RKU_ReadFlashInfo` | `0x1A` | 11 | ≥11 B | rkdeveloptool 读 512 B 并接受 11..512 |
| `RKU_ReadCapability` | `0xAA` | 8 | 8 B | 能力位 |
| `RKU_ReadStorageList`（rkdeveloptool 的 `RKU_ReadStorage`） | `0x2B` | 4 | 4 B | 32 位存储位图 |

只读名单里还有 `READ_FLASH_ID`(0x01)、`READ_LBA`(0x14)、`READ_SDRAM`(0x17)、`READ_EFUSE`(0x20)、
`READ_NEW_EFUSE`(0x24)，它们同样是读操作，但 M0 不需要，`internal/rockusb` 只把它们登记为允许的操作码，不提供命令定义。

**写/擦/复位操作码**（`internal/rockusb` 刻意不声明，`TestNoWritePath` 会拦住重新引入）：
`WRITE_SECTOR`(0x05)、`WRITE_LBA`(0x15)、`ERASE_NORMAL`(0x06)、`ERASE_FORCE`(0x0B)、
`ERASE_LBA`(0x25)、`ERASE_SYSTEMDISK`(0x16)、`CHANGE_STORAGE`(0x2A)、`DEVICE_RESET`(0xFF)、
`WRITE_SDRAM`(0x18)、`EXECUTE_SDRAM`(0x19)、`WRITE_EFUSE`(0x1F)、`WRITE_NEW_EFUSE`(0x23)、
`SET_RESET_FLAG`(0x1E)。

M3a 起，`WRITE_LBA`/`ERASE_LBA`/`DEVICE_RESET` 的 CBW 布局与重试策略在 `internal/uf` 里实现
（不在只读包里），详见 [`uf-write-path.md`](uf-write-path.md)。

## 5. 数据阶段布局

### Chip info（16 B）

纯 ASCII，例如 `33 35 38 38 00 …` → `"3588"`。

### Flash info（11 B，`STRUCT_FLASHINFO_CMD`，`RKDevice.h:34`）

| 偏移 | 类型 | 字段 | 换算 |
|---|---|---|---|
| 0 | u32 | `uiFlashSize` | 单位是 512 B 扇区；rkdeveloptool 打印 `uiFlashSize/2/1024` MB |
| 4 | u16 | `usBlockSize` | 同样以扇区计；打印 `usBlockSize/2` KB |
| 6 | u8 | `bPageSize` | 扇区计；打印 `bPageSize/2` KB |
| 7 | u8 | `bECCBits` | 直接显示 |
| 8 | u8 | `bAccessTime` | 直接显示 |
| 9 | u8 | `bManufCode` | 索引 `szManufName`：SAMSUNG/TOSHIBA/HYNIX/INFINEON/MICRON/RENESAS/ST/INTEL |
| 10 | u8 | `bFlashCS` | 位图，逐位置 1 表示该片选在线 |

### Capability（8 B）

`main.cpp` 里只解码了明确的那几位：

- `capability[0] & 0x01` Direct LBA
- `capability[0] & 0x02` Vendor Storage
- `capability[0] & 0x04` First 4M Access
- `capability[0] & 0x08` Read LBA
- `capability[1] & 0x01` New IDB

上游还用十进制常量测了 `20` / `40` / `80`（即 `0x14` / `0x28` / `0x50`）并打印 "Read Com Log" /
"Read IDB Config" / "Read Secure Mode"。这看起来是 `0x20/0x40/0x80` 的十进制笔误，所以本仓库只输出 `rawHex`
与上述 5 个可信标志，不复制这三位。M0b 拿到真机字节后可以据此判断真实含义。

### Storage list（4 B）

小端 u32 位图，置位的 bit 表示该存储可用；`RKU_ReadStorage` 取**最低置位**作为当前介质
（`RKComm.cpp:632`）。命名沿用 rkdeveloptool `cs` 帮助：`1 = EMMC`、`2 = SD`、`9 = SPINOR`；
本仓库另外把 `3` 记为 `NAND`，其余报 `UNKNOWN(id)`。

## 6. 设备模式判定

`RKScan.cpp:390` 用 VID + `bcdUSB` 的低位区分模式，但真机（SIL-1383）证明只靠 bit0 不够：

- VID != `0x2207` → 不是 rockusb 设备；
- `bcdUSB & 1 == 1` → **LOADER**；
- `bcdUSB & 1 == 0` 时再看名称字符串：
  - `productName` 或 `serialNumber` 非空 → **LOADER**；
  - 两者都为空 → **MASKROM**。

真实样本（`internal/rockusb/testdata/`）：

| 样本 | VID:PID | bcdUSB | productName / serialNumber | 模式 |
|---|---|---|---|---|
| `maskrom.device.json` | `2207:350b` | `0x0200` | 均为 `null`（裸 BootROM 不给名称字符串） | MASKROM |
| `loader.device.json` | `2207:350b` | `0x0200` | `USB-MSC` / `rockchip`（db 后重新枚举） | LOADER |

WebUSB 只暴露 `usbVersionMajor/Minor/Subminor`，探针与页面把它们拼回 `major<<8 | minor<<4 | subminor`
再套用上面同一条规则。注意这个 bit0 不是真正的 USB 版本，而是 Rockchip 复用给模式的标记，所以页面会同时显示
原始 `bcdUSB`、合成版本号和 `bit0`。规则实现在 `internal/rockusb.ModeFromDescriptor`（`ld`/`db`/写入
路径共用），页面 `web/app/devices.js` 与只读探针 `web/probe/rockusb.js` 各有一份等价实现。

## 7. M0b 需要在真机上确认的问题

1. RK3588 maskrom 的 `bcdUSB` 实际值（预期 `0x0200`，即 MASKROM）。
2. `RKU_ReadFlashInfo` 的数据阶段到底发多少字节：11、还是 >11（rkdeveloptool 按 512 读）。
   本页按 11 读，若设备发更多会得到 `ERR_CMD_NOTMATCH`，这个结果本身就是答案。
3. `RKU_ReadStorageList` 的位图内容（Fydetab Duo 预期 eMMC + 可能 SD）。
4. 两条 bulk endpoint 的 `packetSize` 与接口 `class/subclass/protocol` 是否为 `0xff/0x06/0x05`。
5. 从 loader 回落到 maskrom 时浏览器授权是否会被撤销（预期会，需要 M1 的重连向导）。

## 8. 未采用的路线（供后续对照）

- `rktool-webusb` 用 Emscripten 编了 rkdeveloptool 的 C++，通过 libusb→WebUSB 适配层复用整条 CLI；
  我们的路线是 Go 重写协议核心、JS 只做传输，因此只借鉴了它的 WebUSB 适配层结论：
  `requestDevice()` 必须在用户手势里、`getDevices()` 拿到的是已授权设备、大镜像要用 `File.slice()` 流式读。
- 原生 `upgrade_tool`（闭源，x86-64）只作为行为基准与抓包对照，不作为实现来源，也不打包分发。

## 9. Download Boot（M1 实现，已回源码核对）

真机（SIL-511 / stage 2）结论：**裸 maskrom 不接受 rockusb 的 bulk CBW**。5 条只读命令的 31 字节
CBW 在 bulk OUT 全部被 STALL（`trace.json` 里 5 条 `ERR_DEVICE_WRITE_FAILED`），原版 `upgrade_tool RCI`/`TD`
同样失败（`RKU_Write failed,err=-1`）。只读信息只有先做 Download Boot、设备变成 LOADER 之后才读得到。

### 9.1 传输形态

`RKU_DeviceRequest`（`RKComm.cpp:811-882`）是**唯一**走 control transfer 的入口，且只在 MASKROM 下可用：

- `bmRequestType = 0x40`（vendor，host→device）、`bRequest = 0x0C`、`wValue = 0`；
- `wIndex = 0x0471`（DDR / USB head 段）或 `0x0472`（usbplug 段），其他 index 直接
  `ERR_REQUEST_NOT_SUPPORT`；
- 每包 ≤ **4096 B**，循环把整个 payload 发完；
- payload 末尾追加 **CRC-CCITT** 2 字节：init `0xFFFF`、poly `0x1021`、**高字节在前**；
- 非 maskrom（`m_deviceDesc.emUsbType != RKUSB_MASKROM`）直接 `ERR_DEVICE_NOT_SUPPORT`。

两个上游特殊分支（`dwsize % 4096`）：

| 余数 | 上游行为 | 本仓库 |
|---|---|---|
| `4095` | `dwDataSize++` 补 1 个 0，让 CRC 落进新包 → 包序列 `4096 + 2` | 一致，`PlanVendorRequest` |
| `4094` | CRC 恰好填满 4096，随后再发 **1 字节**控制传输，并要求返回 0 | 一致，`PendingZeroWrite`；返回 1 视为失败（上游 `iRet != 0`） |
| 其他 | 正常切包，最后一包可短 | 一致 |

RK3588 官方 loader 的三段长度（2048 / 51200 / 88064）都对 4096 取余 2048，两条特殊分支在真机上不会触发，但
单测覆盖它们，避免未来段长变化悄悄偏离上游。

### 9.2 RKBOOT 容器（`RKBoot.h` / `boot_merger.h`，packed）

102 字节头部：

| 偏移 | 长度 | 字段 |
|---|---|---|
| 0 | 4 | `uiTag`：`BOOT`(0x544F4F42) 或 `LDR `(0x2052444C) |
| 4 | 2 | `usSize`（头部长度，102） |
| 6 | 4 | `dwVersion` |
| 10 | 4 | `dwMergeVersion` |
| 14 | 7 | `STRUCT_RKTIME`（year u16 + month/day/hour/minute/second） |
| 21 | 4 | `emSupportChip`：RK3588 是 `convertChipType("3588") = 0x33353838` |
| 25 | 1 | 471 段数量 |
| 26 | 4 | 471 段表偏移 |
| 30 | 1 | 471 段表项长度（57） |
| 31 | 1 | 472 段数量 |
| 32 | 4 | 472 段表偏移 |
| 36 | 1 | 472 段表项长度 |
| 37 | 1 | loader 段数量（Download Boot 不用） |
| 38 | 4 | loader 段表偏移 |
| 42 | 1 | loader 段表项长度 |
| 43 | 1 | `signFlag`（`'S'` / `'N'`） |
| 44 | 1 | `rc4Flag` |
| 45 | 57 | reserved |

57 字节段表项：`size`(1) + `type`(4, 1=471 / 2=472) + `name`(20 × UTF-16LE，取低字节) +
`dataOffset`(4) + `dataSize`(4) + `dataDelay`(4，延迟毫秒)。

文件末尾 4 字节是 **CRC-32**，覆盖它之前的所有字节。

### 9.3 一个必须照抄的上游 bug：CRC-32 多项式

`rkdeveloptool` 的 `gTable_Crc32` 注释写着 `crc32 factor 0x04C10DB7` —— 比标准 CRC-32 的 `0x04C11DB7`
少了一个 `1`。`CRC_32` 用这张表、init 0、MSB-first、无最终异或。**用标准 CRC-32 会把每一个真实 loader 都判成
损坏**，所以 `internal/rockusb/crc.go` 原样复现 `0x04C10DB7`，单测同时钉住表的前 5 项并断言它与标准多项式不同。

### 9.4 报文顺序与真机现象

1. 先按文件顺序发所有 471 段，再发所有 472 段（`RKDevice.cpp:510-580`）。
2. 每段结束按 `dataDelay` 休息；全部发完 `sleep(1)` 等设备重新枚举。
3. 首包 = `UsbHead` 2048 B + 2 B CRC = **2050 B**，与 `upgrade_tool` 日志 `Total(2050),Sended(0)` 对得上。
4. 真机上 `upgrade_tool DB` 在 `index(0)` 被 BootROM 拒绝（`Boot_VendorRequest471 failed,err=-1`，4 ms）。
   **`index(0)` 是 loader 文件里的第 0 个数据块**（0x0471 entry 0），不是第 0 条 USB 请求——也就是说数据
   已经发到设备上了，是 BootROM 拒收；同一份 loader 换成本镜像自带的那份就成功，所以它不是 USB/浏览器故障。
   本仓库据此把 `db` 失败分成两类上报（`DBError.Kind` → `Report.DB.Category`）：

   | `DBError.Kind` | category | 含义 | 先查什么 |
   |---|---|---|---|
   | `DB_BOOTROM_REJECTED` | `first-block` | 第 0 个数据块（index 0）的首包被拒 | ① loader 是否镜像自带 ② 是否干净上电周期 ③ 线材 |
   | `DB_TRANSFER_FAILED` | `mid-transfer` | 第 0 块已接受，之后（`Index >= 1` 或同块内后续包）中断 | 线材/供电、loader 截断 |
   | `DB_HOST_INTERFACE` | `host-interface` | 页面 JS 接口调用失败（如 `device.controlOut is not a function`），数据没发到设备 | 页面/桥接实现或浏览器接口，不是 BootROM 拒收；反馈错误原文 |
   | `DB_LOADER_INVALID` | `loader-invalid` | 本地文件不是可用的 RKBOOT | 选的文件/镜像完整性 |
   | `DB_LOADER_CHIP_MISMATCH` | `loader-chip-mismatch` | loader 的 `supportChip` 与镜像 chip 不一致 | 用镜像自带 loader |
   | `DB_NOT_MASKROM` | `not-maskrom` | 设备不在裸 maskrom | 先回 maskrom |

   `DBError` 还带 `Index`（loader 数据块序号）、`FirstBlock`、`BlockName`，日志里能直接对上
   `upgrade_tool` 的 `index(N)`。

### 9.5 官方 `upgrade_tool` v2.1 的 LOADER/MASKROM 起步路径（SIL-1445 反汇编核对）

二进制：`/mnt/openfyde/rk3588-image-maker/Linux_Upgrade_Tool/upgrade_tool`（ELF x86-64，带完整 DWARF 与
`.symtab`，可以直接按函数名核对，不需要猜）。

- **模式判定**：`CRKScan::Search` / `CRKScan::Wait` 计算 `curDeviceType = 1 + (bcdUSB & 1)`：
  bit0=0 ⇒ `RKUSB_MASKROM(1)`，bit0=1 ⇒ `RKUSB_LOADER(2)`。本机 LOADER 报 `0x0200`，所以官方把它当
  **MASKROM**（与 9.4 的旧推断一致）。
- **`uf` 的步骤表**：`CRKUpgrade::CreateUpgradeStep` 依次加入
  `DOWNLOADBOOT(1) → WAITMASKROM(28) → TESTDEVICE(10) → 0x88 → CHECKCHIP(37) → GETFLASHINFO(61) →
  PREPAREIDB(40) → DOWNLOADIDBLOCK(4) → RESETDEVICE(13) → WAITLOADER(25) → TESTDEVICE(10) →
  DOWNLOADIMAGE(7) → RESETDEVICE(13)`。
- **过滤条件**：`CRKUpgrade::Run` 只执行 `(step.uiSupport & emUsbType) == emUsbType` 的步骤；
  `DOWNLOADBOOT`/`WAITMASKROM` 的 `uiSupport=1`，因此对 `RKUSB_LOADER(2)` 会被**整段跳过**。
- **MASKROM 起步的单独路径**：`upgrade_firmware`（main.cpp:1935）对 `emUsbType==1` 先
  `RemoveStep(DOWNLOADBOOT)`、`RemoveStep(WAITMASKROM)`，直接调 `CRKAndroidDevice::DownloadBoot()`，再
  `CRKScan::Wait(..., RKUSB_MASKROM, ...)`。没有前置 `ResetDevice`/`TestDevice`。
- **0x0471/0x0472 的唯一入口**：`CRKUsbComm::RKU_DeviceRequest` 开头就是
  `cmpl $0x1, 0x12(%this)`（`this+0x12` 在构造函数里从 `desc.emUsbType` 拷入）；不是
  `RKUSB_MASKROM` 直接返回 `ERR_DEVICE_NOT_SUPPORT(-10)`，**一个字节都不发**。
- **报文**：`CRKAndroidDevice::DownloadBoot` 按文件顺序先发全部 0x0471 entry、再发全部 0x0472 entry；
  每个 entry 结束 `sleep_ms(dataDelay)`，全部结束 `sleep(1s)`。vendor 控制传输为
  `bmRequestType=0x40, bRequest=0x0C, wValue=0, wIndex=0x0471/0x0472`，每次最多 `0x1000` B，CRC-CCITT
  高字节在前，`wLength` 超时 5000 ms。ENTRYLOADER（type=4）**不上线**，只用于 New IDB 组装。
- **复位子码**（`RKComm.h` 的 `RESET_SUBCODE`）：0=`RST_NONE`、1=`RST_RESETMSC`、2=`RST_POWEROFF`、
  3=`RST_RESETMASKROM`、4=`RST_DISCONNECTRESET`。`RKU_ResetDevice` 允许 `emUsbType` 为 1 或 2（MASKROM 与
  LOADER 都能收到 `DEVICE_RESET`）。

### 9.6 SIL-1445 真机事实与实现结论

- 用户从 **Vol+ LOADER** 起步点「开始刷写」，平板**直接重启、没有重新枚举、也没有出现重新授权向导**。
  旧实现（PR #28）按 9.4 的推断对 LOADER 也发 0x0471/0x0472，正是这一步触发了重启。
- 结论：0x0471/0x0472 是 **BootROM** 的 vendor 请求，只能发给裸 MASKROM；运行中的 LOADER（usbplug）
  不是 BootROM，收到后会复位/重启而不是重枚举。官方工具之所以在 `bcdUSB=0x0200` 上看起来“能刷”，
  是因为它把这类设备归为 MASKROM；本工具能靠名称字符串把它认成 LOADER，就不应该再照抄这条路径。
- 修复（SIL-1445）：LOADER 起步先发 `DEVICE_RESET(subcode=3)` 让设备重启进 MASKROM，等裸 MASKROM 回来
  后再走与官方一致的 Download Boot，最后等 LOADER 写盘；`DownloadBoot` 本身也只接受 MASKROM。
- 可靠性排序：**硬件 MASKROM 起步 > LOADER 起步（页面重置到 MASKROM）**；后者多一次重启与一次授权，
  但不需要用户拆后盖。


## 10. M1 的状态机与命令

| 状态 | 判定 | 可做 |
|---|---|---|
| MASKROM | `bcdUSB bit0 == 0` 且无 product/serial 名称字符串 | `ld`、`desc`、`db` |
| LOADER | `bcdUSB bit0 == 1`，或 `bcdUSB bit0 == 0` 但 product/serial 非空（RK3588 LOADER） | `ld`、`desc`、`cd`/`sd`、`info`（chip/flash/capability/storage） |

`info` 在 MASKROM 下**在打开设备之前**就拒绝（`ERR_DEVICE_NOT_SUPPORT`），因为真机已经证明 5/5 条 CBW 都会被
STALL；拒绝信息直接指向 `db`。`db` 成功后 `awaitingReenumeration = true`，下一条命中设备的命令（或 `ld`）会
重新枚举一次，看到 LOADER 就把这个标记清掉。

### 命令表（`internal/device/shell.go`）

| 命令 | 说明 |
|---|---|
| `ld` | 列出已授权设备，输出 `DevNo=1 Vid=0x2207,Pid=0x350b,Mode=Maskrom` |
| `desc` | 打印描述符（纯本地，无 USB 传输） |
| `cd <n>` | ChangeDevice：按 DevNo 选择设备 |
| `sd <n>` | SwitchDevice：重新绑定当前设备（重新枚举后用） |
| `db` | Download Boot：把本地 loader 写进 maskrom RAM |
| `info [chip\|flash\|cap\|storage]` | 读只读信息（仅 LOADER） |
| `help` / `version` | 帮助与核心版本 |

没有 `uf`、`wl`、`el`、`rd`、`ppt`、`gpt`、`cs`：本阶段不写 flash、不擦除、不复位、不切存储。
`TestNoFlashWriteCommands` 与 wasm 集成测试都盯着这一点。

### 重新枚举后的授权

浏览器授权绑定在 USB device **实例**上：设备重新枚举后旧实例消失，`getDevices()` 不再返回它。M1 的做法是
`connect` 事件触发自动 `ld`；如果列表为空/不含该设备，页面提示再点一次“授权设备”。这段在真机上的复验
（按实例失效、按 VID/PID 策略是否仍有效）**待设备恢复后补做**，代码路径已按“会失效、需要重新授权”实现。

## 11. 为什么必须用镜像自带的 loader（M3b 实测结论）

### 11.1 结论

真机上 `upgrade_tool DB` 两次都停在 `index(0)`。把这个 `index` 读对了，结论就变了：

- `index(0)` 是 **loader 文件里的第 0 个数据块**（`0x0471` 的第 0 个 entry），不是第 0 条 USB 请求；
- 也就是说 loader 的第 0 块**已经发到设备上**，是 BootROM 主动拒收；
- 用户用官方 `upgrade_tool` + **同一根线**刷同一份 v23 镜像成功，所以硬件、线材、浏览器都可以排除；
- 换成镜像自带的 loader 就能过。之前配的是 SDK 里的 `rk3588_spl_loader_v1.06.111.bin`，与 v23 镜像
  **不是同一份构建**，属于真实错配。

### 11.2 RKFW 头里的 loader

`update.img` 的 RKFW 头（`0x00`..`0x66`）在第 25/29 字节给出 loader 的偏移与长度：

| 偏移 | 字段 | 含义 |
|---|---|---|
| 25 | `loader_offset` (u32) | loader blob 在镜像文件里的绝对偏移 |
| 29 | `loader_length` (u32) | loader blob 的字节数 |

`internal/imageplan` 的 `FromImage()` 直接按这两个字段把 blob 切出来，算 sha256，并解析其 LDR/RKBOOT 头。
页面与 `uf --dry-run` 显示的都是这份身份，而不是“用户选的文件”。

两个实测样本（长度 + sha256 + LDR 构建日期就足以区分）：

| 来源 | 长度 | sha256 | LDR 构建日期 |
|---|---|---|---|
| 官方 v23 镜像自带 | 422,336 B | `24c1d188…57c47` | 2024-09-06 |
| SDK `rk3588_spl_loader_v1.06.111.bin` | 412,096 B | `4ca46b6f…e523ba` | 2022-06-28 |

### 11.3 LDR / RKBOOT 头的身份字段

`internal/rockusb` 解析的是 `RKBoot.h` 的 packed 头（102 B，见 §9.2）。与“哪份 loader”有关的三组字段：

| 偏移 | 字段 | 本仓库的呈现 |
|---|---|---|
| 6 / 10 | `dwVersion` / `dwMergeVersion` | `LoaderImage.VersionString()` / `MergeVersionString()` |
| 14..20 | `STRUCT_RKTIME`（年 u16 + 月日时分秒） | `LoaderTime`，zeroed 时报 `unknown`，不报 year 0 |
| 21..24 | `emSupportChip`（RK3588 = `0x33353838`） | `LoaderImage.ChipName()` → `RK3588`，`SupportsChip()` 归一化成 `3588` 比较 |

`LoaderImage.CheckChip(imageChip)` 把 loader 的 `supportChip` 与镜像头的 `ChipName()` 比对（两者都归一化成
四位数字，`RK3588` / `rk3588s` / `3588` 等价）。不一致返回 `LOADER_CHIP_MISMATCH`。

### 11.4 上游的缺口

`CRKDevice::DownloadBoot`（rkdeveloptool `RKDevice.cpp:510`）把 loader 头里的 `SupportDevice` 直接赋给
`dev.emDeviceType`，**没有任何 loader 与芯片/镜像的匹配校验**。所以：

1. 错配的 loader 会被完整发送（几十个 EP0 包）；
2. BootROM 在第 0 个数据块拒收，日志表现为 `index(0)` + `err=-1`；
3. 表面现象与“线材不良 / 浏览器问题 / 设备不干净”完全一样。

`internal/uf` 补上了这一步：`checkLoaderPlan()` 在**打开设备之前**解析 loader 并比对镜像 chip，不一致就返回
`ERR_LOADER_MISMATCH`（category `loader-chip-mismatch`），一个字节都不发；`Report.Loader` 记录
source / name / offset / length / sha256 / version / buildTime / chip / chipCheck，事后可以对照是不是发错了文件。

### 11.5 页面的硬规则：上电后第一条命令必须是 db

真机上就是“先读了一下设备信息”把上电周期弄脏的：裸 maskrom 会把任何 31 字节 CBW STALL（§9.1），而这一轮
上电之后 BootROM 就不再接受 Download Boot。所以：

- maskrom 下、`db` 成功之前，页面禁用所有会发 CBW 的按钮（`info` 等），并在自检清单里写明原因；
- 写入流程的第一步就是 `db`；
- 判断依据是 `bcdUSB bit0` + 名称字符串（§6）以及本次上电后是否已经成功 `db`（设备重新枚举成 LOADER 即视为成功）。

规则实现在 `web/app/preflight.js`（`readOnlyGate` / `evaluatePreflight`），单测在
`web/app/test/preflight.test.mjs`；`internal/device` 的 shell 也会在 maskrom 下、打开设备前拒绝 `info`。
