# OpenWrt-UU

在 PVE 上运行的双网卡网易 UU 旁路由。默认使用 OpenWrt x86/64 稳定版，另有上一代稳定版和 24.10.3 对照版。当前版本按此顺序列在 [versions](versions)。只提供 EFI 启动的 ext4 镜像。固件里没有网易二进制包、设备标识、账号或预置 SSH 密钥。

## 在 PVE 新建虚拟机

准备一个空闲 VMID、一个有 DHCP 和互联网出口的可信内网网桥，以及可用的虚拟磁盘存储。两个 VirtIO 网卡都接到这个网桥，主路由需允许分配两个地址。不要将两张网卡接入公网。镜像使用 OpenWrt 防火墙、关闭 DHCP 服务端，首次设置前禁止 SSH 密码登录。LAN 用于 UU 发现和绑定，WAN 提供唯一默认路由。

从同一次构建取出镜像、SHA256SUMS 和 scripts/deploy-pve。只选一个版本的镜像，放到 PVE 同一目录，在该目录用 root 执行下列命令。将 120 换成自己的空闲编号。

```sh
bash deploy-pve 120 openwrt-*-x86-64-generic-ext4-combined-efi.img.gz vmbr0 local-lvm
qm guest exec 120 -- /usr/sbin/uuctl status
```

脚本检查 VMID 和校验和，再创建 1 核、512 MiB、Q35、OVMF、关闭 Secure Boot 的虚拟机。需要支持 qm disk import --target-disk 的 PVE。首次启动预留约 1 分钟，Guest Agent 未就绪时稍后重试。24.10 镜像末尾附带 FWx0 元数据，GNU gzip 会提示 trailing garbage ignored。脚本只在解压完成、返回码为 2 且存在该标记时接受此警告。

在手机 UU 主机加速 App 中添加路由器，使用 **br-lan** 地址。eth0 是出口。建议在主路由为两张网卡设置 DHCP 静态租约。先用一台设备验证绑定、实际加速和关闭加速后的联网，再按需打开 PVE 的开机自启。没有必要修改全网默认网关。

## 首次登录

**请在可信内网完成首次设置。** 在 root 密码为空时，任何能访问管理页的人都可以先设置密码。首次启动后请立即设置，切勿暴露到公网。

1. 在浏览器打开 **https://LAN_IP/**，将 LAN_IP 换成 br-lan 地址。管理页使用自签名证书。可在虚拟机控制台运行 `uuctl setup` 查看地址和证书 SHA-256 指纹，核对后再继续。
2. 账户固定为 `root`。输入两遍新密码，至少 12 个字符、最多 128 字节。保存后自动登录，SSH 密码登录同时启用。已有公钥继续可用。
3. 后续访问直接登录，SSH 使用 `ssh root@LAN_IP` 和同一密码。已有密码时无法再次通过首次设置接口覆盖密码。
4. 会话最长 1 小时。退出或用 `passwd` 修改系统密码会让旧会话失效。忘记密码时从 PVE Shell 执行 `qm terminal 120`，按回车后用 `passwd` 重设。

管理页可看插件状态、双网卡地址、SN 和启动日志，支持重启及单独更新插件。手机账号绑定和实际加速状态由网易 App 管理。命令行也可用 `uuctl status`、`uuctl log`、`uuctl restart`、`uuctl stop`、`uuctl start`。

## 更新策略

| 触发条件 | 行为 |
| --- | --- |
| 每天北京时间 12 点 17 分，或在 main 手动勾选 update | 检查 OpenWrt 两条稳定分支和网易 UU x86_64。无变化时结束，有变化时生成新的版本清单和校验值 |
| 发现新版本 | 构建全部镜像，验证摘要，在临时 KVM 虚拟机验证开机、插件、HTTPS 首次设置、退出、SSH 密码登录与插件重启。通过后才推送版本提交和标签并发布 GitHub Release |
| 普通 main 推送、PR 或未勾选 update 的手动运行 | 测试和构建，保留 Actions 产物 |
| 推送 v 开头的标签 | 对该标签执行构建、启动验证和发布 |
| 已部署虚拟机 | 管理页点“检查并更新插件”或执行 `uuctl update`。有新版时自动下载、校验、重启并检查进程，失败则尝试回退。系统固件始终手动切换 |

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

测试需 KVM、QEMU、OVMF、sshpass 和外网。使用单文件固件时设 OVMF，分离式固件同时设置 OVMF 和 OVMF_VARS。测试使用临时磁盘和用户模式网络，会真实下载并启动网易插件，结束后销毁测试副本。标准版测试包含管理接口。

## 维护与回退

- 启动脚本由 procd 托管。两个接口取得地址后，通过 HTTPS 下载网易官方 x86_64 插件到临时文件，SHA-256 与 files/etc/uu-release 一致才写入缓存并运行。失败每 20 秒重试。后续启动重新校验缓存。不要从其他机器复制插件目录、设备 UUID 或绑定信息。
- `./scripts/check-updates` 只检查上游版本，加 `--apply` 写入版本清单。不要将内含个人公钥的定制镜像发布到公共仓库。
- 升级用空闲 VMID 新建实例，保留旧 VM 和镜像。切换前记录原绑定、网关和 DHCP 租约。新旧实例不要同时使用相同 MAC。出现异常先停新 VM，恢复旧 VM 和设备网关，必要时重新绑定。镜像用于整盘导入，不要当作配置保留升级包刷入。
- 本项目参考 [NetEaseUU 留存仓库](https://github.com/lucky95270/NetEaseUU) 的双网卡设计，自行实现构建和运行管理。与网易无隶属关系，插件服务可用性取决于网易。
