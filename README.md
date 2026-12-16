# OpenWrt-UU

在 PVE 上运行的双网卡网易 UU 旁路由。默认使用 OpenWrt 25.12.6 x86/64，另有 24.10.8 兼容版和 24.10.3 对照版。只提供 EFI 启动的 ext4 镜像。固件里没有网易二进制包、设备标识、账号或预置 SSH 密钥。

## 在 PVE 新建虚拟机

准备一个空闲 VMID、一个有 DHCP 和互联网出口的可信内网网桥，以及可用的虚拟磁盘存储。两个 VirtIO 网卡都接到这个网桥，主路由需允许分配两个地址。不要将两张网卡接入公网。镜像使用 OpenWrt 防火墙、关闭 DHCP 服务端和密码 SSH。LAN 用于 UU 发现和绑定，WAN 提供唯一默认路由。

从同一次构建取出镜像、SHA256SUMS 和 scripts/deploy-pve。放到 PVE 同一目录，在该目录用 root 执行下列命令。将 120 换成自己的空闲编号。

```sh
bash deploy-pve 120 openwrt-25.12.6-x86-64-generic-ext4-combined-efi.img.gz vmbr0 local-lvm
qm guest exec 120 -- /usr/sbin/uuctl status
```

脚本检查 VMID 和校验和，再创建 1 核、512 MiB、Q35、OVMF、关闭 Secure Boot 的虚拟机。需要支持 qm disk import --target-disk 的 PVE。首次启动预留约 1 分钟，Guest Agent 未就绪时稍后重试。24.10 镜像末尾附带 FWx0 元数据，GNU gzip 会提示 trailing garbage ignored。脚本只在解压完成、返回码为 2 且存在该标记时接受此警告。

在手机 UU 主机加速 App 中添加路由器，使用 **br-lan** 地址。eth0 是出口。建议在主路由为两张网卡设置 DHCP 静态租约。先用一台设备验证绑定、实际加速和关闭加速后的联网，再按需打开 PVE 的开机自启。没有必要修改全网默认网关。

## 管理

PVE 控制台可直接执行 `uuctl status`、`uuctl log`、`uuctl restart`、`uuctl stop`、`uuctl start`。默认不允许 SSH 密码登录。如需管理页，将自己的 SSH **公钥**放进虚拟机的 /etc/dropbear/authorized_keys 并设置权限 600。例如在 PVE 上执行以下命令，其中 admin.pub 是事先复制过来的公钥。

```sh
qm guest exec 120 --pass-stdin 1 -- /bin/sh -c 'umask 077; cat >> /etc/dropbear/authorized_keys' < admin.pub
```

在管理电脑将 LAN_IP 替换成 br-lan 地址，运行 `ssh -N -L 127.0.0.1:8080:127.0.0.1:8080 root@LAN_IP`，打开 [管理页](http://127.0.0.1:8080/)。使用指定的地址和端口，页面检查 Host 和重启请求的来源。关闭 SSH 即可停止转发。页面仅显示进程状态、版本、地址、SN 和启动日志，支持手动重启。账号绑定和实际加速状态由网易 App 管理。

## 构建和测试

使用 Linux x86_64 和普通用户。构建依赖见 [.github/workflows/firmware.yml](.github/workflows/firmware.yml)。ImageBuilder 从 [OpenWrt 下载站](https://downloads.openwrt.org/releases/) 获取，由 builders.sha256 校验。软件源保留签名验证。上游包可能更新，每次的实际包版本记在 manifest 中。

```sh
./build.sh                    # 25.12.6
./build.sh 24.10.8
WEB=0 ./build.sh              # 不安装管理页
./scripts/build-all           # 三版标准镜像
./scripts/verify              # 脚本检查和三版产物校验
python3 scripts/smoke.py dist/*/*.img.gz
```

测试需 KVM、QEMU、OVMF 和外网，固件路径可用 OVMF 指定。测试使用临时磁盘和用户模式网络，会真实下载并启动网易插件，结束后销毁测试副本。标准版测试包含管理接口。

## 维护与回退

- 启动脚本由 procd 托管。两个接口取得地址后，通过 HTTPS 下载网易官方 x86_64 插件到临时文件，SHA-256 与 files/etc/uu-release 一致才写入缓存并运行。失败每 20 秒重试。后续启动重新校验缓存。不要从其他机器复制插件目录、设备 UUID 或绑定信息。
- `./scripts/check-updates` 检查 [OpenWrt 稳定版本](https://downloads.openwrt.org/.versions.json) 和网易插件版本。GitHub Actions 每周一运行，版本变化、摘要不符或下载失败均会报错，需查看日志区分。新版本先核对来源和兼容性，更新 builders.sha256、build.sh、scripts/build-all 和 scripts/verify 中的版本，或更新 files/etc/uu-release 中的版本和摘要。插件摘要由项目维护者从 HTTPS 下载包计算，不能替代厂商签名。
- 25.12.6 的 ImageBuilder 可能把 APK 的多个标签拼入 ABI 后缀。build.sh 只对此版拆分标签，升级时重新核查。
- GitHub Actions 在 main 推送、PR 或手动触发时构建并保存产物。推送 v 开头的版本标签会创建 Release。发布前自行确认上游组件的分发许可和源码提供义务。不要发布含自用公钥的镜像。
- 升级用空闲 VMID 新建实例，保留旧 VM 和镜像。切换前记录原绑定、网关和 DHCP 租约。新旧实例不要同时使用相同 MAC。出现异常先停新 VM，恢复旧 VM 和设备网关，必要时重新绑定。镜像用于整盘导入，不要当作配置保留升级包刷入。
- 本项目参考 [NetEaseUU 留存仓库](https://github.com/lucky95270/NetEaseUU) 的双网卡设计，自行实现构建和运行管理。与网易无隶属关系，插件服务可用性取决于网易。
