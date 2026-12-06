# Pulse-DS

Pulse 的独立服务器（Dedicated Server）发行版，面向专业运维。  
保留 Pulse 后端与数据兼容，增加整机硬件采集与健康判定、告警通知与事件记录，界面按运维习惯克制呈现。

## 核心说明

- 独立仓库：`xhhcn/Pulse-DS`
- Docker 镜像：`xhh1128/pulse-ds`（`latest` 与 `1.0` 指向最新的 1.x 正式版，`1.1` 指向最新的 1.1.x；要固定版本时用完整版本号，如 `1.1.3`）
- 数据兼容：可直接复用原有 `metrics.db`
- 客户端：使用本仓库的客户端（带硬件采集），支持 Linux（内核 3.2+）、macOS 12+、Windows 10 / Server 2016+；原 Pulse 客户端可接入，但没有硬件信息
- 与 Pulse 共存：默认端口 `8018`、目录 `/opt/pulse-ds`、服务 `pulse-ds-server` / `pulse-ds-client`，与 Pulse 的 `8008` / `/opt/pulse` / `pulse-server` 互不影响，可同机并存

## 采集内容

- 处理器、内存（每根 DIMM、ECC）、磁盘（SMART、温度、寿命、坏扇区；MegaRAID / Dell PERC 阵列卡后面的物理盘经控制器读取）、文件系统、RAID、网卡链路、GPU、传感器、BMC/IPMI、主板与 BIOS
- 服务端按规则给出 正常 / 注意 / 严重 及具体问题：SMART 失败、RAID 降级、ECC 不可纠正错误、链路断开、风扇停转、电源故障、过温、待重启等
- 公开页面自动脱敏：序列号、系统与内核版本、BIOS、主板、内存条型号仅管理员可见
- Proxmox VE / PBS 宿主机按宿主机口径统计：系统名显示 Proxmox，ZFS ARC 不算已用内存，ZFS 池与 LVM-thin 按整池计容量，zvol、Ceph 映射与 LXC 子卷不算本机的盘，虚拟网桥与客户机网卡不重复计流量，ZFS 降级与重建进度进入健康判定；装在 LXC / Docker 里时只报容器自己的数据

## 告警与运维

- **告警通知**：掉线 / 恢复（附停机时长与期间是否重启）、重启（按开机时间判断，探针重启或网络抖动不会误报）、硬件告警（持续 2 分钟才通知，解除后再通知一次）。渠道支持 Telegram、企业微信、钉钉、飞书、Slack、Discord 与通用 Webhook（HMAC-SHA256 签名），在管理页「设置 → 告警设置」配置，每个渠道可先发一条测试消息。各渠道分别排队发送，一个渠道不通不影响其他渠道；服务端重启打断的通知在一小时内补发；反复重启的主机每 10 分钟最多通知一次
- **事件记录**：掉线、恢复、重启与硬件告警都记在管理页「事件记录」里（保留最近 1000 条），并写明通知是否送达、失败原因
- **维护静音**：编辑服务器时关闭「发送告警通知」，维护期间只记录、不通知
- **硬件清单**：「导出硬件清单」把所有服务器的整机、系统、CPU、内存条、磁盘（含序列号）、阵列、网卡、GPU 导出为 CSV，Excel 直接打开，用于资产盘点、保修与备件
- **面向运维的取舍**：去掉了毛玻璃外观、自定义 CSS / JS 与特殊标签（`traffic:` / `speed:` 实时值、`spr:` 等渐变徽章），标签回到纯文字；理由见 [DESIGN.md](DESIGN.md) 第 0 节

## 快速安装（服务端）

### 方式 1：一键安装（推荐）

```bash
curl -fsSL https://raw.githubusercontent.com/xhhcn/Pulse-DS/main/install-pulse-ds-server.sh | sudo bash
```

安装完成后访问：

```text
http://YOUR_IP:8018
```

### 方式 2：Docker Compose

```bash
mkdir pulse && cd pulse
curl -sSL https://raw.githubusercontent.com/xhhcn/Pulse-DS/main/docker-compose.yaml -o docker-compose.yaml
docker compose up -d
```

## 从 Pulse 迁移到 Pulse-DS

Pulse-DS 安装在独立的目录与服务名下，不会触碰原有的 Pulse。先按上面安装 Pulse-DS，再把旧数据热迁移过来（旧端可以在同一台机器上）：

```bash
sudo pulse-ds-migrate --from http://127.0.0.1:8008
```

迁移完成后停掉旧的 Pulse，并用下面的命令重装客户端，硬件信息才会出现。

**更新 Pulse-DS**（`amd64` 换成 `arm64` 即为 ARM 版本）：

```bash
sudo systemctl stop pulse-ds-server
sudo wget https://github.com/xhhcn/Pulse-DS/releases/latest/download/pulse-server-standalone-linux-amd64 -O /opt/pulse-ds/pulse-ds-server
sudo chmod +x /opt/pulse-ds/pulse-ds-server
sudo systemctl start pulse-ds-server
```

## 客户端安装

先在 `/admin` 添加系统：添加后会直接弹出这台服务器的安装命令（之后也可以点列表里的「安装命令」按钮再打开），复制即可，ID 与密钥都已填好。

Linux / macOS：

```bash
curl -sSL https://raw.githubusercontent.com/xhhcn/Pulse-DS/main/client/install.sh | sudo bash -s -- \
  --id <ID> --server <SERVER_URL> --secret <SECRET>
```

Windows（管理员 PowerShell）：

```powershell
powershell -ExecutionPolicy Bypass -Command "& { $env:AgentId='<ID>'; $env:ServerBase='<SERVER_URL>'; $env:Secret='<SECRET>'; irm https://raw.githubusercontent.com/xhhcn/Pulse-DS/main/client/install.ps1 | iex }"
```

客户端默认只推送、不监听端口。安装脚本会顺带装上 `smartmontools`（SMART 健康、温度、寿命），检测到 BMC 时再装 `ipmitool`（风扇、电源、电压）；Linux 支持 apt / dnf / yum / zypper / apk / pacman，macOS 通过 Homebrew 安装，加 `--no-tools` 可跳过。`nvidia-smi` 随显卡驱动提供。缺少工具时对应项留空，不影响其它采集。

## 升级

- Docker：拉取新镜像后重建容器
- 二进制：下载最新 `pulse-server-standalone-*` 覆盖 `/opt/pulse-ds/pulse-ds-server`；重新运行一键安装脚本也可以，会保留数据并给服务加上 systemd 沙箱
- 客户端：默认每日自动更新

> v1.1.0 起移除了毛玻璃外观与自定义 CSS / JS（旧设置会被忽略，下次保存时清除）；`traffic:` / `speed:` 标签被删除，`spr:` / `spy:` / `spb:` 前缀去掉、保留文字。告警默认开启三类通知，但没有渠道之前只写入事件记录。

> v1.0.14 及更早安装的客户端，自动更新只替换程序。建议在管理页复制安装命令重新执行一次：Linux 上密钥会从 unit 文件移到只有 root 可读的 `/etc/pulse-ds-client.env`；macOS 上 smartctl 会复制到 `/opt/pulse-ds/bin`。新版探针不以 root 身份运行普通用户可改写的 Homebrew 程序，不重装的话 macOS 主机的 SMART 信息会空着。

## 卸载

### 服务端（仅删除程序，保留数据）

```bash
sudo systemctl stop pulse-ds-server && sudo systemctl disable pulse-ds-server && \
sudo rm -f /usr/local/bin/pulse-ds-migrate /usr/local/bin/pulse-ds-backup /usr/local/bin/pulse-ds-restore && \
sudo rm -f /opt/pulse-ds/pulse-ds-server /etc/systemd/system/pulse-ds-server.service && \
sudo rm -rf /opt/pulse-ds/scripts && \
sudo systemctl daemon-reload
```

### 完全卸载服务端（删除全部数据，不可恢复）

```bash
sudo systemctl stop pulse-ds-server && sudo systemctl disable pulse-ds-server && \
sudo rm -f /usr/local/bin/pulse-ds-migrate /usr/local/bin/pulse-ds-backup /usr/local/bin/pulse-ds-restore && \
sudo rm -f /opt/pulse-ds/pulse-ds-server /etc/systemd/system/pulse-ds-server.service && \
sudo rm -rf /opt/pulse-ds/scripts /opt/pulse-ds/data && \
sudo rmdir /opt/pulse-ds 2>/dev/null; sudo systemctl daemon-reload
```

> 最后一条 `rmdir` 只在目录为空时才会删除 `/opt/pulse-ds`，所以同机装了客户端时它的文件不会被误删。

### 卸载客户端

客户端默认带每日自动更新，下面的命令会连同更新任务一起清理；未启用自动更新时也可安全执行。

Linux（systemd）：

```bash
sudo systemctl stop pulse-ds-client pulse-ds-client-update.timer 2>/dev/null; \
sudo systemctl disable pulse-ds-client pulse-ds-client-update.timer 2>/dev/null; \
sudo rm -f /opt/pulse-ds/probe-client /opt/pulse-ds/update.sh /etc/pulse-ds-client.env \
  /etc/systemd/system/pulse-ds-client.service \
  /etc/systemd/system/pulse-ds-client-update.service \
  /etc/systemd/system/pulse-ds-client-update.timer && \
sudo rm -rf /etc/systemd/system/pulse-ds-client.service.d && \
sudo systemctl daemon-reload
```

macOS（launchd）：

```bash
sudo launchctl bootout system/com.pulse-ds.client 2>/dev/null; \
sudo launchctl bootout system/com.pulse-ds.client.update 2>/dev/null; \
sudo rm -rf /opt/pulse-ds /Library/LaunchDaemons/com.pulse-ds.client.plist \
  /Library/LaunchDaemons/com.pulse-ds.client.update.plist /var/log/pulse-ds-client*.log
```

Windows（管理员 PowerShell）：

```powershell
Stop-ScheduledTask -TaskName 'PulseDSClient' -ErrorAction SilentlyContinue; Unregister-ScheduledTask -TaskName 'PulseDSClient' -Confirm:$false -ErrorAction SilentlyContinue; Remove-NetFirewallRule -DisplayName 'Pulse-DS Monitoring Client*' -ErrorAction SilentlyContinue; Remove-Item -Path "$env:ProgramFiles\Pulse-DS" -Recurse -Force -ErrorAction SilentlyContinue
```

> Linux 上只删除客户端相关文件，保留 `/opt/pulse-ds` 目录，因为同一台机器可能同时装了服务端。

## 生产部署建议

- **HTTPS**：客户端上报的硬件清单、Secret 与管理员登录都走这条链路。在 `pulse-ds-server.service` 中设置 `TLS_CERT` / `TLS_KEY` 直接提供 HTTPS，或在反向代理终止 TLS。
- **公开面板**：公开视图已脱敏；若面板对外可见，建议同时开启隐私模式隐藏 IP 与地理位置。
- **备份即密钥**：`metrics.db` 含管理员密码哈希、所有 Secret 与告警渠道的令牌，按生产数据库对待；`pulse-ds-backup` / `pulse-ds-migrate` 可热备份与迁移。
- **反向代理 / CDN**：设置 `TRUSTED_PROXIES`（逗号分隔的 IP 或 CIDR），否则登录限流与 SSE 上限按代理 IP 计数。
- **告警出口**：通知由服务端直接发出；服务器访问不到 Telegram 等服务时，在服务端的环境里设置 `HTTPS_PROXY`。消息里的时间按保存告警设置时浏览器所在的时区书写，不含 IP 地址。
- **硬件 RAID 卡**：MegaRAID / Dell PERC 后面的物理盘，探针经控制器逐块读取 S.M.A.R.T.（与直连盘相同的只读参数，每块 15 分钟一次，一次只读一块；控制器超时后 30 分钟内不再读取）。卡后面的 SATA 盘无法先查是否休眠（卡不回传这条命令的结果，smartd 也一样），卡若设置了让热备盘停转，读取会把它转起来。阵列本身的状态（降级、重建）仍请用 storcli / perccli 查看；HPE Smart Array 只列出控制器与逻辑卷。不需要时可关闭（写在 systemd 的 drop-in 里，重新安装探针也不会丢）：

  ```bash
  sudo mkdir -p /etc/systemd/system/pulse-ds-client.service.d && printf '[Service]\nEnvironment=RAID_PASSTHROUGH=off\n' | sudo tee /etc/systemd/system/pulse-ds-client.service.d/raid.conf >/dev/null && sudo systemctl daemon-reload && sudo systemctl restart pulse-ds-client
  ```
- **Docker**：`docker-compose.yaml` 已设置 45 秒优雅停止，请勿缩短。
- **健康检查**：`/healthz` 在探针数据写不进数据库（磁盘满、只读）时返回 503，Docker 会显示 unhealthy，原因写在服务端日志里。
- **数据库损坏**：服务端会把损坏的库改名为 `metrics.db.corrupt-<时间>`，用空库继续运行。这时最好用 `pulse-ds-restore` 恢复备份；若要直接重新设置管理员密码，需要一次性设置码，它写在服务端启动日志里（`journalctl -u pulse-ds-server` 或 `docker logs`），也保存在数据目录的 `setup-code.txt`。

## 发布页

- Releases: [https://github.com/xhhcn/Pulse-DS/releases](https://github.com/xhhcn/Pulse-DS/releases)
- Docker Hub: [https://hub.docker.com/r/xhh1128/pulse-ds](https://hub.docker.com/r/xhh1128/pulse-ds)

---

Sponsored by [DokiDoki CDN](https://www.dooki.cloud)
