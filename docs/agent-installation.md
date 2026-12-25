# Agent 安装与节点维护

网站升级不会自动升级或重启独立 Agent。客户 VPS 免费工具与后台受管节点是不同服务。

## 新安装

在后台“执行机”或“节点”生成命令和专用一次性令牌。命令下载固定版本预构建程序，核对 SHA-256，不在 VPS 编译。令牌隐藏输入，不放进 URL 或公开日志。执行机和节点不能共用令牌。

安装结束前检查注册与管理连接。后台应显示在线，再实测转发或无破坏性任务。Cloudflare 不应对 Agent API 要求浏览器验证或缓存 API。

## 升级与诊断

已安装节点入口为“升级 / 检查连接”，复制后台命令在该节点 root 终端执行。保留原身份升级使用 `--upgrade-in-place --acknowledge-relay-restart`，不需要新令牌。先下载目标版本脚本；Agent/GOST 重启会断开现有连接，应安排维护窗口。失败保留私有回滚材料，不删除状态强行注册。

只读诊断：
```bash
bash /tmp/msboost-agent-install.sh --capability relay --server https://panel.example.com --diagnose
```
检查服务、面板 HTTPS 及本机状态文件，不重启或打印令牌。连通成功不是业务质量保证。

执行机也要随网站一起升级：SSH 密钥登录、中转带宽、中转服务器上的使用者记录和中转码（生成时检查、使用、读取列表、修改带宽、暂停、删除）、中转目标校验只派给声明了相应能力的新版执行机。只有旧执行机在线时，手动配置中转和中转码会提示升级，密钥登录的任务会提示升级或改用密码，只记录的中转目标校验自动跳过、强制校验提示升级；部署 MSBOOST 和 DD 的密码登录不受影响。部署和升级节点时的 SSH 防护（fail2ban）也由新版执行机完成：旧执行机照常部署、跳过这一步，任务结果里没有「SSH 防护」一行。中转目标校验需要执行机能访问 GitHub Release，第一次校验时下载固定版本的 mihomo 并核对 SHA-256；无法访问时可在执行机的环境文件中设置 `MSBOOST_MIHOMO_BINARY` 指向已核对的本机文件。

## 离线与旧站升级

### 节点本机防火墙

新版安装器增加 `msboost-relay-firewall.service`，使用独立维护程序 `/usr/local/libexec/msboost-agent/relay-firewall`，不与执行机共用文件。Relay 仍以 DynamicUser 运行。维护组件只读取该服务实际监听的 TCP 端口，在 UFW 中维护带所有权标记的 `MSBOOST-RELAY` 子链；不禁用 UFW、不开放整段端口、不改 SSH、其他应用或管理员规则。手工 deny 仍优先。

删除/暂停后撤除对应许可；面板离线而本机继续转发时保留许可；UFW 重载后重新核对，重载期间新连接可能短暂失败。卸载节点时清理本项目许可和维护组件。

自动管理目前适用于 UFW。未启用 UFW 时不修改其他防火墙；运行中的 firewalld 会报告需管理员处理，不自动绕过。自定义 nftables、服务商安全组和来源限制仍可能阻断连接。本地维护完成不等于公网或游戏验收。

查看 `systemctl status msboost-relay-firewall.service`、`journalctl -u msboost-relay-firewall.service -n 80 --no-pager`。受管规则用 `iptables -S MSBOOST-RELAY` / `ip6tables -S MSBOOST-RELAY` 查看，不列入 `ufw status` 的普通端口列表，见 [UFW 框架说明](https://manpages.debian.org/bookworm/ufw/ufw-framework.8.en.html)。新 Agent 先协商状态扩展，避免旧面板严格 JSON 校验拒绝同步；只升级面板不会让旧 Agent 自动获得此功能。

Relay 只支持 `keep_last`：面板离线时保留最后确认配置。新版本拒绝 lease 运行模式。离线期间新撤销、过期、封禁或流量决定延后下发；机器/进程重启不能保留原 TCP 会话。

旧站升级前核对实际节点协议，发现旧节点会列出名称和地址并保留当前站点。先在旧面板升级节点确认在线，再升级网站。不会把历史记录直接改成“已支持新版”；尚未注册的空节点不阻止升级。

## 恢复和重装

网站从备份恢复后，使用面板服务器 `msboost relay-reconnect`（菜单 16），见[恢复向导](relay-recovery.md)，无需手工传送 JSON。不要用日常安装代替恢复或删除持久状态绕过核对。

舍弃旧节点重新安装前，先删除关联线路并确认全部转发停止，再从后台申请全新重装。仅使用该次申请提供的 `--fresh-reset --acknowledge-relay-restart` 命令；这不是无损升级。

## 卸载本机节点

在节点维护窗口复制卸载命令，到对应 VPS 的 root 终端运行。明确传入 `--acknowledge-stop` 后，脚本会停止 Relay 和其转发子进程、保存私有备份，再清理本机组件。面板离线、节点记录已删除、正在转发或处于恢复核对状态均不阻止本机卸载，无需后台登录凭据。

先检查而不停止服务，可在命令末尾添加 `--check`。节点 ID、面板地址必须与本机身份匹配；路径归属不明、身份文件损坏或进程无法真正停止时会说明原因并保留文件，不提供误删其他服务的强制开关。

既有备份全部保留，本次备份在 `/var/backups/msboost-agent/uninstall-relay.XXXXXXXX/relay.tar.gz`，仅 root 可读，包含私有凭据，请勿公开。同机执行机及共享程序会保留。卸载中断连接，备份不是无损恢复承诺。

卸载不自动删除面板记录、关联业务或释放预留端口；后台仍有记录时，另行处理关联业务后删除或封存。网站 uninstall/purge 不处理独立 Agent 或客户 VPS。修复旧版卸载问题只需下载新卸载脚本，不需要先升级面板或 Agent。


## 执行机并行槽位

执行机默认同时执行 2 个任务，另开 1 个只做 SSH 指纹检查的快速通道，长时间部署期间提交的指纹检查不必排在部署后面。槽位数由服务环境 `/etc/msboost-executor.env` 中的 `MSBOOST_EXECUTOR_SLOTS` 决定（1–8，非法值会让服务启动即退出）。安装和升级时：本次运行显式传入的 `MSBOOST_EXECUTOR_SLOTS` 优先，其次沿用文件里已有的值，否则写入 2。修改文件后执行 `systemctl restart msboost-executor`。每个槽位会同时打开 SSH 会话，中转校验还会启动 mihomo，执行机配置较高时再调大。

升级顺序：先升级面板，再用现有安装命令升级执行机。旧执行机连新面板照常串行执行；新执行机连旧面板时不会启用快速通道，进度上报被忽略，任务照常完成。暂时无法升级执行机时，在后台再增加一台执行机也能立即缓解排队，领取接口会把任务分给空闲的执行机。

## 中转 GOST 下载加速

受管安装器只写入 GOST v3.3.3，原地升级、清理和卸载仍识别已审核的 v3.3.0 单元。升级不覆盖旧程序，失败时原单元仍可引用原路径。单角色清理保留共享程序，卸载最后一个受管角色时才移除这两个路径下的程序。

执行机服务环境写入固定的 `GOST_AMD64_BIN_SHA256` / `GOST_ARM64_BIN_SHA256`（官方 v3.3.3 解压后程序的 SHA-256），同一台客户服务器的第 2 条中转直接复用已缓存的 GOST，不再下载。执行机单元带 `CacheDirectory=msboost-executor`（`0700`），在 `ProtectSystem=strict` 下也有可写缓存目录；Go 侧依次使用 `MSBOOST_GOST_CACHE_DIR`、`$CACHE_DIRECTORY/gost-cache`、私有临时目录。后台把国内线路优质执行机设为「SSH 推送」后，客户服务器直连 GitHub 过慢时由执行机经现有 SSH 连接推送自己缓存并校验过的归档，不开放任何执行机端口；推送不可用时自动改用后台「系统设置 → 中转加速站」中的加速前缀。`cleanup-agent.sh --capability executor` 会列出并清理这个缓存目录（只允许其中的固定归档和下载临时文件，否则停止），缓存不进入私有备份。

## 执行机卸载与残缺安装清理

后台执行机、节点列表提供“本机清理说明”。在目标 VPS 下载同版本 `deploy/cleanup-agent.sh`，先使用 `--capability executor --check` 或 `--capability relay --check` 查看受管路径；确认后改用 `--cleanup`，终端要求输入角色确认词及本机主机名。默认扫描不停止服务、不删除文件。

该入口支持受管身份或环境文件缺失、损坏的安装，仍核对受管标记、固定路径及进程已经停止。只清理选中的角色，保留共享 Agent/GOST、另一个角色和既有备份。本次备份在 `/var/backups/msboost-agent/cleanup-角色.XXXXXXXX/components.tar.gz`，仅 root 可读。遇到外来文件、未知服务覆盖配置或停止失败，会保留文件并说明原因。

执行机请先在后台停用，等已有任务结果回传后再清理；紧急直接停止可能丢失内存中的结果。程序版本、最近真实同步与管理认证分别显示，systemd active 不能代替连接或转发验收。

## v2.18.0 补充

- 运行中的多级 TLS 中转会在状态目录保留 `tls-<数字>` 证书文件，并在原子写入时产生 `.msboost-<数字>`、`.relay-v2-<数字>` 临时文件。原地升级、全新重置、清理和卸载现在都接受这些文件（必须是单链接普通文件）。**多级 TLS 节点请先使用 v2.18.0 的 `install-agent.sh` 再原地升级。**
- 首次安装失败时可以正常回滚：只有安装前已有的 v2 证据，或新 Agent 已写入的 v2 状态，才会阻止回滚；本次安装自己写入的 keep_last 单元不算。防火墙维护组件随 Agent 一起恢复或删除。
- 防火墙维护单元已删除、只剩程序时，卸载和清理仍会先用该程序清理本项目规则，再删除程序。

## v2.20.0 补充：执行机原地升级与面板一键升级

- **执行机原地升级与诊断**：已部署执行机不再需要重新生成令牌重装，可直接在执行机 VPS 上运行后台提供的保留配置升级命令（`--capability executor --upgrade-in-place`，仅支持 `>= v2.20.0`）和只读诊断命令（`--capability executor --diagnose`）。安装器使用同目录临时文件原子替换 `/usr/local/bin/msboost-agent`，避免同机双角色并发 `ETXTBSY`，并在重启后 30 秒内通过 `--capability executor-health` 校验当前进程心跳状态，失败自动回滚。
- **本机受限更新器**：`install-agent.sh` 在安装或原地升级任一角色时自动部署 `msboost-agent-updater.socket`、`msboost-agent-updater.service` 与 `/usr/local/libexec/msboost-agent/agent-updater`，在任何变更前先执行 `--capability agent-updater --self-test`，并将本机只读状态写入 `/var/lib/msboost-agent-updater/status-<role>.json`。业务服务 `msboost-executor` 与 `msboost-relay` 的 `DynamicUser=true`、`ProtectSystem=strict` 沙箱保持不变。
- **旧节点一次性迁移**：低于 v2.20.0 的存量执行机与中转节点需先通过 SSH 执行一次原地升级装好本机更新器；之后若管理员在「系统设置 → 节点维护 → Agent 一键升级」开启开关（默认关闭），即可在后台点击「一键升级」或开启「批量顺序升级」（每次仅升一台，遇错自动暂停）。
- **兼容接口与清理**：本机更新器通过固定接口 `install-agent.sh --updater-upgrade --capability <role> --agent <path> --agent-sha256 <sha>` 调用目标版本安装脚本，不再硬编码 GOST 版本或覆盖本机控制面地址。卸载或清理单个角色时，仅当本机不再剩余另一个受管角色时才移除 `msboost-agent-updater` 单元、程序与状态目录。
