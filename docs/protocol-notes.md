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

### 9.5 官方 `upgrade_tool` 如何认出可刷设备（SIL-1469 反汇编核对）

二进制：`/mnt/openfyde/rk3588-image-maker/Linux_Upgrade_Tool/upgrade_tool`（v2.1，带完整 `.symtab` 与 DWARF）。

- **`CRKScan::SetVidPid` / `AddRockusbVidPid` 建了两张表**（`this+0xa0` 与 `this+0xb8`，每项 8 字节：
  `uint16 vid + uint16 pid + uint32 type`）。`0xa0` 表含 Rockchip 历代 VID/PID：
  `071b:3201/3228/3226`、`2207:261a/281a/273a/290a/282b/262c/292a/300a/300b/310b/320a`；
  `0xb8` 表含 `071b:3203/3205`、`0bb4:2910`、`2207:0000/1000/1600`，再加上 `config.ini` 的 `msc_id`
  （默认空）。**两张表都没有 `2207:0006`。**
- **`CRKScan::IsRockusbDevice`**（`0x43a7b0`）先查 `0xa0` 表；查不到时走兜底：必须 `VID == 0x2207` 且
  **PID 高字节非 0**（`ANDL $0xff, CH; JE reject`，即 `PID >> 8 != 0`）。`0x0006` 的 PID 高字节是 0，
  兜底也拒绝。`config.ini` 的 `rockusb_id=` 为空，`AddRockusbVidPid(0,0,0,0)` 会直接返回，不会补录
  `0006`。因此**官方 `upgrade_tool ld` 根本不会列出 `2207:0006`**，更不会向它发任何 rockusb 命令。
- **`2207:0006` 是本机镜像里 ADB gadget 的固定 PID**：镜像内 `fydeos-adbd/files/script/pre_start_adbd.sh`
  写死 `PID=0x0006`，创建 `usb_gadget/rockchip` 时设置 `idVendor=0x2207`、`idProduct=0x0006`、
  `bcdUSB=0x0200`、manufacturer `rockchip`、product `rk3xxx`、serial=CPU serial。平板正常启动到系统后，
  adbd 一启动就枚举成 `2207:0006`——它既不是 BootROM MASKROM，也不是 usbplug LOADER。
  （旧版 `rkflashtool` 时代 `2207:0006` 曾被旧 SoC 当 loader PID，那是历史特例，不适用于 RK3588。）

### 9.6 官方 `uf` 从本机 LOADER 起步的真实路径（SIL-1469）

- `CRKScan::Wait`（`0x43b040`）按 `emUsbType = 1 + (bcdUSB & 1)` 分类，判据依次是：
  1. 设备 `location`（`STRUCT_RKDEVICE_DESC+0x6`，由 bus/port 计算）与调用方传入的 location 相同；
  2. 若传入的 `vid/pid` 非 0 才按 VID/PID 过滤（`uf` 两处调用传 `0,0`，不过滤 VID/PID）；
  3. `IsRockusbDevice` 认出是 Rockchip 可刷设备（上节规则，`2207:0006` 被拒）；
  4. 计算出的 `emUsbType == 请求值`。`uf` 等的是 **`RKUSB_MASKROM(1)`**，即 `bcdUSB bit0 == 0`。
- `upgrade_firmware`（`0x415ab0`）在 `CMPL 0xa(desc), $0x1`（`emUsbType == RKUSB_MASKROM`）时走单独分支：
  `RemoveStep(DOWNLOADBOOT)`、`RemoveStep(WAITMASKROM)`，直接虚调用 `CRKAndroidDevice::DownloadBoot()`
  （对象虚表首槽 `CALL 0(AX)`，符号 `_ZN16CRKAndroidDevice12DownloadBootEv`），然后 `CRKScan::Wait(..., RKUSB_MASKROM, 0, 0)`，随后才进入
  `TESTDEVICE → CHECKCHIP → GETFLASHINFO → PREPAREIDB → DOWNLOADIDBLOCK → RESETDEVICE → WAITLOADER →
  TESTDEVICE → DOWNLOADIMAGE → RESETDEVICE` 的步骤表。**全程没有 `DEVICE_RESET(subcode=3)`，也没有
  任何“先重启到 MASKROM”的前置步骤。**
- 本机 `Vol+` 进入的 LOADER 报 `2207:350b`、`bcdUSB=0x0200`，官方按上述规则把它算作 `RKUSB_MASKROM(1)`，
  所以官方会先对它发 0x0471/0x0472，DB 完成后 `Wait` 等到的设备只要 `bcdUSB bit0=0` 且能通过
  `IsRockusbDevice` 即可——正是重新枚举出来的 `2207:350b`（`USB-MSC`/`rockchip`，`bcdUSB=0x0200`）。
- **DB 报文与我们的实现一致**：`CRKAndroidDevice::DownloadBoot` 先遍历 count471 的 0x0471 entry、再遍历
  count472 的 0x0472 entry，每段后按 `dataDelay` sleep，最后 `sleep(1)`；`CRKUsbComm::RKU_DeviceRequest`
  开头 gate `emUsbType == 1`，只接受 `0x0471/0x0472`，`bmRequestType=0x40`、`bRequest=0x0C`、
  `wValue=0`、`wIndex=request`、单次最多 `0x1000` B、超时 5000 ms，CRC-CCITT 高字节在前，并带
  `len % 4096 ∈ {0xffe,0xfff}` 两个边界补包规则。`internal/rockusb/downloadboot.go` 的
  `PlanVendorRequest`/`Session.DownloadBoot` 与之一致。

### 9.7 `DEVICE_RESET(subcode=3)` 为什么是错路（PR #32 回退依据）

- `RKComm.h` 的 `RESET_SUBCODE` 里 3 叫 `RST_RESETMASKROM`，且 `RKU_ResetDevice` 允许 MASKROM/LOADER
  两种 `emUsbType` 收到它——这只能证明**命令能发出去**，不能证明运行中的 usbplug 会按子码跳进 BootROM。
- 2027-01-01 15:42:34 真机日志（SIL-1469）：LOADER 起步发 `DEVICE_RESET(subcode=3)` 后 CBW/CSW 都成功，
  设备断开；6 秒后回来的是 `DevNo=1 Vid=0x2207,Pid=0x0006,Mode=Loader`，随后平板正常启动。
  结合 §9.5：这个 `0006` 是系统启动后 adbd 的 ADB 接口，页面此前把它按名称字符串标成 `Loader` 并在等
  `Maskrom`，所以永远等不到。`DEVICE_RESET(3)` 在这块板的 usbplug 上只是一次普通复位/重启，不是
  reset-to-BootROM。
- 官方 `uf` 流程里没有这条命令。SIL-1469 已把 PR #32 的 `resetToMaskrom`/`maskrom-wait`/两次再授权文案
  整段回退，恢复为官方路径：**不论 MASKROM 还是 LOADER 起步，都用镜像自带 loader 先做 Download Boot，
  设备重新枚举后（`2207:350b`，`bcdUSB=0x0200`）重新授权一次，再写入。**
- 回退后额外收紧了模式判定：`2207:0006` 归为 **ADB**，不再是 LOADER，也不会被 `db`/`uf` 选中；页面直接
  提示这是系统已启动的 ADB、请关机重进 LOADER/MASKROM。

### 9.8 为什么之前的程序反复不能用

| 版本 | 行为 | 结果与原因 |
|---|---|---|
| 早期（SIL-1389 前） | 认出 LOADER 后**跳过 DB**，用设备上残留的 loader 直接写 | 写 ~20–25% 掉线并回落 MASKROM。官方对本机 `bcdUSB=0x0200` 的 LOADER **总是先 DB** 换成镜像自带 loader；跳过 DB 等于用不匹配/较旧的 usbplug 写整盘。 |
| PR #28/#31 | LOADER 起步也先 DB，再等 LOADER 重新枚举并重新授权（=官方路径） | 方向正确；但设备列表把系统启动后的 `2207:0006` 也标成 `Loader`，且真机测试没回传 NDJSON，无法确认用户当时是否在 60 s 窗口内完成了重新授权。 |
| PR #32 | 自创 `DEVICE_RESET(subcode=3)` 想“先重启到 MASKROM” | 官方没有这一步；真机只是普通重启并正常启动，之后出现 `2207:0006`（ADB），页面永远等不到它以为的 MASKROM。已回退。 |

结论的修正（SIL-1471 / P13）：官方只按 `bcdUSB bit0` 分类（`emUsbType = 1 + (bcdUSB & 1)`）：
bit0=1（`RKUSB_LOADER(2)`）官方**跳过** Download Boot 直接写；bit0=0（`RKUSB_MASKROM(1)`）才先做 DB。
名称字符串只用于页面的模式标签，不再参与是否 DB 的分支。**不再自创 reset 子码。**

2027-01-01 16:48 的用户 NDJSON（`fydetab-flash-2027-01-01T16-48-36-615Z.ndjson`）又给出一个反例：Vol+ 进的
LOADER（`2207:350b`，serial `87a72dac1d78fc10`，不是 db 后的 `USB-MSC`/`rockchip`）在 `0x0471` 首包直接
STALL（0 字节），报 `DB_BOOTROM_REJECTED (ERR_REQUEST_FAIL)`。该设备的 descriptor（bcdUSB/productName/
serialNumber）尚未取到，因此：
- 若它的 `bcdUSB bit0=1` → 官方本来就会跳过 DB，代码直接走 bit0=1 分支即可；
- 若它的 `bcdUSB bit0=0` → 官方按 bit0 应先 DB，但真机 STALL 与官方规则矛盾。**官方 `upgrade_tool` 输出不是
  必需证据**（用户是 macOS arm64，无法运行官方 Linux x86-64 ELF，也不要求移植官方二进制）：验证方案按
  「拿不到官方输出」设计——以本页复刻协议的 NDJSON descriptor、mock/replay 分支与真机 NDJSON 结果为准，
  把矛盾记录为「待确认」项（官方前序步骤 / Wait 条件 / PID 差异）；
- 当前实现为不拆机、只走 LOADER：bit0=0 的 LOADER 先按官方尝试 DB，若在 0x0471 首包 STALL 且 0 字节发出，
  则记录矛盾并**回退为用当前 usbplug 直接写**（`BootStrategy=loader-direct-after-db-rejected`）；
  descriptor 缺失时记录并按直接写处理（`loader-direct-descriptor-unknown`）。

### 9.9 P13 / SIL-1471：官方 emUsbType 两分支与 Sil-1389 对照

| bcdUSB bit0 | 官方 emUsbType | 官方行为 | 本工具代码行为 |
|---|---|---|---|
| 1 | 2（LOADER） | 跳过 Download Boot，直接用当前 usbplug 写 | `DecideBoot` → `official-loader-direct-write`，不开 control transfer、不等重新枚举 |
| 0 | 1（MASKROM） | 先 Download Boot（0x0471/0x0472）再等重新枚举 | `DecideBoot` → `official-maskrom-download-boot` / `official-loader-download-boot`；若运行中的 LOADER 对首包 STALL 且 0 字节，回退直接写并记录 `loader-direct-after-db-rejected` |
| 缺失 | 未知 | 无法判定 | 记录描述符缺失，按 LOADER 直接写（`loader-direct-descriptor-unknown`），并要求下一轮导出 NDJSON |

Descriptor 采集不依赖官方工具：页面设备卡片显示 `mode · serial · bcdUSB`，连接时日志面板打印完整
`设备描述符 … bcdUSB / productName / serialNumber / 官方 emUsbType`，NDJSON header 的 `devices[]` /
`selectedDevice` / `device` 与 `thoriumos-diag.json` 的 `device` 都带同样字段。

SIL-1389「LOADER 直接写 ~20–25% 掉线」发生时还没有 PR #28（`4aef860`）的两项 P1 修正：
1. `TYPE: GPT` 镜像不再写 8 份 parameter 副本（只写主/备 GPT，`internal/uf/gpt.go` 的 `pp.GPT` 分支），
   避免副本覆盖 uboot 分区头；
2. `TestDeviceReady` 的 CSW residue 协商官方块大小（`16 KiB << (residue>>24)`，不低于 128 扇区），
   见 `internal/uf/runner.go` 的 `negotiatedTransferSectors`。
当前 mock/replay 覆盖了「LOADER bit0=0 直接写 + 两项 P1 修正同时生效」的组合（`TestDirectLoaderWriteCarriesBothPR28P1Fixes`），
但真机是否因此不再掉线仍需下一轮刷写日志确认。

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
