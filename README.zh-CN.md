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
   不论进的是 **LOADER** 还是 MASKROM，开始写入都会先用镜像自带 loader 做一次 Download Boot，区别在路径：
   - **MASKROM 起步**（关机后按住主板 **MASKROM** 键再上电）：第一步就是 Download Boot，最可靠，只需重新授权一次。
   - **LOADER 起步**（Vol+ + 电源）：页面先发 `DEVICE_RESET(subcode=3)` 让设备重启进 MASKROM，再从
     MASKROM 做 Download Boot；**不会**向运行中的 LOADER 发 `0x0471/0x0472`（真机上那样会让平板直接重启）。
     期间要重新授权两次（MASKROM、随后的 LOADER，各 60 s）。
   MASKROM 下上电后不要先点任何读取按钮（第一条命令必须是 Download Boot）。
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
5. 在刷了 **P9 调试镜像** 的平板上点 **读取低 LBA 转储**（LBA/扇区留空 = 自动扫描）；
6. 浏览器保存 `thoriumos-lbdump.tar.gz`，回传即可。

> **首轮可能只有小文件**：初步落点（LBA 34..63）只有 15,360 字节，payload 上限 14,848 字节，体积大的
> `logs/chrome/chrome` 会被优先级丢弃，首轮通常只拿到 `logs/ui/ui.LATEST`、`logs/system/messages`、
> `logs/system/status.txt`（丢弃清单在包内 `LBDUMP-INFO.txt`）。这是预期行为，不代表 P9 无效：先用
> `thoriumos-diag.json` 确认真机 GPT 窗口内更大的空闲区间/定稿落点，再取一次。

只读是结构性的：页面只发 `READ_LBA` 与只读信息命令，不写 eMMC、不碰 GitHub Pages（只本地 `pixi run dev`）、
不上传任何数据。

转储落点目前是**初步值**：P7b 镜像 GPT 在 32 MiB 窗口内唯一的空闲区间只有 LBA 34..63（15360 字节），很小。
P9 采集器会在开机时按**设备自己的 GPT** 重新推导（窗口内最大的未分配区间，LBA 0..33 永不作为候选），
镜像内 `/etc/thoriumos-lbdump.conf` 也支持在真机 GPT dump 确认后写死 `LBDUMP_LBA`/`LBDUMP_SECTORS`。
「最终落点待用户真机 GPT dump 确认后定稿」。细节与离线审计命令见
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
