# OpenWrt-UU

在 PVE 上运行的双网卡网易 UU 旁路由。默认使用 OpenWrt x86/64 稳定版，另有上一代稳定版和 24.10.3 对照版。当前版本按此顺序列在 [versions](versions)。只提供 EFI 启动的 ext4 镜像。固件里没有网易二进制包、设备标识、账号或预置 SSH 密钥。

系统和日志默认使用北京时间（Asia/Shanghai，UTC+8）。保留配置升级时，OpenWrt 24.10 和 25.12 的默认 UTC 配置会切换为北京时间，其他时区设置保留。

## 在 PVE 新建虚拟机

准备一个空闲 VMID、一个有 DHCP 和互联网出口的可信内网网桥，以及可用的虚拟磁盘存储。两个 VirtIO 网卡都接到这个网桥，主路由需允许分配两个地址。**两张网卡都只能接入可信内网，不能接入公网或访客网络。** 镜像不启动 OpenWrt 防火墙（fw4），由网易 UU 插件管理加速规则。外网隔离和 NAT 由主路由负责。本机关闭 DHCP 服务端，首次设置前禁止 SSH 密码登录。LAN 用于 UU 发现和绑定，WAN 提供唯一默认路由。

从同一次构建取出镜像、SHA256SUMS 和 scripts/deploy-pve。只选一个版本的镜像，放到 PVE 同一目录，在该目录用 root 执行下列命令。将 120 换成自己的空闲编号。

```sh
bash deploy-pve 120 openwrt-*-x86-64-generic-ext4-combined-efi.img.gz vmbr0 local-lvm
qm guest exec 120 -- /usr/sbin/uuctl status
```

脚本检查 VMID 和校验和，再创建 1 核、512 MiB、Q35、OVMF、关闭 Secure Boot 的虚拟机。需要支持 qm disk import --target-disk 的 PVE。首次启动预留约 1 分钟，Guest Agent 未就绪时稍后重试。24.10 镜像末尾附带 FWx0 元数据，GNU gzip 会提示 trailing garbage ignored。脚本只在解压完成、返回码为 2 且存在该标记时接受此警告。

在手机 UU 主机加速 App 中添加路由器，使用 **br-lan** 地址。eth0 是出口。建议在主路由为两张网卡设置 DHCP 静态租约。先用一台设备验证绑定、实际加速和关闭加速后的联网，再按需打开 PVE 的开机自启。没有必要修改全网默认网关。

如果 Switch 原来使用旁路由的 LAN 地址作为网关和 DNS，可保留这两个设置。主机自身的 IP 必须与旁路由不同。新装镜像默认在 LAN 和本机提供 DNS 转发，上游来自 WAN，两个接口的 DHCP 服务端均关闭。保留配置升级会沿用原有的 `/etc/config/dhcp`，若旧配置使用 `port '0'`，请按[默认配置](files/etc/config/dhcp)恢复 LAN DNS 后重启 dnsmasq。

## 防火墙与适用范围

镜像保留 firewall4 和 nftables，构建时禁用 `firewall` 自启。UU 的本机代理、隧道转发和联机回包均由插件自己的规则处理，镜像不指定接口名、代理端口或对端地址。停用插件后也没有 fw4 入站过滤或地址伪装。本镜像不适合作为主路由或隔离不同信任级别的网络。请勿把管理端口映射到公网。

可用 `/etc/init.d/firewall enabled && echo enabled || echo disabled` 检查自启，再用 `nft list tables` 查看实际规则。默认应显示 `disabled` 且没有 `table inet fw4`。使用保留配置升级后请再次核对。旧镜像只更新 UU 插件不会改变防火墙设置。若要手动切换旧版镜像到此模式，请先确认两张网卡所在网络可信，备份后执行 `/etc/init.d/firewall disable` 并在空闲时重启虚拟机。运行中直接执行 `/etc/init.d/firewall stop` 可能清空 UU 的规则。

## 首次登录

**请在可信内网完成首次设置。** 在 root 密码为空时，任何能访问管理页的人都可以先设置密码。首次启动后请立即设置，切勿暴露到公网。

1. 在浏览器打开 **https://LAN_IP/**，将 LAN_IP 换成 br-lan 地址。管理页使用自签名证书。可在虚拟机控制台运行 `uuctl setup` 查看地址和证书 SHA-256 指纹，核对后再继续。
2. 账户固定为 `root`。输入两遍新密码，至少 12 个字符、最多 128 字节。保存后自动登录，SSH 密码登录同时启用。已有公钥继续可用。
3. 后续访问直接登录，SSH 使用 `ssh root@LAN_IP` 和同一密码。已有密码时无法再次通过首次设置接口覆盖密码。
4. 会话最长 1 小时。退出或用 `passwd` 修改系统密码会让旧会话失效。忘记密码时从 PVE Shell 执行 `qm terminal 120`，按回车后用 `passwd` 重设。

## 网页管理

| 页面 | 功能 |
| --- | --- |
| 概览 | 查看运行时间、CPU、内存、系统盘、插件版本、双网卡地址、LAN MAC、UU 隧道收发状态和日志。可启动、停止、重启、更新插件。停止只影响当前运行状态，虚拟机重启后仍会自动启动插件 |
| 设备 | 通过 LAN 邻居表和 UU 的 nftables 设备规则列出 IP、可用的 MAC 和每台设备的规则表数量，可测旁路由到这些设备的 ICMP 往返时间 |
| 网络 | 测试网关延迟，设置 LAN 和 WAN 的 DHCP 或静态 IPv4。静态 WAN 需要网关和 DNS |
| 系统 | 修改 root 密码、检查和上传固件、确认升级或重启。修改密码后所有网页会话失效，请用新密码重新登录 |

**启动插件只会让旁路由准备好接收指令。** 绑定路由器、选择设备和游戏、开始或结束游戏加速仍需使用 UU 主机加速 App。设备规则是本机可观察到的线索，无法核实账号绑定、游戏名称、实际加速效果或游戏服务器延迟。邻居表可能不完整，未响应 ping 也可能是设备禁用了 ICMP。

概览每 2 秒采样，显示最近 60 秒的流量变化。页面从 UU 进程持有的 TUN 设备读取接口名。发现隧道后，选择“UU · 接口名”查看实时收发。累计值来自所选网卡的内核计数器，包含其他业务流量，重启或重建接口后可能清零。设备有 UU 规则时，先在主机上发起游戏联网，再看隧道收发是否都在增加。“已有双向流量”按接口创建以来的累计值判断，所有加速设备共用。游戏能否联机及 NAT 类型需在主机上实测。若新版插件更换隧道实现，页面可能无法显示统计，这不影响转发。

命令行可用 `uuctl status`、`uuctl log`、`uuctl restart`、`uuctl stop`、`uuctl start`。

修改网络会短暂中断连接并重启 UU。请确保 LAN 和 WAN 使用不同的可用地址，静态地址带前缀长度，例如 `192.168.1.20/24`。在 120 秒内打开新的 LAN 地址并登录确认，超时自动恢复原配置。使用 DHCP 时可在主路由查看分配结果。

## 系统固件升级

1. 先在 PVE 完整备份虚拟机。网页升级只适用于本项目标准分区布局、同一 OpenWrt 分支、相同或更高补丁版本的 x86_64 ext4 EFI 镜像。跨分支或从旧项目迁移请新建虚拟机。
2. 进入“系统”，检查 GitHub 最新正式 Release，选择“下载并校验”。网页会在当前分支中选补丁版本最高的镜像。没有正式版时可手动上传本项目构建的原名 `.img.gz`，填写同次构建的 `SHA256SUMS` 中对应的摘要。只使用可信来源，摘要和文件名无法证明发布者身份。
3. 页面校验 SHA-256、EFI 分区布局和 `sysupgrade -T`。确认备份后点击“升级并重启”，输入 `UPGRADE`。写盘期间请勿断电。系统按 OpenWrt 的规则保留配置，额外保留管理页证书和 UU 设备标识。重启后核对版本、网络和 App 绑定，异常时使用 PVE 备份恢复。

## 更新策略

| 触发条件 | 行为 |
| --- | --- |
| 每天北京时间 12 点 17 分，或在 main 手动勾选 update | 检查 OpenWrt 两条稳定分支和网易 UU x86_64。无变化时结束，有变化时生成新的版本清单和校验值 |
| 发现新版本 | 构建全部镜像，验证摘要，在临时 KVM 虚拟机验证开机、插件、HTTPS 首次设置、退出、SSH 密码登录与插件重启。通过后才推送版本提交和标签并发布 GitHub Release |
| 普通 main 推送、PR 或未勾选 update 的手动运行 | 测试和构建，保留 Actions 产物 |
| 推送 v 开头的标签 | 对该标签执行构建、启动验证和发布 |
| 已部署虚拟机 | 概览页点“检查并更新”或执行 `uuctl update`。有新版时自动下载、校验、重启并检查进程，失败则尝试回退。系统固件始终手动切换 |

插件更新从本项目 main 的 [版本清单](files/etc/uu-release) 读取版本及 SHA-256，直接从网易下载插件。新版本更新会短暂中断加速。相同版本不重启。插件或构建器摘要基于 HTTPS 获取，不能替代厂商签名。同版本插件摘要突变、版本降级、上游不可用或测试失败会中止自动更新。自动发布依赖仓库允许 Actions 写入 main、标签和 Release。

旧固件不会因仓库更新而变化。旧 NetEaseUU 或尚无独立更新命令的版本需要先手动部署新镜像。

## 构建和测试

使用 Linux x86_64、Go 1.26 和普通用户。构建依赖见 [.github/workflows/firmware.yml](.github/workflows/firmware.yml)。ImageBuilder 从 [OpenWrt 下载站](https://downloads.openwrt.org/releases/) 获取，由 builders.sha256 校验。软件源保留签名验证。上游包可能更新，每次的实际包版本记在 manifest 中。

```sh
./build.sh                    # 默认稳定版
./build.sh "$(sed -n '2p' versions)"
WEB=0 ./build.sh              # 不安装管理页，需自行配置公钥 SSH
./scripts/build-all           # 三版标准镜像
./scripts/verify              # 脚本检查和三版产物校验
python3 scripts/smoke.py dist/*/*.img.gz
```

测试需 KVM、QEMU、OVMF、sshpass 和外网。使用单文件固件时设 OVMF，分离式固件同时设置 OVMF 和 OVMF_VARS。测试使用临时磁盘和用户模式网络，会真实下载并启动网易插件，结束后销毁测试副本。标准版测试包含管理接口和 fw4 停用检查，并用第三张虚拟网卡模拟不同名称的隧道，在隔离网络中验证 LAN 发起的 TCP 连接和反向独立发起的 UDP 数据包均通过转发。此测试不需要绑定 UU 账号。要在临时虚拟机验证静态 IP 和手动撤销、固件上传和预检，可执行以下命令。额外设置 `UU_TIMEOUT_TEST=1` 可验证 120 秒超时回退，设置 `UU_FLASH_TEST=1` 会继续在临时磁盘执行升级并检查证书和密码保留。

```sh
image=$(echo dist/$(head -n 1 versions)/*.img.gz)
UU_ADMIN_TEST="$image" python3 scripts/smoke.py "$image"
```

## 维护与回退

- 启动脚本由 procd 托管。两个接口取得地址后，通过 HTTPS 下载网易官方 x86_64 插件到临时文件，SHA-256 与 files/etc/uu-release 一致才写入缓存并运行。失败每 20 秒重试。后续启动重新校验缓存。不要从其他机器复制插件目录、设备 UUID 或绑定信息。
- `./scripts/check-updates` 只检查上游版本，加 `--apply` 写入版本清单。不要将内含个人公钥的定制镜像发布到公共仓库。
- 跨分支迁移时用空闲 VMID 新建实例，保留旧 VM 和镜像。切换前记录原绑定、网关和 DHCP 租约。新旧实例不要同时使用相同 MAC。出现异常先停新 VM，恢复旧 VM 和设备网关，必要时重新绑定。
- 本项目参考 [NetEaseUU 留存仓库](https://github.com/lucky95270/NetEaseUU) 的双网卡设计，自行实现构建和运行管理。与网易无隶属关系，插件服务可用性取决于网易。
