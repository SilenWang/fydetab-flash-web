# 页面使用：真实设备

开发版页面：`pixi install` 后运行 `pixi run dev`，打开 `http://localhost:5174/app/`
（M0 只读探针在 `/probe/`；本地开发停用 Service Worker，刷新即最新代码）。安装版 PWA 的完整上手流程见 [quickstart.md](quickstart.md)；
页面结构与校验策略见 [m4b-ui.md](m4b-ui.md)。

## 一次完整的刷写

页面顶部先是一行「下载目录」授权，然后是一条竖线：下载镜像、从下载目录选择、手动选择镜像、选择设备、
开始刷写，下面是默认收起的日志。**未授权路径时，下载镜像与从下载目录选择是灰色禁用态**；手动选择镜像
和拖入文件不受影响。**下载镜像（第一块）是可选的**，它右边带一个「可选」标签：已经有镜像的人可以直接
从下面的镜像块开始。

![空状态：下载镜像 / 选择本地镜像 / 选择设备 / 开始刷写四块](images/web-ui/e1-empty.png)

1. 平板进 **MASKROM 或 LOADER**（按住恢复键上电或按板子说明短接），USB 接入。
   MASKROM 下**这一轮上电后不要先点任何读取按钮**——第一条命令必须是 Download Boot；LOADER 下只读信息
   可以安全读取。是否先做 Download Boot 按官方 `bcdUSB bit0` 判定（`emUsbType = 1 + (bcdUSB & 1)`）：
   bit0=0（含当前两个已知样本 `0x0200`）先做 Download Boot 并重新授权；bit0=1 官方跳过 Download Boot
   直接写。Vol+ 进的 LOADER 若拒绝 `0x0471`（STALL）且 0 字节发出，页面会自动回退为直接写并记录矛盾。
2. 打开页面：**已授权过的设备会自动列出来**（刷新页面不用再手点刷新）；第一次用或授权失效时，在 **设备**
   里点 **连接设备**，在浏览器弹窗里选那个 `0x2207` 设备。连上就自动选中。
   若只看到 **`2207:0006`（Mode=ADB）**，说明平板已启动到系统，`0006` 是系统的 ADB 接口而不是刷写模式；
   请彻底关机后重新进 LOADER/MASKROM（不要在这个设备上点刷写）。
3. **授权路径。** 点顶部「授权路径」，在系统弹窗里选你的下载目录（建议就选浏览器的下载目录）。
   授权后「下载镜像」和「从下载目录选择」才可用；刷新页面后会回到未授权，需要再点一次。
4. **（可选）下载镜像。** 在 **下载镜像** 里点 FydeOS 或 openFyde，挑一个版本：浏览器会自己开始下载，
   页面留在原地，不跟踪进度，也不要求你回来确认。下完（或者本来就有镜像）就去选镜像。

   ![下载镜像对话框：先选品牌，再在下面挑版本](images/web-ui/e2-image-dialog.png)

   对话框里是两级选择：点 `fydeOS` / `openFyde` 展开该品牌的版本列表，每行带大小与发布日期，
   第一条标「最新」。

5. **选择镜像。** 两条路任选其一：点 **从下载目录选择** 只列授权目录里已有的 `.img` / `.zip`；
   点 **手动选择镜像**（或把文件直接拖到页面上）走普通文件选择，任何位置都行。这一步和上一步没有
   先后关系：没点过「下载镜像」也照样走。选完自动生成计划并开始校验，弹窗会自动关闭，页面上只留一行结果。
6. 等那行变成「校验通过」。需要细节就展开 **日志**：结构、PARM CRC、RKAF CRC、整镜像 MD5 逐项都在里面。
7. 如果出现「镜像没覆盖 X MiB 空间，这部分怎么处理？」：选一种处理方式（一般「保持原样」），
   勾上「就按这个处理」。最后一块 **开始刷写** 随即亮起。
8. 点 **开始刷写**。状态机自己执行 `db → gpt → wl … → rd`；最后一块变品牌红，进度条贴在它下面，
   写着阶段、百分比、速度、已用/剩余时间，旁边随时可以取消。设备在 **MASKROM 或 LOADER** 时，**`db`
   一完成页面就会弹出重连向导**（不用等超时）：点「重新授权」选弹窗里的 `0x2207` 设备（显示为
   「Fuzhou Rockchip Electronics Company 的未知设备」就是 LOADER 态的板子），核心看到 LOADER 后向导
   自动收起并继续写入；
   等待窗口 60 s。写入中若设备瞬断（`WRITE_LBA` 报 USB 掉线），核心会在 5 s 短窗口内等待**同一
   LOADER 描述符（VID/PID/bcdUSB/serial 都相同）**回来，并只从失败块起始 LBA 续写（已由 CSW
   确认的块不重写）；设备若以 MASKROM/ADB 等不同描述符回来或超窗，会立即停下并明确提示「设备瞬断」
   而不是普通致命错误（见 [p14-write-disconnect.md](p14-write-disconnect.md)）。失败时页面会给出下一步，
   并记住停在哪一项：重新连接并重新授权后再点「开始刷写」，
   会自动从该项续刷（之前完成的 item 不重写）；换一张镜像则从头开始
   （重试 / 重进 maskrom / 换线换口 / 导出日志）。写入期间页面会申请 Screen Wake Lock 防止屏幕休眠
   切断写入：进度条下面一行实时显示是否持有防休眠锁，左侧开关可手动关闭（被浏览器拒绝或浏览器不支持时
   写入照常继续，状态行会提示手动保持屏幕常亮）。

   ![写入中：最后一块保持品牌红，进度与速度贴在它下面](images/web-ui/e7-writing.png)

9. 完成后设备自动重启；重新连上后 **设备** 里应该显示「已就绪」。

   ![刷写完成：最后一块显示「刷写完成 · 设备会自动重启」](images/web-ui/e8-done.png)

   完成时最后一块写「刷写完成 / 设备会自动重启」，下面一行是摘要（写入量、耗时）。日志这时可以整段导出，
   出问题就把它一起带上。

> 引导程序（loader）由镜像自带，仓库不分发 Rockchip loader blob，也不联网获取。

## 导出调试日志（只读，Loader 模式）

调试镜像（P7 / P7b / P7c1）会把 `chrome`、`ui.LATEST`、`messages`、crash 等持续写到设备本地的
`/mnt/stateful_partition/thoriumos-debug-logs/`。当系统里的 ADB / U 盘 / Wi-Fi 都不通时，页面可以在
**Loader 模式**下直接只读解析 eMMC 的 STATE 分区（ext4），把这个目录打包成 `thoriumos-logs.zip` 下载到本机。
不写设备、不依赖 Wi-Fi/ADB/U 盘、不上传任何数据。

### 你要做的（≤5 步）

1. 平板**关机**，用平时刷机的 USB-C 数据线连到 Mac / PC。
2. 按住 **Vol+**，点一下 **电源**，进入 LOADER（和刷机第 1 步相同）。
3. 本地运行 `pixi run dev`，Chrome 打开 `http://localhost:5174/app/`，在「选择设备」里授权那个 `0x2207` 设备。
4. 页面出现「**调试日志（只读）**」一栏，点 **导出调试日志**。进度条会显示已读字节、块数/缓存命中与打包进度。
5. 结束后浏览器保存 **`thoriumos-logs.zip`**，回传即可。

不需要终端命令，不需要在平板上操作，也**不需要先选镜像**；未连接设备时该栏不出现（按钮为禁用态）。

### 只读边界

- 只用 rockusb **`READ_LBA`**。页面与 Go 核心没有写、擦除、改分区的代码路径（`internal/stateful` 有静态测试守着）。
- 只读 GPT 与 ext4 的超级块 / 组描述符 / inode / 目录项 / 日志文件数据块；块缓存默认 16 MiB，**不会整读 5 GiB 的 STATE**。
- 不把镜像或日志上传到网络；数据只在本机内存与浏览器下载目录里。
- ext4 以只读方式解析、**不回放 journal**；文件系统未干净卸载时页面会给 warning，最后写入的少量内容可能缺失。
- zip 顶层是 `thoriumos-debug-logs/`，保留相对路径、空目录与符号链接（符号链接以链接目标为内容，并带 symlink 权限位），
  另有 `thoriumos-debug-logs/EXPORT-INFO.txt` 记录文件/目录/符号链接数、跳过项与原因。
- 跳过特殊文件（设备节点/FIFO/socket）与超过上限的条目（单文件 256 MiB、总量 1 GiB），跳过项写进报告与 `EXPORT-INFO.txt`。

### 恢复被覆盖的 BootROM IDB（P16，方案A）

刷写报 `ERR_DEVICE_NOT_SUPPORT（-10） / LBA 64 有非 IDB 字节（magic ...）` 时，说明设备 LBA 64 的
RKNS New IDB 被写坏（P9/P15 的低 LBA dump 已修复为不再覆盖它）。页面提供一次性恢复：

- 页面底部「**恢复 BootROM IDB（LBA 64）**」按钮（设备在 LOADER 时出现，需确认）：把镜像 LBA 64 的
  原始 RKNS 块（`web/app/idb-rkns-lba64.bin`，528 扇区 = 270,336 B，sha256
  `f6e27997c482e5e4831869fe86f40fae0263c1c80d06b78324e835c9ee9b39f2`）写回设备 LBA 64，然后
  `READ_LBA` 逐字节读回校验。
- **只写 LBA 64..591，不做 Download Boot、不写 GPT/分区、不复位**（`internal/uf` 的 `IDBRepairPlan` +
  `IDBOnly`）；不用任何 IDB 字节模型重建（避免 SIL-515 的 rk28 覆盖 New IDB），页面发的字节与镜像
  LBA 64 完全一致，core 先核对 sha256 再发第一条 `WRITE_LBA`。
- 恢复成功后（`IDB 已写回并读回校验通过`）再刷 P16 调试镜像即可。
- 注意：该块与 P5/P7/P9/P15 各镜像 LBA 64 的字节完全一致（同一构建链）；设备必须处于 LOADER
  （Vol+ + 电源），MASKROM 下会被拒绝并提示先进入 LOADER。

### 失败时会说什么

| 页面提示 | 含义 / 下一步 |
|---|---|
| 没有连接设备 | 先连线并在页面授权 `0x2207` 设备 |
| 设备处于 MASKROM | `READ_LBA` 在 MASKROM 不可用：关机后 Vol+ 进 LOADER，或先在页面上做 Download Boot |
| GPT 里找不到可用的 STATE 分区 | 分区表里没有 STATE（也没有唯一的 Linux 数据分区） |
| STATE 分区里没有可解析的 ext4 文件系统 | 超级块校验失败 / 文件系统损坏；日志里有 detail |
| STATE 里没有 /thoriumos-debug-logs 目录 | 设备没运行过调试镜像的日志钩子：先刷/启动 P7 或 P7b 调试镜像并点一次会崩溃的应用 |
| 读取 STATE 分区失败 | USB 超时，或 loader 在 `READ_LBA` 窗口外返回擦除态 `0xCC`（见下） |

> **已知硬件风险（如实说明）**：SIL-515 记录过这块板子的 loader 在 **32 MiB 以上 `READ_LBA` 返回擦除态 `0xCC`**
> （写入不受影响）。P8 的导出路径**不使用**刷写回读时的 32 MiB 窗口假设；如果真实 loader 在 STATE 所在的
> 2.9 GiB 处也返回 `0xCC`，页面会在读超级块时直接报「读取 STATE 分区失败 / erase fill」，不会返回一个垃圾 zip。
> 这一条无法离线确认，需要真机验证。

### 离线验证与审计入口

```bash
# 1. 构建与全量测试（Go 单测 + JS 单测，原刷机用例全部在内）
pixi run build
pixi run test

# 2. 真实 P7b 镜像：GPT 定位 STATE + ext4 解析 + 单文件 sha256（与 debugfs 逐字节一致）
pixi run logexport -- -image <chromiumos_image.bin> -stat /dev_image/bin/screenfetch
pixi run logexport -- -image <chromiumos_image.bin> -ls /

# 3. 合成 fixture：-image 指向任意 ext4 镜像（或先 `pixi run test` 生成的临时文件）
pixi run logexport -- -image <thoriumos-debug-logs.ext4> -base 0 -out logs.zip
```

- `internal/stateful/realimage_test.go` 在真实 P7b 镜像存在时自动运行（默认路径或 `P7B_IMAGE` 覆盖；不存在则 skip），
  断言 STATE 位于 LBA 6078464..16564332、ext4 特性/计数与 `dumpe2fs` 一致、`/dev_image/bin/screenfetch`
  的 sha256 与 `debugfs` 一致、根目录列表一致、镜像里没有 `/thoriumos-debug-logs`（因此报 `no-logs`）。
- `internal/stateful/stateful_test.go` 用 `mke2fs`（pixi 的 `e2fsprogs`，Linux）生成真实 ext4 fixture，覆盖
  `/thoriumos-debug-logs/logs/{chrome,ui,system,upstart}`、`crash/`、嵌套目录、空目录、大文件、符号链接，
  逐字节比对 zip 内容、可复现性、块缓存、错误重试、取消、GPT 标签/类型 GUID/备份头回退与错误分类。
  旧式间接块（`^extent,^64bit,^metadata_csum`）fixture 另行覆盖间接块路径。
- `web/app/test/log-export.test.mjs` 用假 core 吐出真实 stored zip，验证 JS 侧分块装配、取消、拒绝、
  不完整流与各错误 kind 的中英文文案。

## Loader 读窗口诊断与低 LBA 转储（P9，只读）

### 为什么要多这一步

这块板子的 loader 只能读回 eMMC 的前 **32 MiB**：`READ_LBA` 在 `0x10000`（32 MiB）及以上返回擦除态 `0xCC`，
写入不受影响（SIL-515 真机记录）。P8 的 STATE 导出在真机失败，是因为设备 STATE 在 LBA 11542592（≈5.9 GiB），
落在读窗口外；同时设备 GPT 是工厂表（STATE 232 GiB、type GUID 也不是 `0fc63daf-…`），与 P7b 出包镜像的
GPT（STATE 5 GiB，LBA 6078464..16564332）不同——刷机路径按 parameter 写分区，不重写 GPT。

所以 P9 做两件事：先把真机读窗口与完整 GPT **测出来**；再把日志放进**读得回来的低 LBA 区间**。

### 你要做的（≤6 步）

1. 平板**关机**，用平时刷机的 USB-C 数据线连到 Mac / PC。
2. 按住 **Vol+**，点一下 **电源**，进入 LOADER。
3. `pixi run dev` 后 Chrome 打开 `http://localhost:5174/app/`，授权 `0x2207` 设备。
4. 页面「**Loader 读窗口诊断（只读）**」一栏点 **运行只读诊断**：浏览器保存 **`thoriumos-diag.json`**
   （读边界、`READ_CAPABILITY` 位、长度测试、完整 GPT、窗口内空闲区间、建议转储区间）。
5. 在刷了 **P16 调试镜像** 的平板上点 **读取低 LBA 转储**；`转储 LBA`/`扇区数` 留空即自动扫描前 32 MiB
   （P17 起自动跳过 LBA 34..639 的旧转储头并继续往后找可用候选；填 `640` 或 `0x280` 则只读指定位置）。
   确认刷的是 P16（`3ecf1443…`）并开机至少等 1 分钟，让采集器把新 dump 写到 LBA 640。
6. 读取完成后浏览器保存 **`thoriumos-lbdump.tar.gz`**，回传即可。

> **首轮可能只有小文件**：初步落点（LBA 34..63）只有 15,360 字节，payload 上限 14,848 字节；按优先级打包时
> 体积大的 `logs/chrome/chrome` 会被丢掉，首轮通常只拿到 `logs/ui/ui.LATEST`、`logs/system/messages`、
> `logs/system/status.txt` 等小文件（丢弃清单在包内 `LBDUMP-INFO.txt`）。这是预期行为，不代表 P9 无效：
> 先看 `thoriumos-diag.json` 确认真机 GPT 窗口内是否有更大的空闲区间/定稿落点，再取一次。

### 诊断报告里有什么

`pixi run diag` / 页面「运行只读诊断」跑的是同一套 Go 代码（`internal/gptdump` + `internal/diag`）：

- **探测点**：MBR/GPT 头/分区项、`first-usable`(0x22)、uboot(0x40)、`resource`(0x6004)、KERN-A(0xe040 / 0x11000)、
  窗口边缘 `0xffff` 与 `0x10000`/`0x10001`、`0x20000`、P7b 镜像 STATE(0x5cc000)、真机 STATE(0xb02040)。
  每点分类为 `data` / `all-zero` / `all-ff` / `erase-fill` / `error`，带 sha256 与前 16 字节。
  **`all-zero` 仍是可读**：只有 `0xCC`/错误才算窗口外。
- **窗口边界**：从起点指数探测 + 二分出第一个不可读 LBA；`lengthTests` 再测同一位置 1/8/64/128/256 扇区与
  跨边界读取，回答「限制是按次传输还是绝对地址」。
- **能力位**：`READ_CAPABILITY` 的 8 字节与 `DirectLBA` / `VendorStore` / `First4MAccess` / `ReadLBA` / `NewIDB`，
  以及 `TestUnitReady`。
- **完整 GPT**：主表（CRC 不过则回退备份表）、全部非空分区项（名字、type/unique GUID、LBA 范围、字节数、
  是否落在窗口内）、窗口内空闲区间，并提示跨越窗口或越界的分区。

### 低 LBA 转储容器与写入端

P9 调试镜像 = P7b 调试镜像 + `chromeos-base/thoriumos-lbdump`（`USE=thoriumos_lbdump`，只进调试镜像，
发布镜像 closure 不含它）。开机后由 `/usr/sbin/thoriumos-lbdump.sh` 拉起 `/usr/sbin/thoriumos-lbdump`：

1. 读**设备自己的 GPT**（不是出包镜像的 GPT），在 32 MiB 窗口内找**最大的未分配区间**；
   LBA 0..33（MBR / GPT 头 / 分区项）永不作为候选，任何分区覆盖的扇区也不会被写。
   **BootROM IDB 保留区 LBA 64..639（288 KiB，含 LBA 64 的 RKNS New IDB，不在 GPT 里）也永不作为候选**：
   P9/P15 采集器把真机 GPT 的空闲区 LBA 34..16383 当作落点、从 LBA 34 写 dump，结果把 LBA 64 的 IDB
   覆盖了，下一次刷写报 `LBA 64 有非 IDB 字节（magic b709b81d）`（SIL-1749）。采集器与 `lbdump.Write`
   都会拒绝与 64..639 重叠的区间（包括显式配置的 `LBDUMP_LBA`）。
2. 把 `/mnt/stateful_partition/thoriumos-debug-logs/` 按优先级打包成 gzip+tar
   （顺序：`logs/chrome/chrome`、`logs/ui/ui.LATEST`、`logs/system/messages`、`system.txt`、`dmesg.log`、
   `status.txt`、`lsmod.txt`、`crash/`、其余）；装不下就**丢最不重要的文件**（不越界），丢弃清单写进
   `LBDUMP-INFO.txt`。
3. 原始写入容器：512 字节头（magic `THORLBD1`、版本、flags、payload 长度、payload sha256、区间容量、
   时间戳、build tag、头 CRC32）+ payload。写后回读校验 sha256；内容没变化时跳过重复写入。
   没有 GPT / 没有空闲区间 / 没有日志 / 写失败都只是记状态（`<state-dir>/lbdump-status.json` 与
   `/var/log/thoriumos-lbdump.log`），不影响启动。

**落点可配置**：镜像内 `/etc/thoriumos-lbdump.conf` 的 `LBDUMP_LBA`/`LBDUMP_SECTORS` 留空 = 开机按设备 GPT
自动推导；填值则固定落点（与 IDB 保留区重叠会被拒绝）。读取端（页面 / `pixi run lbdump`）的 `lba` 留空 =
扫描前 32 MiB，填值 = 只读该 LBA。`LBDUMP_MAX_BYTES` 默认 8 MiB。

> **真机落点（P16 起）**：设备 GPT 在窗口内最大的空闲区是 **LBA 34..16383**（uboot 从 16384 开始），
> 但 IDB 在 LBA 64（不在 GPT 里）。扣除保留区 LBA 64..639 后，采集器从 **LBA 640** 开始写，容量
> **15744 扇区 = 8,060,928 B（≈7.69 MiB）**，仍能装下 P15 的 crash 日志（约 6 MB 估算）。
> P7b 出包镜像的 GPT 只有 LBA 34..63 空闲（LBA 64..65599 是 RWFW），仍落在 34..63（15,360 B）。
> 留出 IDB 后可用容量少 310 KB；`user_snap` 等低优先级项（rank 10）先被丢弃，`crash/`（rank 8）保留，
> 见 `internal/lbdump/region_test.go` 的 `TestP15BudgetFitsAboveIDB`。

### 读取端（只读）

- 页面「读取低 LBA 转储」与 `pixi run lbdump` 用同一套 `internal/lbdump` 代码：扫描或按 LBA 读头 →
  校验 magic/版本/头 CRC → 校验 payload sha256 → 流式读 payload 并再次校验 sha256 → 交给页面按块组装成
  `thoriumos-lbdump.tar.gz`。
- **自动扫描（P17 / SIL-1756）**：扫描会跳过落在旧区 **LBA 34..639** 的候选头（P9/P15 从 LBA 34 写、
  payload 跨过 LBA 64，恢复 IDB 后必然损坏），并在候选 payload 校验失败时继续往后找下一个候选；
  只有再也找不到可用候选时才报告失败（只发现旧区头 → `dump-corrupt` 并指明 LBA 34）。显式填 `Dump LBA`
  （如 `640`）仍直接读取该位置，不经过扫描。
- **只读是结构性的**：读取端只调用 `READ_LBA`（`internal/diag`、`internal/gptdump`、`internal/lbdump` 的
  读路径与 `cmd/wasm/p9.go`/`web/app/p9.js` 有静态测试 `TestP9ReaderSourcesNeverWrite` 守着）；真正写设备
  的只有镜像里的 `cmd/lbdumpd`（`internal/lbdump/write.go`）。
- 不写 eMMC、不回放 journal、不上传；`pixi run dev` 只监听本地 `http://localhost:5174/app/`，不涉及
  GitHub Pages 或任何部署 workflow。

### 失败时会说什么

| 页面提示 | 含义 / 下一步 |
|---|---|
| 没有连接设备 / 设备处于 MASKROM | 同 P8：授权 `0x2207`，或关机按住 Vol+ 点电源进 LOADER |
| `READ_LBA` 失败（device-read） | USB 超时或传输错误；换线/重试，或先跑诊断看窗口边界 |
| 前 32 MiB 里没有找到 P9 低 LBA 转储（no-dump） | 确认刷的是 P16 调试镜像（`3ecf1443…`）并开机等 ≥1 分钟，且 `/mnt/stateful_partition/thoriumos-debug-logs/` 有日志 |
| 转储头/sha256 校验失败（dump-corrupt） | 若错误指明只在旧区 LBA 34..639 发现旧转储头：先确认已刷 P16 并开机等 ≥1 分钟；否则重跑诊断看该区间是否仍是 GPT 空闲。显式填 `Dump LBA=640` 可直接读新落点 |
| 转储内容不完整（dump-truncated） | payload 比头声明的短 |
| 不支持的转储版本（dump-unsupported） | 容器版本高于本工具 |
| 前 32 MiB 内没有足够大的 GPT 空闲区间（no-free-region） | 真机 GPT 没有窗口内空闲区；以真机 GPT dump 为准再定方案 |
| GPT 校验失败（gpt-corrupt / no-gpt） | 设备 GPT 读不到或 CRC 不符，拒绝猜测转储区间 |

### 离线验证与审计入口

```bash
# 1. 构建与全量测试（新增 P9 Go/JS 单测与 mock 32 MiB 窗口的 worker 端到端）
pixi run build
pixi run test

# 2. P9/P16 离线自测：合成 GPT 盘（P7b 形状 LBA 34..63 空闲 + 真机形状 LBA 34..16383 空闲）
#    采集器打包/写入/回读校验、IDB 保留区不被触碰、显式重叠配置被拒 → lbdump 读取解包
pixi run p9-selftest

# 3. 真实 P7b 镜像：完整 GPT dump + 窗口内空闲区间（只读）
pixi run diag -- -image <chromiumos_image.bin> -probe

# 4. 从镜像/合成盘读低 LBA 转储（-lba 34 指定位置；不带 -lba 则扫描前 32 MiB）
pixi run lbdump -- -image <disk.img> -lba 34 -out logs.tar.gz
```

- `internal/gptdump/gptdump_test.go`：主表解析、CRC 损坏回退备份表、无表报错、重叠分区不扩大空闲区间、空闲区间计算。
- `internal/diag/diag_test.go`：32 MiB 边界二分、`0xCC`/全零/全 FF/数据分类、跨边界长度测试、无窗口设备。
- `internal/lbdump/lbdump_test.go`：容器往返、扫描定位、无转储/损坏/截断/不支持版本分类、GPT 推区间、
  紧缩时按优先级丢弃并写清单、固定时钟可复现；`p17_scan_test.go`：LBA 34 旧头（payload 被恢复的 IDB 覆盖）
  + LBA 640 新头的合成复现、只有旧头时的 `dump-corrupt`、新区域内坏候选继续找下一个、显式 `ReadAt(640)`；
  `boundary_test.go` 静态断言读路径不出现写原语。
- `internal/lbdump/region_test.go`：真机形状 GPT（LBA 34..16383 全空）必须避开 IDB 保留区并选 LBA 640、
  P7b 形状保持 34..63、只落在保留区内报 `no-free-region`、`Write` 拒绝跨到 LBA 64、显式区间校验、
  P15 预算（4 MiB crash dump + 8 份 user_snap）在新容量内不丢 crash/。
- `internal/uf/idb_repair_test.go`：方案A 只写 LBA 64 并读回、拒绝非 RKNS 块、保留有效旧 IDB、MASKROM 拒绝。
- `web/app/test/p9.test.mjs`：JS 模块（LBA 输入解析、错误 kind 文案、分块装配、不完整流）。
- `web/app/test/p9-worker.test.mjs`：真实 wasm 核心 + mock rockusb 盘（≥32 MiB 返回 `0xCC`）端到端跑诊断
  （边界 `0xffff`→`0x10000`、能力位、GPT 空闲区间 `34..16383`、建议区间 `640`）与转储读取
  （自动扫描跳过 LBA 34 旧头落到 640、指定 LBA、只有旧头报 `dump-corrupt`、篡改报错），
  并断言全程只有只读 opcode（`0x00/0x14/0x1a/0x1b/0xaa/0x2b`）。
- 镜像侧离线/构建验证记录在 `/mnt/openfyde/patches/thoriumos-p9/`（`README.md`、`validation.md`、`MANIFEST.txt`、
  `SHA256SUMS`、`scripts/p9_check.sh`）。

## 传输 trace 与 WRITE_LBA 块大小

页面刷写**不再启用 `WRITE_LBA` 上限探测**（不传 `probeTransferLimit`，也不会为探测多写一次 scratch LBA），
默认使用上游 **128 扇区（64 KiB）** 单次写入，和官方 `upgrade_tool` 不额外做探测写的行为一致；官方在
`RKU_TestDeviceReady` 后按 CSW residue 的 shift 协商 `16 KiB << shift` 块大小（不会低于 128 扇区，clamp 到
CBW 上限）的路径已在核心里实现，页面沿用该协商结果。内核仍保留显式探测能力（CLI 环境变量
`UF_PROBE_TRANSFER_LIMIT=1`，开启后试写 1024 / 512 / 256 扇区并回退 128）。

日志里会记录**采样后的 USB transfer trace**：每条一行（如 `bulk-out RKU_WriteLBA/data 65536 B 8.2 ms`），
导出 NDJSON 的 `meta` 里带 `stage`（`cbw` / `data` / `csw`）、`length`、`durationMs`；同一块的
cbw + data + csw 总是成组出现。为不超过日志 5000 条的内存上限，trace 按交换自适应采样（约几百条；
重试与失败传输不丢），日志里会写明保留了多少 / 共多少；导出 header 的 `probe`（固定 `enabled: false`）
与 `transferLimit` 记录本次是否采用过探测上限（页面默认 `null`）。header 还带 `devices[]` 与
`selectedDevice`：每个设备的 `bcdUSB`、`productName`、`serialNumber`、`mode`、`officialEmUsbType`/
`officialMode`，以及 `device.bcdUSB` 等字段——排查模式分支时不需要再看页面设备行。

怎么看一次刷写的日志：

1. 本地 `pixi run dev`，浏览器打开 `http://localhost:5174/app/`（安装版 PWA 默认同样行为）。
2. 选镜像、授权设备、开始刷写。日志里每次写入按 128 扇区（64 KiB）分块，不再出现探测写与
   `WRITE_LBA 上限探测` 日志行。
3. 导出日志（NDJSON），看 `meta.stage` / `length` / `durationMs`：默认路径 `data` 块长度为 65536 B，
   能直接看到实际速度与块大小；若显式启用探测，改看 `探测记录` 与 `transferLimit`。
4. 如果以后显式启用探测且设备拒绝大块，内核会自动回退 128 扇区：
   `探测记录：1024 ✗（…首个不一致偏移…sha256…）· …`、`未通过探测，已回退默认值`。

## 暗色与窄屏

主题跟随系统，不需要开关；配色全部走同一套 token，暗色下各块的面色、品牌红与日志的等宽字体保持一致。

![暗色模式下的刷写完成状态](images/web-ui/e9-dark.png)

手机上也刷不了机（WebUSB 不在移动浏览器里），但页面在 390px 下不横向溢出，方便在手机上照着步骤操作电脑：

![390px 窄屏：几块仍是单列，字号与触控高度不变](images/web-ui/e10-mobile.png)

## 为什么页面上没有“演示模式”

这一页是给用户刷机的，不是调试台。演示 / mock 设备只留在 worker 自己的测试里
（`web/app/test/worker.test.mjs` 等），页面从不请求它：看到的设备就是真的，否则就是一个都没有。
想在没有硬件的情况下验证代码路径，用 `pixi run sample` + 本地文件 + CLI 的 `--mock`，见
[cli.md](cli.md) 与 [development.md](development.md)。

## 界面语言

页面有中文与英文两套文案，按浏览器语言自动选：`navigator.languages` 里第一个 `zh*` 用中文、第一个
`en*` 用英文，两者都没有就用英文。想固定一种语言看效果，在地址后加 `?lang=zh` 或 `?lang=en`
（页面上没有语言开关；切换后刷新即可）。

## 离线

装成 PWA 之后页面与 wasm 都来自本地缓存，断网也能打开并完成写入（写入本来就不需要网络）。
安装、缓存项与 `.zip` 直读细节见 [pwa-offline.md](pwa-offline.md)。

## 驱动与授权

macOS arm64 / Linux / Windows 的 WebUSB 说明见 [webusb-drivers.md](webusb-drivers.md)；Linux 的 udev 规则
可直接装 [`99-rockchip-webusb.rules`](99-rockchip-webusb.rules)。设备重新枚举后授权会失效，需要重新选择或
授权设备；这是浏览器按“来源 + 设备实例”授权的行为，不是页面 bug。

## 相关文档

- 安装版 PWA 全流程（含救砖）：[quickstart.md](quickstart.md)
- 页面结构与校验策略：[m4b-ui.md](m4b-ui.md)
- 安装、离线、zip 直读：[pwa-offline.md](pwa-offline.md)
- 设备模式与命令：[device-commands.md](device-commands.md)
