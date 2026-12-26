# 安装、离线与官方 zip 直读（M4）

这一页讲三件事：**把页面装成应用**、**断网还能打开**、**直接选官方 `.zip` 而不是先解压出 3.8 GiB**。
三条都在浏览器里完成，不需要后端，也不需要把镜像上传到任何地方。

## 1. 装成应用

前提：Chromium 内核（Chrome / Edge / ChromeOS / Android Chrome）+ 安全上下文（`https://` 或
`http://localhost`）。Safari/Firefox 可以打开页面，但没有 WebUSB，也不能安装（iOS 16.4+ 的
“添加到主屏幕”只是书签，不提供 worker 之外的能力，仍然无法写设备）。

装法（任选其一）：

1. 页面顶部面板出现 **“安装为应用”** 按钮（Chrome 触发 `beforeinstallprompt` 时才有）→ 点它。
2. 地址栏右侧的 ⊕ / 显示器图标 → “安装”。
3. 菜单 → “投放、保存和共享” → “安装页面为应用…” / Edge 的“应用 → 将此站点安装为应用”。

装好之后：

- 从桌面/开始菜单/应用抽屉启动，窗口是独立的（`display: standalone`），有标题栏与图标。
- **安装不会给你设备权限**：第一次写入仍然要点“授权设备”，权限按来源+设备实例发放，与是否安装无关。
- `chrome://web-apps`（Edge 是 `edge://apps`）里可以看到并卸载。

## 2. 离线：缓存了什么，为什么可以不联网

`web/app/sw.js` 在安装时把运行页面所需的全部文件预缓存（`PRECACHE` 列表，25 项）：

```
./                       ./index.html            ./styles.css
./app.js                 ./worker.js             ./bridge.js
./usb-host.js            ./brand.js              ./mock-host.js
./preflight.js           ./protocol.js           ./zip.js
./zip-source.js          ./images.js             ./images.json
./devices.js             ./logs.js               ./verify.js
./manifest.webmanifest   ./icons/*.png (3)
./wasm/rk3588.wasm       ./wasm/wasm_exec.js
```

静态资源是 **cache-first**：写入工具是在“马上要动设备”的时候打开的，等一次网络往返、或者在没有
Wi-Fi 的实验台上直接打不开，都是更糟的结果。**页面导航（HTML）是 network-first**：在线刷新时先取
网络上的新页面并刷新缓存的 `index.html`，断网才回退到缓存壳。

升级流程：

- 新版本发布后，`install` 用新的 cache 名（`m4b-15` 起每次发布递增）重新预缓存，`activate` 删掉旧 cache；
- 页面启动和从后台回到前台时会主动 `registration.update()`（`updateViaCache: 'none'`），新版 worker
  接管后自动刷新一次；如果写入正在进行，则不打断，只显示“有新版本，刷新页面后生效”。
- 每次启动的日志第一行带版本号（如 `页面启动 · m4b-18`）；若日志里不是最新版本，说明浏览器还在用旧缓存。

### 仍看到旧界面（没有「下载目录 / 授权路径」）

最常见的原因是浏览器或已安装的 PWA 仍由旧的 Service Worker 缓存提供 `m4b-11` 一类的旧页面，
而不是仓库 `main` 上的新代码。按下面任一方式强制换新：

1. 桌面 Chrome / Edge：在页面上按 `Ctrl+Shift+R`（macOS `Cmd+Shift+R`）硬刷新一次；或
   地址栏左侧站点设置 → 清除该站点的数据 → 重新打开。
2. 已安装的 PWA：先关闭独立窗口，再在浏览器打开同一地址并硬刷新；仍有旧界面时到
   `chrome://serviceworker-internals` 找到该站点 → Unregister，然后重新打开。
3. 确认日志第一行是 `m4b-18`（或更新版本），页面顶部应出现「下载目录 · 未授权 · 下载已禁用」和
   「授权路径」按钮；未授权时「下载镜像」与「从下载目录选择」是灰态。

`localStorage` / `IndexedDB` 不参与——页面没有保存任何镜像或设备信息；关掉标签页即清空内存中的计划。
缓存在 `chrome://settings/content/all`（站点数据）里可以清除，清除后需要联网打开一次才能重新离线。

### 本地开发（`pixi run dev`）看不到更新

本地开发默认**停用 Service Worker**：页面在 loopback 来源下不注册 worker，并会注销该来源残留的旧
worker、清理 `fydetab-flash-web-*` 缓存；`tools/serve.mjs` 对所有响应发 `cache-control: no-store`。
`pixi run dev` 端口改为 **5174**（不再是 5173），浏览器里旧的 `localhost:5173` 页面不会被新服务复用，
也就不再被旧 worker 的 cache-first 挡住。

如果之前在 5173 装过本地 PWA 并仍看到旧界面：关掉旧标签/独立窗口，运行 `pixi run dev` 后打开输出的
`http://localhost:5174/app/`；日志第一行应为 `页面启动 · m4b-18`，底部离线缓存状态显示
「本地开发：已停用 Service Worker，始终加载最新文件」。需要测试离线缓存时临时加 `?sw=1`。

### 断网验证（页面里做，不碰设备，仅生产或 `?sw=1`）

1. `pixi run dev` → 打开 `http://localhost:5174/app/?sw=1`（`?sw=1` 启用 Service Worker；不加则本地开发无缓存）。
2. 等页面正常渲染（首次加载后几百毫秒，service worker 接管）。
3. DevTools → Network → 勾 **Offline**（或者直接拔网线 / 关 Wi-Fi）。
4. 刷新。页面必须仍然出现：标题、操作块卡片、底部操作栏；展开 **日志** 能看到「内核 … 就绪」。
5. 这时选一个本地镜像仍能生成计划并校验，说明 wasm 是从缓存里来的（WebUSB 与网络无关）。

> 想更接近真实场景：装成 PWA 后**先停掉 `pixi run dev`**，再从桌面图标启动。地址仍然可用是因为
> service worker 在浏览器里拦截了这些请求。
>
> 已经在仓库里自动验证过的部分：`web/app/test/sw.test.mjs` 用假的 Cache Storage 跑 install /
> activate / fetch（含离线、导航回退、错误响应不入缓存）；`web/app/test/pwa.test.mjs` 检查
> `PRECACHE` 里的每一项在磁盘上真实存在、manifest 与图标尺寸一致、app.js 查找的每个元素 id 都在
> `index.html` 里。

## 3. 官方 `.zip` 直读

官方固件包通常是 `RK3588_..._update.zip`，里面是一个 3.8 GiB 的 `update.img`（RKFW 容器）。M4 不再
要求你先解压：

1. **镜像** 面板里选 `.zip`（文件选择器与 `showOpenFilePicker` 都接受 `.zip`）。
2. 页面从**文件尾部**找 EOCD（必要时读 ZIP64 EOCD 记录），解析中央目录，只读几十 KiB。
3. 依次对候选条目解出**前 4 个字节**，第一个以 `RKFW` 开头的条目就是镜像（裸 `RKAF` 只在没有
   RKFW 时兜底）。厂商包里的 `README.txt`、`MiniLoaderAll.bin`、驱动压缩包都会被跳过，页面会列出
   跳过了哪些、为什么。
4. 该条目被包成与 `File` 完全相同的 `{name, size, read(offset,length)}` 对象交给 Go 核心，核心用
   `DecompressionStream('deflate-raw')` **按需**解压：读到哪解到哪，解出来的字节只保留 8 MiB 窗口。

因此：

- **不落地 3.8 GiB**，也不需要 3.8 GiB 的临时空间；峰值内存是窗口大小 + 单次读的缓冲（几 MiB）。
- **计划与 `.img` 完全相同**：同一份镜像字节，喂给同一个 `ufPlan`。计划的每一项、每个目标 LBA、
  每段未覆盖尾部、loader 的 sha256/LDR 构建日期都一致，只有“镜像显示名”不同
  （`demo.zip → Image/update.img`）。
- 只支持 `stored` 与 `deflate` 两种压缩方式（官方包就是 deflate）；`lzma`/`bzip2` 等条目会被跳过并
  在页面里说明，而不是猜着解。
- ZIP64（> 4 GiB 条目/偏移）已支持，中央目录里的 32 位字段被 `0xFFFFFFFF` 占满时走 ZIP64 扩展。
- **不解压整个包就不校验 zip 的 CRC**；镜像自身的 RKAF CRC / 整镜像 MD5 / PARM CRC 由校验阶段负责
  （页面默认做完整校验，策略与本机实测耗时见 [`docs/m4b-ui.md`](m4b-ui.md)）。ZIP 包的完整校验会多一次
  按需解压的成本，取样测速已经包含它。

### 计划对照（怎么自己验一遍）

```bash
# 1) 造一份样张数据：合成 RKFW 镜像 + 包住它的 ZIP64 包（不下载任何厂商 blob）
pixi run sample          # → web/samples/demo-update.img / .zip
pixi run dev             # → http://localhost:5174/app/（离线缓存测试加 ?sw=1）

# 2) 页面里先选 demo-update.img，记下镜像摘要与校验结论里的每一项
#    （items、传输字节、未覆盖尾部）；再选 demo-update.zip，对比同样的字段：
#    两个计划必须逐字段相同，只有“文件:”一行显示包名。
```

自动化的同一件事（用真正的 Go/WASM 核心比较两份计划，不靠肉眼）：

```bash
pixi run test            # web/app/test/uf-zip.test.mjs 里 "a zip package plans exactly like
                         # the .img it contains" 会比较 report/facts/loader 的完整 JSON
```

`web/app/test/uf-zip.test.mjs` 还固定了：逐字节相等、三种 `eraseTail` 下计划一致、
`imageLoader` 取出的 loader sha256 相同、mock 写入结果相同、以及“生成计划只解压了包的一部分”。

## 4. 出错时怎么带着证据来

页面底部 **日志** 卡片里的「导出」给出 NDJSON：把镜像选择与下载、校验逐项结果与耗时、
设备插拔、命令、uf 进度、每一次 USB 传输、zip 统计（读了多少、回退重解几次、峰值缓冲）写成一份文件下载下来。
NDJSON 的形状与 CLI 的 `uf --log` 一致，可以直接贴到 issue 里。

原始传输记录（最近 300 条）、只读信息与错误面板在页面底部 **“高级 / 诊断”** 折叠区；`chrome://device-log`
里的 USB 记录在驱动问题时更有用，见 `docs/webusb-drivers.md`。

## 5. 已知限制

- iOS / iPadOS 上无法写入（没有 WebUSB），安装只提供离线查看。
- 安装后仍是 `standalone` 窗口，**不支持** `file://` 打开本地 zip——文件选择器需要真实用户手势，
  这个没问题，但页面必须来自 https/localhost。
- 3.8 GiB 镜像在低配机器上解压速度受 CPU 限制（单线程 `DecompressionStream`），界面不会因此卡住
  （解压在 worker 里），但选好镜像后的“校验 + 计划”会有几秒到几十秒；页面会先测速并给出预计时间。
- 真机写入仍然按 `docs/uf-write-path.md` 与 stage 8 的验收走；本阶段没有替代真机验证。
