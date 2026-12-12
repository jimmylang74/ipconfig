# ipconfig 设计文档

## 1. 目标与范围

`ipconfig` 是一个用 Go 编写的单二进制 Linux 网络工具，目标是在不依赖特定发行版/网络管理器的情况下：

1. **显示**当前网络的 IP、默认网关、DNS、DNS 管理器，以及这些配置是 **DHCP 获取** 还是 **静态/手动配置**。
2. **设置** IP 地址、默认网关、DNS。可以只设置其中任意一项，也可以同时设置任意多项。

设计目标：

- 纯 Go、无 CGO，可交叉编译为 Linux `amd64` / `arm64`
- 尽量兼容 Ubuntu、OpenWRT、Android 和一般 Linux 发行版
- 不引入第三方 Go 依赖
- 优先使用系统现有命令（`ip`、`resolvectl`、`nmcli`、`uci`），命令不可用时回退到 `/proc` 或配置文件
- 修改操作前统一检查权限，避免执行到一半才失败

## 2. 总体架构

当前实现集中在 `main.go`，分为两个入口模式：

```text
main()
  ├─ parseSetArgs()
  │    ├─ 没有设置参数  ──> 显示模式：采集信息 -> printReport()
  │    └─ 有设置参数    ──> 设置模式：applySetConfig()
  │
  └─ 公共能力
       ├─ 执行命令：runCmd()
       ├─ OS 识别：detectOS() / isAndroid() / isOpenWrt()
       ├─ 地址/路由工具：normalizeCIDR()、defaultRouteMap()
       └─ DHCP 检测：collectDHCPLeases()、collectSourceHints()
```

设计取舍：

- **单文件**：部署简单，适合小工具和嵌入式环境。
- **标准库优先**：只使用 Go 标准库，外部能力通过执行系统命令或读取文件获得。
- **证据驱动**：DHCP/静态来源不是猜测，而是基于租约文件、管理器配置或内核地址标记给出结论；无法确认时显示 `unknown`。

## 3. 显示模式

### 3.1 系统识别

按以下顺序判断：

1. Android：`getprop ro.build.version.release` 或 `/system/build.prop`
2. OpenWrt：`/etc/openwrt_release`
3. 通用 Linux：`/etc/os-release`

### 3.2 网卡与 IP

使用 Go 标准库 `net.Interfaces()` 获取网卡、状态和地址，不依赖 `ip` 命令。

- IPv4 / IPv6 地址都会显示
- 网卡按“是否 UP 且非 loopback”优先排序
- 即使没有 `ip` 命令也能工作

### 3.3 默认网关

采集顺序：

1. `ip route show default` / `ip -6 route show default`
2. 回退读取 `/proc/net/route`（IPv4）和 `/proc/net/ipv6_route`（IPv6）

`/proc/net/route` 是 Linux 内核 procfs 的通用接口，不是 Ubuntu 特有；适合在无 `ip` 命令的精简环境中回退。

### 3.4 DNS

DNS 没有通用的 `/proc` 文件，因此采用多来源推断：

1. 读取 `/etc/resolv.conf`，包含软链接目标、`nameserver`、`search`、`options`
2. 如果 `systemd-resolved` 处于 active：
   - 使用 `resolvectl status` / `resolvectl dns` 获取当前和上游 DNS
3. 如果 `resolv.conf` 只指向本地 stub（如 `127.0.0.53`、`127.0.0.1`）：
   - 尝试读取 `/run/systemd/resolve/resolv.conf`
   - 尝试 OpenWrt 的 `/tmp/resolv.conf.d/resolv.conf.auto`
4. Android：
   - 回退读取 `getprop net.dns*`
5. 报告中的 `DNS Servers (effective)` 会标注每一条 DNS 的来源

### 3.5 DHCP / 配置来源

显示模式新增 `Configuration Source (DHCP/Static)`，按网卡和地址族分别说明：

```text
lan0 (IPv4) : IP=DHCP, Gateway=DHCP, DNS=DHCP  [证据]
lan0 (IPv6) : IP=SLAAC/RA, Gateway=unknown, DNS=unknown (RA/DHCPv6)
```

状态可能包括：

- `DHCP`：有明确 DHCP 证据，且当前值与租约匹配
- `DHCP lease (current address differs)`：存在租约，但当前地址已被修改
- `overridden (DHCP: x.x.x.x)`：租约提供了该值，但当前实际值不同
- `static` / `manual`：管理器配置明确为静态/手动
- `SLAAC/RA`：IPv6 地址带 `dynamic` 标记且没有 DHCPv6 租约
- `unknown`：没有足够证据

检测来源与优先级：

| 环境 | 证据来源 | 说明 |
| --- | --- | --- |
| systemd-networkd | `/run/systemd/netif/leases/<ifindex>` | 解析 `ADDRESS`、`ROUTER`、`DNS`、`SERVER_ADDRESS` |
| NetworkManager | `/var/lib/NetworkManager/*.lease`、`nmcli` | 租约优先；无租约时看 `ipv4.method` / `ipv6.method` |
| OpenWrt | `/etc/config/network` | 根据 `proto=dhcp/static/dhcpv6` 判断 |
| ifupdown | `/etc/network/interfaces` | 根据 `inet dhcp` / `inet static` 判断 |
| Android | `getprop dhcp.<iface>.*` | 解析 DHCP 属性 |
| dhcpcd | `/var/lib/dhcpcd/*.lease` | 解析 `ip_address`、`routers`、`domain_name_servers` |
| dhclient | `/var/lib/dhcp/*.leases` | 解析 ISC lease 块 |

匹配逻辑：

- **IP**：比较租约地址与当前网卡地址
- **网关**：比较租约 `ROUTER` 与当前默认路由网关
- **DNS**：比较租约 DNS 与当前实际生效 DNS（`resolv.conf` + `resolvectl` 结果）
- 只有至少一个 DNS 匹配时标记为 `DHCP`，否则标记为 `overridden`

IPv6 特殊处理：

- 有 DHCPv6 租约时按租约判断
- 没有 DHCPv6 租约但有全局 IPv6 地址且带 `dynamic` 标记时，标记为 `SLAAC/RA`
- IPv6 DNS 可能来自 RA 或 DHCPv6，无法区分时显示 `unknown (RA/DHCPv6)`

## 4. 设置模式

### 4.1 参数设计

| 参数 | 必填 | 说明 |
| --- | --- | --- |
| `-ip` | 否 | 设置 IP 地址，可带前缀 |
| `-gw` | 否 | 设置默认网关 |
| `-dns` | 否 | 设置 DNS，多个用逗号或空格分隔 |
| `-iface` | 否 | 指定网卡；默认自动检测默认路由网卡 |
| `-flush` | 否 | 设置 IP 前清空该网卡同族全局地址 |
| `-dhcp` | 否 | 通过 DHCP 获取 IP、网关、DNS；失败则回退到设置前的值（与 `-ip/-gw/-dns` 互斥） |

组合规则：

- `-ip`、`-gw`、`-dns` 可以任意组合，个数为 1~3 个
- 参数顺序无关
- 至少指定一个
- `-iface` 可以配合任意设置项使用
- `-flush` 只能与 `-ip` 一起使用
- 未指定 `-iface` 时：
  - `-ip` 使用默认路由所在网卡（因为 IP 必须落到单个网卡）
  - `-dhcp` 使用默认路由所在网卡
  - `-gw` 是系统级默认路由，只能有一个生效所有者：优先选择与网关同网段的网卡（最长前缀匹配），否则使用默认路由网卡；随后清除其他可用网卡的默认路由，并抑制它们的 DHCP/RA 默认路由
  - `-dns` 应用到所有可用网卡（UP、非 loopback、非明显虚拟网卡、且至少有一个地址）
  - 如果 `-ip` 与 `-gw` 同时指定但未指定 `-iface`，二者使用同一块网卡，避免 IP 与网关落到不同链路

### 4.2 执行流程

```text
parseSetArgs()
  ├─ 解析参数、校验 DNS 格式
  └─ 判断是否进入设置模式
       ↓
applySetConfig()
  ├─ 1. 检查 euid == 0
  ├─ 2. 确定目标网卡：
  │     - 指定 -iface 时使用该网卡
  │     - 未指定时，IP/DHCP 使用默认路由网卡
  │     - 未指定时，网关选择与网关同网段的网卡（否则默认路由网卡），DNS 使用所有可用网卡
  ├─ 3. 校验网卡存在、IP/网关格式
  ├─ 4. 预检查 DNS 设置能力（避免部分修改）
  ├─ 5. 迁移旧版 ipconfig 生成的 netplan 覆盖（如存在，保留备份）
  ├─ 6. 持久化：按网卡的实际管理者（networkd/NetworkManager/OpenWrt）写入
  │        DNS/网关覆盖并重载（-dhcp 时先移除这些覆盖；必须在设置 IP 之前完成）
  ├─ 7. 设置 IP     （如指定）
  ├─ 8. 设置网关   （如指定，只落到选定网卡；未指定 -iface 时清理其他默认路由）
  ├─ 9. 设置 DNS    （如指定，逐个目标网卡；同时应用运行时 resolvectl）
  └─ 10. 输出每项结果和 DNS 生效方式
```

### 4.3 权限模型

- 设置模式要求 `euid == 0`
- 非 root 时在 **任何修改之前** 返回权限错误，并给出 `sudo` 示例
- Android 上提示先 `su`
- 即使某些系统允许通过 polkit 授权 `resolvectl`/`nmcli`，本工具仍统一要求 root，避免权限不一致导致部分成功、部分失败

### 4.4 设置 IP

处理步骤：

1. 校验 IP
2. 如果带前缀，直接使用
3. 如果不带前缀：
   - 优先沿用该网卡当前同族地址的前缀
   - 无法推断时，IPv4 使用 `/24`，IPv6 使用 `/64`
4. 如指定 `-flush`，先执行：
   ```bash
   ip -4 addr flush dev <iface> scope global
   ```
   或 IPv6 对应命令
5. 执行：
   ```bash
   ip link set dev <iface> up
   ip addr replace <ip/prefix> dev <iface>
   ```

设计说明：

- 默认使用 `ip addr replace`，不清空网卡上的其他地址，避免意外中断
- `-flush` 是显式可选操作，因为清空地址可能导致当前 SSH/远程连接中断
- 支持 IPv4 和 IPv6

### 4.5 设置网关

根据网关地址族执行：

```bash
ip route replace default via <gw> dev <iface> onlink
ip -6 route replace default via <gw> dev <iface> onlink
```

- IPv4/IPv6 自动判断
- `-gw` 未指定 `-iface` 时只作用于一块选定网卡：先按“网关所在网段的最长前缀匹配”选择，找不到时退回默认路由网卡
- 覆盖网卡原有默认路由后再添加新路由，避免 DHCP/旧静态路由与新网关并存；未指定 `-iface` 时同时清理其他可用网卡的默认路由
- `onlink` 允许在链路地址/路由尚未完全恢复（例如 manager 正在 reconfigure）时安装默认路由
- 如果无法确定网卡，返回错误并提示使用 `-iface`；IPv6 链路本地网关通常需要显式 `-iface`

当网卡由 **systemd-networkd** 管理时，除运行时 `ip route` 外还会写入持久 drop-in `90-ipconfig-gw.conf`：

- IPv4 网关：关闭 DHCPv4 下发路由，并添加默认路由
  ```ini
  [DHCPv4]
  UseRoutes=false

  [Route]
  Destination=0.0.0.0/0
  Gateway=<gw>
  GatewayOnLink=true
  ```
- IPv6 网关：关闭 RA 下发默认网关（保留 RA 前缀路由），并添加默认路由
  ```ini
  [IPv6AcceptRA]
  UseGateway=false

  [Route]
  Destination=::/0
  Gateway=<gw>
  GatewayOnLink=true
  ```
- 不写 `Metric=`，使用内核默认优先级（0），避免像旧实现那样使用 `100+ifindex` 被已有静态默认路由（如 netplan 的 metric 100）压过
- 其他参与主机默认路由的 networkd 网卡写入 `90-ipconfig-noroute.conf`（仅 `UseRoutes=false` / `UseGateway=false`），保证设置后的网关是唯一生效默认网关

随后 `networkctl reload` + `networkctl reconfigure <iface>`，并轮询 `networkctl status` 等待 networkd 完成配置后再调整运行时路由，避免异步重配与 `ip route` 互相覆盖。持久化步骤在设置 IP 之前执行，防止 `reconfigure` 把刚设置的 IP 覆盖掉。

当网卡由 **NetworkManager** 管理时，使用连接配置持久化网关：

```bash
nmcli connection modify <con> ipv4.gateway <gw> ipv4.ignore-auto-routes yes
nmcli connection modify <con> ipv6.gateway <gw> ipv6.ignore-auto-routes yes
nmcli connection up <con>
```

`ignore-auto-routes yes` 阻止 DHCP/RA 再次安装默认路由；连接名和改动项记录在 `/var/lib/ipconfig/nm-<iface>`，供 `-dhcp` 精确回退。

当系统是 **OpenWrt** 时，通过 UCI 持久化：

- 静态接口：写 `network.<section>.gateway`（IPv4）或 `ip6gw`（IPv6）
- DHCP/DHCPv6 接口：设置 `defaultroute=0` 阻止 netifd 安装租约默认路由，并新增命名路由段
  ```bash
  uci set network.ipconfig_gw4=route
  uci set network.ipconfig_gw4.interface=<section>
  uci set network.ipconfig_gw4.target=0.0.0.0/0
  uci set network.ipconfig_gw4.gateway=<gw>
  uci set network.ipconfig_gw4.metric=100
  ```

  修改前的 `gateway`/`ip6gw`/`defaultroute` 会记录在 `ipconfig_prev_*` 选项中，`-dhcp` 时恢复。

当主机级默认网关移动到另一块网卡时，旧网卡上由 ipconfig 写入的 NetworkManager 网关字段或 OpenWrt `ipconfig_gw` 覆盖也会被撤回（DNS 覆盖保留），避免旧网卡继续持有静态默认路由。

早期原型生成的 `/etc/netplan/99-lan-gateway.yaml` 会在设置/`-dhcp` 时按内容特征识别并移除，备份为 `.ipconfig.bak`，然后执行 `netplan generate` 刷新 `/run/systemd/network`。

### 4.6 设置 DNS

DNS 设置按“谁实际管理该网卡”选择后端，优先级如下。未指定 `-iface` 时，DNS 会应用到所有可用网卡；不使用网卡维度的 `/etc/resolv.conf` 回退只执行一次：

1. **Android**
   - DNS 由系统 `netd`/系统设置管理，命令行无法可靠修改
   - 返回明确错误，提示通过系统设置修改
2. **OpenWrt + uci**
   ```bash
   uci set network.<section>.peerdns=0
   uci -q delete network.<section>.dns
   uci add_list network.<section>.dns=<dns>
   uci commit network
   /etc/init.d/network reload
   /etc/init.d/dnsmasq restart
   ```
   - 可持久化到 `/etc/config/network`
   - 会自动把 Linux 网卡名映射到 OpenWrt UCI 接口段
3. **systemd-networkd + systemd-resolved（持久化）**
   - 找到网卡当前使用的 `.network` 文件（`networkctl status <iface>` 的 `Network File:`），在 `/etc/systemd/network/<name>.network.d/` 写入 `90-ipconfig-dns.conf`：
     ```ini
     [Network]
     DNS=
     DNS=<dns...>

     [DHCPv4]
     UseDNS=false

     [DHCPv6]
     UseDNS=false

     [IPv6AcceptRA]
     UseDNS=false
     ```
   - `networkctl reload`
   - `networkctl reconfigure <iface>`，让 networkd 立即按新配置重配网卡
   - 这样 DHCP 续租或 IPv6 RA 不会再把运行时的 DNS 改回 DHCP 下发的值；重启后仍然生效
   - 若 systemd-resolved 同时运行，还会执行 `resolvectl dns <iface> <dns...>` + `flush-caches` 立即刷新运行时状态
4. **NetworkManager + nmcli（即使 systemd-resolved 同时存在）**
   - 修改连接配置：`ipv4.dns` / `ipv6.dns`
   - 设置 `ignore-auto-dns yes`
   - 重新激活连接
   - 改动项记录在 `/var/lib/ipconfig/nm-<iface>`，供 `-dhcp` 回退
5. **仅 systemd-resolved + resolvectl**
   ```bash
   resolvectl dns <iface> <dns...>
   resolvectl flush-caches
   ```
   - 没有 systemd-networkd 或 NetworkManager 管理该网卡时使用；通常只对当前运行状态生效，重启或网络重新配置后可能恢复
   - 未指定 `-iface` 且没有可用网卡时使用全局 `resolvectl dns <dns...>`
6. **通用回退：重写 `/etc/resolv.conf`**
   - 保留原文件中的 `search` / `options` 等非 `nameserver` 行
   - 备份原文件为 `/etc/resolv.conf.ipconfig.bak`

为了避免“IP 设置成功、DNS 才报不支持”的部分修改，`applySetConfig()` 在设置 IP/网关前会先做 DNS 预检查：

- Android：直接报错
- OpenWrt：检查是否存在对应 UCI 接口段
- NetworkManager：检查是否能确定对应连接
- 其他环境：允许进入 `/etc/resolv.conf` 回退

### 4.7 DHCP 获取（`-dhcp`）

当用户传入 `-dhcp` 时：

- 与 `-ip/-gw/-dns` 互斥（参数解析阶段拒绝）
- 先移除 ipconfig 写入的持久覆盖：
  - systemd-networkd：删除 `90-ipconfig-*.conf`；即使 networkd 当前未运行也会删除，避免服务下次启动后旧配置复活
  - NetworkManager：仅恢复记录在 `/var/lib/ipconfig/` 中的连接，切回 DHCP 并清除 ipconfig 写入的静态 DNS/网关
  - OpenWrt：恢复 `dns`/`peerdns`/`gateway`/`ip6gw`/`defaultroute` 等被修改的选项
- 未指定 `-iface` 时会扫描所有可用网卡，并额外清理残留的 `90-ipconfig-*.conf`
- 若网卡由 **systemd-networkd** 管理，使用 `networkctl reconfigure <iface>` 由 networkd 重新获取 DHCP，不再启动第二个 DHCP 客户端
- 否则程序尝试调用常见 DHCP 客户端获取 IP/网关/DNS（例如 `udhcpc`、`dhclient -1`、`dhcpcd`），具体取决于系统可用命令：
  - `dhclient` 使用 `-1` 只尝试一次，避免留下后台进程
  - `dhcpcd` 若已有守护进程则用 `-n` 触发重绑定；若没有，则用 `-p -w` 获取租约后再用 `-x` 退出，避免残留后台守护进程
- 若 DHCP 获取失败，会返回错误，并尽量保持设置前的配置（不保证所有管理器场景下都能“回滚”，但不会在成功后再改回旧值；实现上采用“先尝试 DHCP”并在失败时报错退出）
- 成功后输出：`已通过 DHCP 获取配置 (网卡 <iface>)`

## 5. 安全性与可靠性

- **避免命令注入**：所有外部命令通过 `exec.Command(name, args...)` 执行，不经过 shell 拼接
- **先校验后修改**：IP、网关、DNS 格式和网卡存在性在修改前校验
- **DNS 预检查**：避免不支持 DNS 修改的环境出现部分修改
- **权限前置**：非 root 直接失败，不执行任何修改
- **resolv.conf 备份**：回退写入前保留 `.ipconfig.bak`
- **谨慎清空地址**：`-flush` 必须显式指定，默认只做 `addr replace`
- **证据驱动报告**：无法确认 DHCP 时显示 `unknown`，不把静态配置误报为 DHCP

## 6. 构建与发布

```bash
# 本机
go build -o ipconfig .

# 交叉编译
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o ipconfig-linux-amd64 .
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o ipconfig-linux-arm64 .
```

- `.gitignore` 排除构建产物，源代码和文档进入 Git
- 当前版本标签：`v1.0.5`

## 7. 扩展点

后续如需扩展，可以考虑：

- 增加 `-netmask` / `-prefix` 显式参数，避免依赖前缀推断
- 增加 `-dry-run`，只打印将执行的命令
- 增加 `-persist` / `-runtime` 区分临时与持久化
- 增加 DHCPv6 租约解析
- 增加 netplan YAML 的静态/DHCP 配置解析
- 增加单元测试：
  - `normalizeCIDR()` 前缀推断
  - UCI 配置解析
  - DHCP 租约解析
  - source 状态匹配逻辑

## 8. 已知限制

- **Android**：DNS 修改不作为支持能力；IP/网关依赖 root 和系统自带的 `ip` 命令
- **systemd-resolved**：只有在没有 systemd-networkd / NetworkManager 管理网卡时才是纯运行时修改，重启后可能恢复；其他场景会写入持久配置
- **systemd-networkd drop-in**：写入 `/etc/systemd/network/<name>.network.d/`，依赖 `networkctl` 与 `systemd-networkd`；`networkctl reconfigure` 可能造成短暂的网络中断
- **NetworkManager**：持久化需要重新激活连接（`nmcli connection up`），可能造成短暂断网；网关使用 `ipv4.gateway`/`ipv6.gateway` 时需要连接本身有地址，若连接完全由外部脚本管理则仍以运行时 `ip route` 为准。`-dhcp` 的精确回退依赖 `/var/lib/ipconfig/` 中的记录，该目录被清理后只能按连接名尽力恢复
- **OpenWrt**：UCI 接口段与 Linux 网卡名通过 `device` / `ifname` 匹配；特殊 DSA/PPPoE 配置可能需要显式 `-iface`。DHCP 接口的网关覆盖通过关闭 `defaultroute` 并新增默认路由实现，若用户同时有自定义路由策略需自行调整 `metric`
- **残留 DHCP 客户端**：如果系统上已有其他 DHCP 客户端（例如之前手动启动的 `dhcpcd`）在运行，它仍可能通过 `resolvconf` 覆盖 DNS；`ipconfig` 不会再主动留下这类后台进程
- **DHCP 判断**：依赖租约文件可读性；非 root 时部分 NetworkManager 租约可能不可读，此时会回退到 `nmcli` 或显示 `unknown`
- **多条默认路由**：ipconfig 设置主机级网关时会清理自己和其他可用网卡的默认路由，并抑制 networkd 网卡的 DHCP/RA 默认路由；但 VPN、策略路由或用户自行配置的静态路由仍可能同时存在，报告会如实列出。DHCP 匹配按网卡分别进行，同一网卡只取第一条默认网关
- **IPv6 DNS 来源**：RA 与 DHCPv6 提供的 DNS 在部分系统上无法区分，因此标记为未知来源
