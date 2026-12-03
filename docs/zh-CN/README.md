# LRAP-Portal
[English](../../README.md) | 中文

路由器自带的门户（路由器自带网页）：用户在路由器本机上打开的页面，以及页面背后的后端 `lrapServer`。两者都随固件出厂。设备网络的本地配置都在这里完成（接口、DHCP、Wi-Fi、EasyMesh、客户 VLAN、天线模块、禁止上网的设备），云端能要求执行的少数几项变更也由它来落实。

## 在系统中的位置

一台设备在工厂完成生产（lrap-anchor、lrap-keel、lrap-harbor），之后由云平台（lrap-beacon）通过设备上的 Agent（lrap-buoy）管理。Agent 自己没有配置写入路径：重启、安装固件（始终保留设置）和修改两个 Wi-Fi 网络名称，都通过 `http://127.0.0.1:9080` 交给本门户执行，而且 Agent 只在装有门户的设备上声明这几项能力（capability）（它检查 `/etc/config/lrapServer` 是否存在）。客户 VLAN 在这里配置；云端控制台只做展示。一台设备的完整流程见 lrap-ops 的 [`docs/zh-CN/LIFECYCLE.md`](https://github.com/Roobuck-RnD/lrap-ops/blob/main/docs/zh-CN/LIFECYCLE.md)；固件必须包含的内容（包括本门户）见 lrap-ops 的 [`docs/zh-CN/FIRMWARE.md`](https://github.com/Roobuck-RnD/lrap-ops/blob/main/docs/zh-CN/FIRMWARE.md)。

在路由器上：

- 页面是 `/www` 下的静态文件，由路由器的 uhttpd 提供（80 或 443 端口）。
- `lrapServer` 是一个 procd 服务（`/etc/init.d/lrapServer`），监听 `:9080`。它响应页面发来的 `/api/...` 请求，通过路由器的 ubus（`http://127.0.0.1/ubus`）完成操作。页面总是调用“打开它的那台主机”的 9080 端口（`src/utils/http.ts`），因此在 mesh 组网中，每台 AC 的门户都只和自己的后端通信。
- 账号：`admin` 在门户中拥有全部权限（恢复出厂后密码回到 `admin`）；root 使用每台设备各自的密码，由 Harbor 保管。见 lrap-ops 的 [`docs/zh-CN/OPENWRT-HARDWARE.md`](https://github.com/Roobuck-RnD/lrap-ops/blob/main/docs/zh-CN/OPENWRT-HARDWARE.md)。

## 代码结构

| 路径 | 内容 |
|---|---|
| `src/` | 前端：React 19、TypeScript、Vite 6、Tailwind CSS 4、shadcn/ui 组件（`components.json`、`src/components/ui/`）、zustand 状态（`src/states/`） |
| `src/Pages/` | 每个菜单一个目录：`Statuspages`、`Networkpages`、`MTKpages`（Wi-Fi、EasyMesh）、`Systempages`、`Servicespages`、`Loginpages` |
| `src/utils/http.ts` | 页面如何找到 API（`VITE_API_BASE`，或者当前主机的 9080 端口） |
| `public/`、`index.html` | 静态文件，以及 Vite 构建的入口页面 |
| `backend/` | `lrapServer`，Go 后端（模块名 `lrap`，只用标准库），以及它的测试 |
| `backend/etc/` | 它的 procd 服务（`init.d/lrapServer`）、它的配置（`config/lrapServer`）、`rpcd` 和 `uhttpd` 的配置，首次启动时创建 `admin` 账号的 `uci-defaults/99-lrap-accounts`，在首次启动和每次升级后恢复 OpenWrt 原版防火墙策略（WAN 一侧只为产线限速放行 IPv4 的 SSH，没有专门转发规则的一律不转发）的 `uci-defaults/99-lrap-firewall`，以及让 `/etc/shadow` 只有 root 能读的 `uci-defaults/99-lrap-shadow`（天线模块也要带），以及 `uci-defaults/99-lrap-board`：固件去掉了 SDK 的 `/sbin/boot_times.sh`，它完成其中仍然需要的部分，即主机名、主模块的 WAN 灯，以及把天线模块的射频接口加进 br-lan；另外，如果主模块的 LAN 被留在 eth0 上，它会把 LAN 改回 lan1-lan5（主模块 1.13 到 2.1 的镜像里 `/etc/board.d/02_network` 没有执行权限，用这些镜像首次开机的设备 LAN 不通） |
| `backend/usr/share/rpcd/acl.d/` | 门户的 rpcd 访问规则（4 个文件） |
| `backend/subModule/unauthenticated.json` | 天线子模块的匿名 rpcd 权限，只在 portal 还没在该模块上设置自己的登录账号时有效（见下文） |
| `backend/subModule/lrap-portal.json` | 同样的权限，授给 portal 在天线子模块上的登录账号 `lrap-portal`（2026-12-02 起） |
| `backend/subModule/99-lrap-portal-login` | 天线子模块的首次开机脚本：portal 的登录账号设置好以后，匿名会话只能用来登录 |
| `backend/subModule/99-lrap-client-bridge` | 天线子模块的首次开机脚本：客户网桥（br-lan）不带任何地址，包括 IPv6，子模块丢弃客户 LAN 发给它的包，只能从管理网访问 |
| `mtk_sta_info.go` | 从 MediaTek 驱动读取 Wi-Fi 客户端信息的 Go 小程序；安装为 `/usr/bin/mtk_sta_info` |
| `mtk_mactable_probe.go` | 探测 MediaTek 驱动的终端表（`iwpriv ra0 get_mac_table`） |
| `mt7981.dbdc.b0.dat`、`mt7981.dbdc.b1.dat` | MediaTek MT7981 Wi-Fi 驱动的配置文件 |
| `cgi-bin/` | 早期的 CGI shell 脚本；现在的页面和 `lrapServer` 都不调用它们 |
| `default/default.html` | 跳转到 LuCI（`cgi-bin/luci/`）的页面 |

以下内容不在 git 中（`.gitignore`），但本地检出目录里可能有：`node_modules/`、`dist/`、编译出来的程序（`lrapServer`、`backend/lrapServer`、`mtk_sta_info`、`mtk_mactable_probe`、`*.exe`）、固件镜像和交付包（`firmware/`、`fw-*/`、`LRAPAssets*/`、`LRAPAssests*/`、`*.zip`、`*.bin`），以及 `site.tar`。

## 前置条件

- Node.js 和 npm。Vite 6.3 要求 Node 18、20，或 22 及以上。
- Go 1.25（`backend/go.mod` 中为 `go 1.25.1`）。后端只用标准库，因此不需要设置 `GOPRIVATE`。

路由器是 OpenWrt MT7981 主模块，ARM64 架构。Go 程序以 `CGO_ENABLED=0` 为 `linux/arm64` 构建，交叉编译不需要 C 工具链，也不需要 OpenWrt SDK。

## 前端

```sh
npm ci
npm run lint     # ESLint
npm run build    # tsc -b && vite build: writes dist/
npm run dev      # Vite dev server on port 5173
```

`dist/` 里是 `index.html`、`favicon.svg`、`vite.svg` 和 `assets/`：这些就是放进固件 `/www` 的内容。

用 `npm run dev` 时，页面由你的电脑提供，API 却在路由器上。`VITE_API_BASE` 可以覆盖页面发送 API 请求的地址（`src/utils/http.ts`），另外 `vite.config.ts` 还把 `/api` 代理到 `http://10.10.18.1:9080`。`lrapServer` 只接受 `/etc/config/lrapServer` 中 `cors_origin`（`CORS_ORIGIN`）所指定来源的跨域页面请求；默认值 `*` 表示只接受路由器自己的页面。修改开发用路由器的配置，必须先得到项目负责人的授权（lrap-ops 的 `AGENTS.md`）。

## 后端

在 `backend/` 中为路由器构建 `lrapServer`：

```sh
cd backend
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -o lrapServer .
```

```powershell
cd backend
$env:GOOS='linux'; $env:GOARCH='arm64'; $env:CGO_ENABLED='0'
go build -trimpath -o lrapServer .
```

`mtk_sta_info` 用同样的方法在仓库根目录构建：设置同样的三个变量，执行 `go build -trimpath -o mtk_sta_info mtk_sta_info.go`。

测试（在开发电脑上运行，不需要路由器；约 45 秒）：

```sh
cd backend
go vet .
go test . -count=1
```

`lrapServer` 从环境变量读取设置，这些变量由 `/etc/init.d/lrapServer` 根据 `/etc/config/lrapServer` 填入：`LISTEN_ADDR`（`:9080`）、`UBUS_URL`（`http://127.0.0.1/ubus`）、`CORS_ORIGIN`（`*`），以及 `TLS_CERT_FILE` 和 `TLS_KEY_FILE`（都为空时使用普通 HTTP；两者都设置时提供 HTTPS）。

**禁止上网的设备**（`backend/blocked_clients.go`、`/api/net/blocked-clients`，以及"状态 > 已连接设备"页面上的 Block 和 Allow 按钮）。被禁止的设备仍留在自己所在的网络里：能连 Wi-Fi、能拿到地址、能打开门户、能访问旁边的设备；但主模块不再为它转发任何流量，既出不了 WAN，也进不了客户 VLAN。每台设备对应一条防火墙规则 `lrap_block_<mac>`，它拦住新连接，并且升级时会保留。同一份列表还会写进 `/var/etc/lrap-blocked-clients.fw`，这是一个防火墙 include，它把这些设备放进 `forwarding_rule`，排在 fw3 放行已建立连接的规则之前，所以设备原有的连接也会断开。`/var` 在重启后会被清空，所以程序启动时会重新写这个 include。路由器自己和天线模块的地址、以及发出请求的那台设备自己的地址，都会被拒绝。

本仓库没有 CI workflow（lrap-ops 的 [`docs/zh-CN/CI.md`](https://github.com/Roobuck-RnD/lrap-ops/blob/main/docs/zh-CN/CI.md)）：提交 pull request 之前请自己跑 lint、构建和后端测试。

## 如何进入固件

门户没有版本 tag：固件取的是当前 `main` 分支，交给固件工程师的文件要附上各自的 SHA-256。每个文件放在哪里（lrap-ops 的 [`docs/zh-CN/FIRMWARE.md`](https://github.com/Roobuck-RnD/lrap-ops/blob/main/docs/zh-CN/FIRMWARE.md) 中的“主模块”）：

| 本仓库中的来源 | 在固件中的位置 | 权限 |
|---|---|---|
| `dist/index.html`、`favicon.svg`、`vite.svg`、`dist/assets/*` | `/www/index.html`、`favicon.svg`、`vite.svg`、`/www/assets/*`。`assets/` 要整体替换，不留旧文件；保留 `cgi-bin` 和 `luci-static` | 644 |
| `lrapServer`（按上文构建）、`backend/etc/init.d/lrapServer` | `/usr/sbin/lrapServer/lrapServer`、`/etc/init.d/lrapServer` | 755 |
| `mtk_sta_info`（按上文构建） | `/usr/bin/mtk_sta_info`，主模块和天线子模块上都有 | 755 |
| `backend/etc/uci-defaults/99-lrap-accounts` | `/etc/uci-defaults/99-lrap-accounts` | 755 |
| `backend/etc/uci-defaults/99-lrap-firewall` | `/etc/uci-defaults/99-lrap-firewall` | 755 |
| `backend/etc/uci-defaults/99-lrap-shadow` | `/etc/uci-defaults/99-lrap-shadow`，主模块和天线模块都要放 | 755 |
| `backend/etc/uci-defaults/99-lrap-board` | `/etc/uci-defaults/99-lrap-board`，主模块和天线模块都要放 | 755 |
| `backend/etc/config/lrapServer`、`rpcd`、`uhttpd` | `/etc/config/` | 644 |
| `backend/usr/share/rpcd/acl.d/*.json`（4 个文件） | `/usr/share/rpcd/acl.d/` | 644 |
| `backend/subModule/unauthenticated.json`、`lrap-portal.json` | 天线子模块上的 `/usr/share/rpcd/acl.d/` | 644 |
| `backend/subModule/99-lrap-portal-login` | 天线子模块上的 `/etc/uci-defaults/99-lrap-portal-login` | 755 |
| `backend/subModule/99-lrap-client-bridge` | 天线子模块上的 `/etc/uci-defaults/99-lrap-client-bridge` | 755 |

**portal 如何访问天线子模块**（2026-12-02 起）。通过每个子模块的 rpcd，以 `lrap-portal` 身份登录（`backend/module_auth.go`）。密码是这台设备独有的，由 portal 在第一次需要时生成，存放在 `/etc/lrap-keel/portal/module-key`（只有 root 能读；`/etc/lrap-keel` 在升级和恢复出厂时都会保留）。从没接触过 portal 的子模块（新的，或者自己恢复出厂后）仍然接受匿名调用，所以 portal 在第一次连接时为它设置好登录账号，并关闭匿名访问：此后它的匿名会话只能用来登录，主模块上除了 portal（root）以外，谁都不能操作子模块。在此之前，主模块上的任何账号都可以，包括客户的低权限远程 SSH。调用方仍然把 `AnonSID` 传给 `ubusCallJSONAt`；如果地址在管理网段内，它会被换成该子模块的会话。一台设备的 portal 密钥和它的子模块登录账号是配套的：被另一台设备设置过的子模块会拒绝这台设备，直到该子模块恢复出厂。

**所有模块同一个 Wi-Fi 网络**（2026-12-02 起）。保存 Wi-Fi 时，以及设置出厂 Wi-Fi 时，portal 会把同样的名称和密码写到主模块和每个天线子模块上。错过了这一步的子模块（单独恢复过出厂，或者换上的新子模块）开机后用的是固件首次开机给的 Wi-Fi：名称是它自己的，密码是 `12345678`，因为这台设备自己的 Wi-Fi 密码只保存在主模块上。所以从启动后第三分钟起，portal 每分钟把每个能连上的子模块和主模块比较一次，名称或密码不同的，就改成主模块的；子模块自己的信道、频宽和功率保持不变（`backend/module_wifi_sync.go`）。正在应用保存、由 Mesh 管理 Wi-Fi，或者出厂 Wi-Fi 还没设置时，都不做。只要射频上用的还是镜像里的名称，或者固件首次开机给的名称（`RoobuckAC2.4_`/`RoobuckAC5.8_` 或 `MT7981_2.4_`/`MT7981_5.8_`，后接 ra0 MAC 的最后六位十六进制），就算出厂 Wi-Fi 还没设置（`backend/wifi_defaults.go`）。网口一有信号，portal 就会观察它十轮接管扫描，即使子模块看起来已经在线也不例外。这样，一开始有应答、随后又掉出管理网段的子模块（自己恢复出厂后重建网络时就出现过）仍会被接管，而不是在它第一次应答时就被放弃（`backend/antenna_management_vlan.go`）。

之后，固件版本只通过云平台的发布存储桶、由客户自己发起的分批升级（rollout）到达客户手中（lrap-ops 的 `Publish-Firmware.ps1`；[`docs/zh-CN/CLOUD.md`](https://github.com/Roobuck-RnD/lrap-ops/blob/main/docs/zh-CN/CLOUD.md) 中的“固件版本（S3）”）。

## Vite 模板说明

前端最初是从 Vite 的 React + TypeScript 模板起步的。以下是模板自带的说明：

这个模板提供了一个最小化的配置，让 React 在 Vite 中运行，支持 HMR，并带有一些 ESLint 规则。

目前有两个官方插件可用：

- [@vitejs/plugin-react](https://github.com/vitejs/vite-plugin-react/blob/main/packages/plugin-react) 使用 [Babel](https://babeljs.io/) 实现 Fast Refresh
- [@vitejs/plugin-react-swc](https://github.com/vitejs/vite-plugin-react/blob/main/packages/plugin-react-swc) 使用 [SWC](https://swc.rs/) 实现 Fast Refresh

### 扩展 ESLint 配置

如果是开发正式上线的应用，建议更新配置，启用带类型检查的 lint 规则：

```js
export default tseslint.config({
  extends: [
    // Remove ...tseslint.configs.recommended and replace with this
    ...tseslint.configs.recommendedTypeChecked,
    // Alternatively, use this for stricter rules
    ...tseslint.configs.strictTypeChecked,
    // Optionally, add this for stylistic rules
    ...tseslint.configs.stylisticTypeChecked
  ],
  languageOptions: {
    // other options...
    parserOptions: {
      project: ['./tsconfig.node.json', './tsconfig.app.json'],
      tsconfigRootDir: import.meta.dirname
    }
  }
})
```

还可以安装 [eslint-plugin-react-x](https://github.com/Rel1cx/eslint-react/tree/main/packages/plugins/eslint-plugin-react-x) 和 [eslint-plugin-react-dom](https://github.com/Rel1cx/eslint-react/tree/main/packages/plugins/eslint-plugin-react-dom)，获得针对 React 的 lint 规则：

```js
// eslint.config.js
import reactX from 'eslint-plugin-react-x'
import reactDom from 'eslint-plugin-react-dom'

export default tseslint.config({
  plugins: {
    // Add the react-x and react-dom plugins
    'react-x': reactX,
    'react-dom': reactDom
  },
  rules: {
    // other rules...
    // Enable its recommended typescript rules
    ...reactX.configs['recommended-typescript'].rules,
    ...reactDom.configs.recommended.rules
  }
})
```
