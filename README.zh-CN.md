# fydetab-flash-web

[English](README.md) · **简体中文**

专为 **Fydetab Duo（RK3588）** 开发的浏览器刷机页。任何能跑 Chrome / Chromium 的机器都能用 ——
macOS、Linux、Windows、ARM 小主机 —— 不必再迁就官方 `upgrade_tool` 那套只支持 x86 Linux / Windows 的工具。

没有后端、不上传、不装额外软件：rockusb 协议与写入状态机用 Go 编译成 WebAssembly，USB 走 WebUSB，
镜像与设备都不离开本机。

## 界面

<table width="100%">
  <tr>
    <td width="33%" align="center"><img src="docs/images/web-ui/e1-empty.png" width="283" alt="空状态"><br><sub>空状态 —— 下载镜像（可选）、选本地镜像、选设备、开始刷写</sub></td>
    <td width="33%" align="center"><img src="docs/images/web-ui/e2-image-dialog.png" width="283" alt="版本选择"><br><sub>下载镜像：先选品牌，再选版本</sub></td>
    <td width="33%" align="center"><img src="docs/images/web-ui/e7-writing.png" width="283" alt="写入中"><br><sub>写入中 —— 最后一块变品牌红</sub></td>
  </tr>
  <tr>
    <td width="33%" align="center"><img src="docs/images/web-ui/e8-done.png" width="283" alt="刷写完成"><br><sub>完成 —— 设备自动重启</sub></td>
    <td width="33%" align="center"><img src="docs/images/web-ui/e9-dark.png" width="283" alt="暗色模式"><br><sub>暗色主题跟随系统</sub></td>
    <td width="33%" align="center"><img src="docs/images/web-ui/e10-mobile.png" width="122" alt="390px 窄屏"><br><sub>390px —— 仍是单列，无横向溢出</sub></td>
  </tr>
</table>

## 刷一台设备

1. **进刷写模式。** 平板关机，接好 USB，按住 **Vol+**，点一下 **电源**，先松电源再松 Vol+。
   写入是否先发 Download Boot 按官方 `bcdUSB bit0` 判定（bit0=0 先 Download Boot 并重新授权，bit0=1
   直接写）；当前样本 `0x0200` 会先做 Download Boot。Vol+ 进的 LOADER 若 STALL 掉 `0x0471`，工具会
   记录描述符并自动回退为直接写。进的是 MASKROM 时，在此之前不要点任何读取按钮。
   若设备列表只出现 `2207:0006`（Mode=ADB），那是平板已正常启动后的系统 ADB 接口，不是刷写模式：
   请彻底关机后重新进 LOADER/MASKROM。
2. **授权路径。** 点顶部「授权路径」选下载目录；未授权时「下载镜像」与「从下载目录选择」不可用，
   刷新后需要重新授权。
3. **下载镜像（可选）。** 点「下载镜像」，选 FydeOS 或 openFyde 再挑版本：浏览器自己下载，页面不跟踪
   进度，也不要求回来确认。已经有镜像的话跳过。
4. **选择镜像。** 点「从下载目录选择」列授权目录里的镜像，或点「手动选择镜像」（也可以把文件拖到页面上）
   选 `.img` / 官方 `.zip`。
5. **连接设备。** 点「选择设备」，在浏览器弹窗里选那个 `0x2207` 设备。
6. **校验。** 解析、PARM CRC、RKAF CRC、整镜像 MD5 自动跑，页面上只有一行结论。
7. **开始刷写。** 镜像没覆盖全部空间时先说清尾部怎么处理，再点「开始刷写」。进度、速度、剩余时间贴在
   最后一块下面，随时可以取消。
8. **看日志。** 默认收起，出错自动展开，可导出 NDJSON；出问题就把它留着。

需要 Chrome / Edge / Chromium ≥ 89 和一根能传数据的 USB-C 线。Linux 装一条
[udev 规则](docs/99-rockchip-webusb.rules)，Windows 换成 WinUSB，macOS 什么都不用装。

## 取调试日志（只读，Loader 模式）

刷了 P7 / P7b 调试镜像后，日志在设备的 `/mnt/stateful_partition/thoriumos-debug-logs/`。系统里的 ADB、U 盘、
Wi-Fi 都不通时，可以在 **Loader 模式**直接只读导出：

1. 平板关机，用刷机那根 USB-C 数据线连电脑；
2. 按住 **Vol+** 点一下 **电源**，进 LOADER；
3. `pixi run dev` 后打开 `http://localhost:5174/app/`，授权 `0x2207` 设备；
4. 点页面上的 **导出调试日志**；
5. 浏览器保存 `thoriumos-logs.zip`，回传即可。

不写 eMMC、不需要先选镜像、不上传任何数据；只读边界、失败提示与离线验证见
[usage-web.md](docs/usage-web.md#导出调试日志只读loader-模式)。

## Loader 读窗口诊断与低 LBA 转储（只读，P9）

这块板子的 loader 读不全 eMMC：`READ_LBA` 在 **32 MiB 以上返回擦除态 `0xCC`**，而写入不受影响（SIL-515）。
stateful 日志在 `/mnt/stateful_partition/thoriumos-debug-logs/`，远在窗口之外，所以 P8 真机读 STATE 时
直接报 `erase fill 0xCC`。

P9 在页面上、紧挨着 P8 增加两个只读入口：

- **运行只读诊断**：在窗口边界内外探测 `READ_LBA`、二分出精确边界、检查读取长度是否影响结果、读取
  `READ_CAPABILITY`（DirectLBA / First-4M / ReadLBA），并 dump **设备完整 GPT**（工厂表与出包镜像不同：
  设备 STATE 是 232 GiB，不是 5 GiB）。报告下载为 `thoriumos-diag.json`。
- **读取低 LBA 转储**：P9 调试镜像把最有用的日志打成小容器，原始写入**前 32 MiB 内 GPT 证明空闲的区间**；
  页面扫描该窗口（或按指定 LBA 读取），校验 magic + sha256，下载 `thoriumos-lbdump.tar.gz`。

### 你要做的（≤6 步）

1. 平板关机，用刷机那根 USB-C 数据线连电脑；
2. 按住 **Vol+** 点一下 **电源** 进 LOADER；
3. `pixi run dev` 后打开 `http://localhost:5174/app/`，授权 `0x2207` 设备；
4. 点 **运行只读诊断**，保存 `thoriumos-diag.json`（里面就是真机读边界与完整分区表）；
5. 在刷了 **P16 调试镜像** 的平板上点 **读取低 LBA 转储**（LBA/扇区留空 = 自动扫描；P17 起会跳过
   LBA 34..639 的旧转储头并继续找 LBA 640 的新落点，也可直接填 `640`）；
6. 浏览器保存 `thoriumos-lbdump.tar.gz`，回传即可。

只读是结构性的：页面只发 `READ_LBA` 与只读信息命令，不写 eMMC、不碰 GitHub Pages（只本地 `pixi run dev`）、
不上传任何数据。

**转储永不覆盖 BootROM IDB（LBA 64）**：真机 GPT 窗口内最大空闲区是 LBA 34..16383，但 New IDB（`RKNS`）
在 LBA 64（不在 GPT 里）。P9/P15 从 LBA 34 写 dump，把 LBA 64 覆盖了，下一次刷写就报
`LBA 64 有非 IDB 字节（magic ...）`（SIL-1749）。P16 起采集器与 `lbdump.Write` 保留 **LBA 64..639**
（288 KiB），落点改为 **LBA 640..16383**（15,744 扇区 = 8,060,928 B）；P7b 镜像形状仍用 LBA 34..63。
P15 的 crash 日志（估算约 6 MB）仍装得下，`crash/` 优先级高于 live-log 快照。

### 恢复被覆盖的 IDB（方案A）

刷写卡在 LBA 64 时，页面提供 **恢复设备 IDB**：把镜像 LBA 64 的 RKNS 原始块
（`web/app/idb-rkns-lba64.bin`，528 扇区 = 270,336 B，sha256
`f6e27997c482e5e4831869fe86f40fae0263c1c80d06b78324e835c9ee9b39f2`，P5/P7/P9/P15 镜像一致）写回设备并
读回校验。只写 LBA 64..591：不做 Download Boot、不写 GPT/分区、不复位，也不用字节模型重建（避免 SIL-515
的 rk28 覆盖 RKNS）。设备需在 LOADER。详见 [docs/p16-idb-recovery.md](docs/p16-idb-recovery.md) 与
[usage-web.md](docs/usage-web.md#loader-读窗口诊断与低-lba-转储p9只读)。

## 文档

详细文档见 **[docs/README.md](docs/README.md)**（目前均为中文）。

- 第一次刷机，一步一步： [docs/quickstart.md](docs/quickstart.md)
- 页面细版说明（上面六步的长文）： [docs/usage-web.md](docs/usage-web.md)
- 驱动、授权、离线 PWA： [docs/webusb-drivers.md](docs/webusb-drivers.md)、[docs/pwa-offline.md](docs/pwa-offline.md)
- 自己构建： [docs/development.md](docs/development.md)

## 许可

GPL-2.0，见 [LICENSE](LICENSE)。本仓库不分发 `upgrade_tool` 二进制，也不分发 Rockchip loader blob；
loader 从你自己提供的镜像里切出。
