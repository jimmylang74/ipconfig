# ipconfig

一个用 Go 编写的小工具，用于在 Linux 系统上自动探测当前网络环境，并输出综合报告（IP、网关、DNS、DNS 管理器等）。

适用场景：当你不确定系统使用的是 `systemd-networkd`、`NetworkManager`、`systemd-resolved`、`dnsmasq` 还是 OpenWrt/Android 的机制时，可以直接运行它查看当前实际网络信息。

## 功能

- 自动识别系统类型（Ubuntu/Debian 等基于 `/etc/os-release` 的发行版、OpenWrt、Android）
- 输出网卡与 IP 地址（IPv4/IPv6）
- 输出默认网关（IPv4/IPv6）
- 输出 DNS 信息：
  - `/etc/resolv.conf`（含软链接目标、nameserver/search/options）
  - 检测 DNS 管理器（如 `systemd-resolved`、`dnsmasq`、`unbound`、OpenWrt/Android 常见方式）
  - 尽量给出“实际生效的上游 DNS”
- 输出 IP / 网关 / DNS 的配置来源：是否通过 **DHCP** 获取（或静态/手动、SLAAC/RA、未知）
- 输出网络管理器线索（`systemd-networkd`、`NetworkManager`、`netifd`、`netplan`、`ifupdown`、DHCP 客户端进程等）
- 支持通过参数设置 IP 地址、默认网关、DNS（可只设置其中一项或多项）

## 探测策略（简要）

- **IP**：使用 Go 标准库 `net.Interfaces()`（不依赖 `ip` 命令）
- **网关**：
  1. 优先执行 `ip route show default` / `ip -6 route show default`
  2. 回退读取 `/proc/net/route`（IPv4）和 `/proc/net/ipv6_route`（IPv6）
- **DNS**：
  1. 读取 `/etc/resolv.conf`
  2. 若 `systemd-resolved` 处于活动状态，优先从 `resolvectl status` / `resolvectl dns` 提取当前/上游 DNS
  3. 若 `/etc/resolv.conf` 只指向本地 stub（如 `127.0.0.53` / `127.0.0.1`），尝试读取常见上游文件（如 `/run/systemd/resolve/resolv.conf`、OpenWrt 的 `/tmp/resolv.conf.d/resolv.conf.auto`）
  4. Android 环境下回退读取 `getprop net.dns*`

> 说明：Linux 上没有通用的 `/proc` DNS 文件可直接读取；`/proc/net/route` 是 Linux 内核 procfs 提供的 IPv4 路由表接口（非 Ubuntu 特有），可作为无 `ip` 命令时的回退方案。

### DHCP / 配置来源

报告中的 `Configuration Source (DHCP/Static)` 会逐个网卡说明 IP、网关、DNS 是 **DHCP** 获取还是静态/手动配置：

- **systemd-networkd**：读取 `/run/systemd/netif/leases/<ifindex>` 的 DHCP 租约，并与当前地址、默认网关、实际 DNS 对比
- **NetworkManager**：读取租约文件，或通过 `nmcli` 的连接 `ipv4.method` / `ipv6.method` 判断
- **OpenWrt**：解析 `/etc/config/network` 的 `proto`（`dhcp` / `static` / `dhcpv6` 等）
- **ifupdown**：解析 `/etc/network/interfaces` 中的 `inet dhcp` / `inet static`
- **Android**：读取 `getprop dhcp.<iface>.*`
- **通用回退**：读取 `dhclient` / `dhcpcd` 租约文件
- **IPv6**：无 DHCPv6 租约时，通过地址的 `dynamic` 标记识别 SLAAC/RA

无法确定时会标记为 `unknown`，不会臆测为 DHCP。

## 构建

需要 Go（本项目 `go.mod` 使用 Go 1.22）。

```bash
cd ~/code/ipconfig
go build -o ipconfig .
```

### 交叉编译（Linux amd64 / arm64）

```bash
cd ~/code/ipconfig
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o ipconfig-linux-amd64 .
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o ipconfig-linux-arm64 .
```

## 安装

### 当前用户安装（无需 root）

```bash
mkdir -p ~/.local/bin
cp -f ./ipconfig ~/.local/bin/ipconfig
chmod +x ~/.local/bin/ipconfig
```

确保 `~/.local/bin` 在 `PATH` 中。

### 系统级安装（需要 root）

```bash
sudo install -m 0755 ./ipconfig /usr/local/bin/ipconfig
```

## 运行

### 显示当前网络信息（不需要 root）

```bash
ipconfig
```

### 设置 IP / 网关 / DNS（需要 root）

可通过以下参数设置：`-ip`、`-gw`、`-dns`（可任意组合，1~3 项），或使用 `-dhcp` 让 IP/网关/DNS 从 DHCP 获取。

- `-ip`、`-gw`、`-dns` 参数顺序无关；至少要指定 `-ip`、`-gw`、`-dns` 或 `-dhcp` 中的一项
- `-dhcp` 不能与 `-ip`、`-gw`、`-dns` 同时使用
- `-iface` 和 `-flush` 是可选修饰项，不能单独使用
- 未指定 `-iface` 时，`-ip` 使用默认路由网卡；`-gw` 会自动选择与网关同网段的网卡，并移除其他网卡的默认路由（默认网关是系统级路由，只能有一个生效所有者）；`-dns` / `-dhcp` 会应用到所有可用网卡，而不是只作用于第一块网卡
- 支持简写 `-gw -dns <同一个IP>`，同时将网关和 DNS 设为同一个地址

```bash
# 只设置 IP（不带前缀时沿用该网卡当前前缀；无法推断则 IPv4 用 /24、IPv6 用 /64）
sudo ipconfig -ip 192.168.10.50/24

# 只设置网关（未指定 -iface 时自动选择与网关同网段的网卡，并清理其他默认路由）
sudo ipconfig -gw 192.168.10.1

# 只设置 DNS（多个用逗号或空格分隔；未指定 -iface 时应用到所有可用网卡）
sudo ipconfig -dns 8.8.8.8,1.1.1.1

# 同时把网关和 DNS 设为同一个地址（简写）
sudo ipconfig -gw -dns 192.168.10.3

# 设置其中两项：IP + 网关
sudo ipconfig -ip 192.168.10.50/24 -gw 192.168.10.1

# 设置其中两项：IP + DNS
sudo ipconfig -ip 192.168.10.50/24 -dns 8.8.8.8,1.1.1.1

# 同时设置 IP、网关、DNS（顺序任意）
sudo ipconfig -ip 192.168.10.50/24 -gw 192.168.10.1 -dns 8.8.8.8,1.1.1.1

# 指定网卡（默认自动检测默认路由网卡）
sudo ipconfig -iface eth0 -ip 192.168.10.50/24

# 从 DHCP 获取 IP、网关、DNS；若 DHCP 失败，将回退到设置前的值
# 未指定 -iface 时会对所有可用网卡分别执行 DHCP
sudo ipconfig -dhcp
sudo ipconfig -iface eth0 -dhcp
```

常用选项：

| 选项 | 说明 |
| --- | --- |
| `-ip` | 设置 IP 地址，可带前缀 |
| `-gw` | 设置默认网关（IPv4 / IPv6）；未指定 `-iface` 时自动选择与网关同网段的网卡，并确保只有一个生效默认路由 |
| `-dns` | 设置 DNS，多个用逗号或空格分隔；未指定 `-iface` 时应用到所有可用网卡 |
| `-dhcp` | 通过 DHCP 获取 IP、网关和 DNS；DHCP 失败时回退到设置前的值；未指定 `-iface` 时对所有可用网卡分别执行 |
| `-iface` | 指定网卡；未指定时 `-ip`/`-gw` 使用默认路由网卡或网关所在网卡，`-dns`/`-dhcp` 应用于所有可用网卡 |
| `-flush` | 设置 IP 前清空该网卡同族全局地址（谨慎，可能中断连接） |

设置时的 DNS / 网关生效方式（按“谁实际管理该网卡”选择后端，而不是只看哪个解析器在运行）：

- **systemd-networkd（含 systemd-resolved）**：会写入对应 `.network` 文件的 drop-in：
  - DNS：`90-ipconfig-dns.conf`，设置 `[Network] DNS=...` 并关闭 DHCPv4 / DHCPv6 / IPv6 RA 下发的 DNS（`UseDNS=false`）
  - 网关：`90-ipconfig-gw.conf`，关闭 DHCP/RA 下发的默认路由，并添加静态 `[Route]`（不写 `Metric=`，使用内核默认优先级，避免被旧静态路由压过）
  - 非网关网卡：`90-ipconfig-noroute.conf`，仅关闭这些网卡 DHCP/RA 下发的默认路由，确保设置后的网关是唯一生效默认网关

  随后执行 `networkctl reload` + `networkctl reconfigure <iface>`，并等待 networkd 完成配置后再调整运行时路由，避免异步重配与 `ip route` 互相覆盖。配置可持久化，DHCP/RA 不会再在几秒后把 DNS 或网关改回去。

  > 注意：`-gw` 会关闭 DHCPv4 下发的路由（包括 classless static routes）并改用设置的默认网关；`networkctl reconfigure` 也可能让之前仅通过运行时设置的 IP 失效，建议把 `-ip` 与 `-dns`/`-gw` 放在同一次命令中执行。
  > 早期版本可能生成过 `/etc/netplan/99-lan-gateway.yaml`。新版本在设置或 `-dhcp` 时会识别该文件的特征，自动移除并保留备份 `/etc/netplan/99-lan-gateway.yaml.ipconfig.bak`，避免旧静态网关与 DNS 一直重复出现。
- **NetworkManager（即使 systemd-resolved 同时存在）**：优先通过 `nmcli` 修改连接配置并重新激活：
  - DNS：`ipv4.dns` / `ipv6.dns`，并设置 `ignore-auto-dns yes`
  - 网关：`ipv4.gateway` / `ipv6.gateway`，并设置 `ignore-auto-routes yes`
  - 改动项会记录在 `/var/lib/ipconfig/`，`-dhcp` 只恢复 ipconfig 改过的连接
- **OpenWrt**：写入 UCI（`/etc/config/network`），提交并重载网络，可持久化：
  - DNS：`peerdns=0` + `dns` 列表
  - 网关：静态接口写 `gateway`/`ip6gw`；DHCP 接口关闭 `defaultroute` 并新增 `route`/`route6` 默认路由
  - 修改前的值会一并记录，`-dhcp` 时尽量恢复原配置
- **仅 systemd-resolved（没有 systemd-networkd，也没有 NetworkManager 管理该网卡）**：使用 `resolvectl`，只对当前运行状态生效，重启或网络重新配置后可能恢复
- 其他环境：重写 `/etc/resolv.conf`，并备份为 `/etc/resolv.conf.ipconfig.bak`
- **Android**：DNS 由系统 netd/系统设置管理，命令行不保证可修改；IP/网关在具备 root 时通过 `ip` 命令设置

使用 `-dhcp` 时，会先移除 ipconfig 写入的持久配置（systemd-networkd drop-in、NetworkManager 连接修改、OpenWrt UCI 覆盖），再让 DHCP 重新下发 DNS/网关；未指定 `-iface` 时会扫描所有可用网卡，并清理残留的 `90-ipconfig-*.conf`。在 systemd-networkd 管理的网卡上会使用 `networkctl reconfigure`，不再额外启动 `dhcpcd`/`dhclient` 后台进程。

> 如果没有使用 `sudo`（或 Android 上没有先 `su`），程序会在修改前直接报权限错误，不会执行部分修改。
> 某些系统上 `resolvectl` / `nmcli` 可能通过 polkit 授权，但本程序统一要求 root，以避免权限不一致。

## 示例（本机 Ubuntu / systemd-resolved）

```text
Hostname                    : ubuntu2404
OS                          : Ubuntu 24.04.4 LTS
...
Default Gateway (IPv4)      : default via 192.168.10.2 dev lan0 ...
DNS Manager (detected)      : systemd-resolved
resolv.conf                 : /etc/resolv.conf -> ../run/systemd/resolve/stub-resolv.conf
  nameserver                : 127.0.0.53
DNS Servers (effective)
  resolvectl current [lan0] : 192.168.10.2
...
Configuration Source (DHCP/Static)
  lan0 (IPv4)               : IP=DHCP, Gateway=DHCP, DNS=DHCP  [systemd-networkd DHCP lease ...]
  lan0 (IPv6)               : IP=SLAAC/RA, Gateway=unknown, DNS=unknown (RA/DHCPv6)  [dynamic IPv6 address]
...
```

## 备注

- 在 systemd-networkd 管理的网卡上，`-dns`/`-gw` 会写入 `/etc/systemd/network/*.network.d/90-ipconfig-*.conf`，并通过 `networkctl reconfigure` 生效；该过程可能造成短暂网络中断。NetworkManager/OpenWrt 同样会修改持久配置并重新激活链接，也可能短暂断网。
- 如果系统上还有其他 DHCP 客户端（例如之前运行过的 `dhcpcd`）在后台管理同一网卡，它仍可能通过 `resolvconf` 把 DNS 改回 DHCP 下发的值；可先停止该进程再重试。
- 在某些精简容器/受限环境中，`/proc` 或部分命令可能不可用，程序会尽量回退并标注信息来源。
- 输出中的“effective DNS”表示程序根据当前环境推断出的实际上游 DNS；若系统仅暴露本地 stub 且无可读上游来源，会明确标注。